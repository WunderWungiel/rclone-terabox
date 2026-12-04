// Package terabox provides an interface to the Terabox storage service.
//
// It talks to the unofficial web API, authenticated with the browser
// session cookie (ndus), which it gets by logging in with email and
// password.
package terabox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
)

const (
	defaultDomain            = "https://www.terabox.com"
	defaultUserAgent         = "terabox;1.42.2.150;PC;PC-Windows;10.0.22631;WindowsTeraBox"
	defaultUploadConcurrency = 4
	defaultEncoding          = encoder.EncodeSlash |
		encoder.EncodeLtGt |
		encoder.EncodeDoubleQuote |
		encoder.EncodeColon |
		encoder.EncodeQuestion |
		encoder.EncodeAsterisk |
		encoder.EncodePipe |
		encoder.EncodeBackSlash |
		encoder.EncodeCrLf |
		encoder.EncodeDel |
		encoder.EncodeCtl |
		encoder.EncodeLeftCrLfHtVt |
		encoder.EncodeRightCrLfHtVt |
		encoder.EncodeRightSpace |
		encoder.EncodeRightPeriod |
		encoder.EncodeInvalidUtf8 |
		encoder.EncodeDot
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "terabox",
		Description: "Terabox",
		NewFs:       NewFs,
		Config: func(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
			return configure(ctx, name, m, in, nil)
		},
		// Provisional: hashes, precision and features are filled in from
		// the probe decisions and the integration run.
		Overview: &overview.BackendConfig{
			Backend:          "terabox",
			Name:             "Terabox",
			Tier:             "Tier 4",
			Maintainers:      "Third party",
			FeaturesScore:    1,
			IntegrationTests: "Not run",
			DataIntegrity:    "Size only",
			Performance:      "Medium",
			Adoption:         "Experimental",
			Docs:             "Partial",
			Security:         "Medium",
			Virtual:          false,
			Remote:           "TestTerabox:",
			Features:         []string{},
			Hashes:           []string{},
			Precision:        int64(fs.ModTimeNotSupported),
		},
		Options: []fs.Option{{
			Name:      "email",
			Help:      "Terabox account email.\n\nUsed to log in, and to log in again automatically when the session expires.\nLeave empty to use only a browser cookie (see cookie).",
			Sensitive: true,
		}, {
			Name:       "password",
			Help:       "Terabox account password.",
			IsPassword: true,
			Sensitive:  true,
		}, {
			Name: "cookie",
			Help: `Session cookie.

Set automatically after each login, so you normally leave it alone.

If logging in asks for a CAPTCHA, log in at terabox.com in a browser and
paste either the whole cookie string or only the value of the ndus
cookie here.`,
			Advanced:  true,
			Sensitive: true,
		}, {
			Name:     "domain",
			Help:     "Terabox web domain to start from.\n\nDon't change it without a reason.",
			Default:  defaultDomain,
			Advanced: true,
		}, {
			Name:     "base_url",
			Help:     "Regional API host of the account.\n\nSet automatically when Terabox redirects the account to another host.",
			Default:  "",
			Advanced: true,
		}, {
			Name:     "user_agent",
			Help:     "User-Agent sent to the Terabox web API.",
			Default:  defaultUserAgent,
			Advanced: true,
		}, {
			Name:     "upload_concurrency",
			Help:     "Number of chunks of one file uploaded in parallel.\n\nMemory use is upload_concurrency × 4 MiB per transfer.",
			Default:  defaultUploadConcurrency,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default:  defaultEncoding,
		}},
	})
}

// Options defines the configuration for this backend
type Options struct {
	Email             string               `config:"email"`
	Password          string               `config:"password"`
	Cookie            string               `config:"cookie"`
	Domain            string               `config:"domain"`
	BaseURL           string               `config:"base_url"`
	UserAgent         string               `config:"user_agent"`
	UploadConcurrency int                  `config:"upload_concurrency"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

// errNotImplemented is returned by operations later tasks implement.
var errNotImplemented = errors.New("terabox: not implemented yet")

// parseOptions reads the options from m over their defaults.
func parseOptions(m configmap.Mapper) (*Options, error) {
	opt := &Options{
		Domain:            defaultDomain,
		UserAgent:         defaultUserAgent,
		UploadConcurrency: defaultUploadConcurrency,
		Enc:               defaultEncoding,
	}
	if err := configstruct.Set(m, opt); err != nil {
		return nil, err
	}
	return opt, nil
}

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return newFs(ctx, name, root, m, nil)
}

// newFs is NewFs with an optional HTTP client (for tests).
//
// It logs in if there is no stored cookie, then checks the session with
// /api/check/login, so a dead session fails here and not mid-transfer.
func newFs(ctx context.Context, name, root string, m configmap.Mapper, client *http.Client) (*Fs, error) {
	opt, err := parseOptions(m)
	if err != nil {
		return nil, err
	}
	f := newClientFs(ctx, name, opt, m)
	if client != nil {
		f.setHTTPClient(client)
	}
	f.root = strings.Trim(root, "/")
	f.features = (&fs.Features{}).Fill(ctx, f)
	f.recoverAuth = f.reauth
	if f.currentCookie() == "" {
		if opt.Email == "" || opt.Password == "" {
			return nil, fmt.Errorf("terabox: not signed in: set email and password with `rclone config reconnect %s:`, or a browser cookie with `rclone config update %s cookie <ndus value>`", name, name)
		}
		f.loginMu.Lock()
		err := f.login(ctx)
		f.loginMu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	if err := f.checkLogin(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string { return f.name }

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string { return f.root }

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features { return f.features }

// Precision of the ModTimes in this Fs
func (f *Fs) Precision() time.Duration { return fs.ModTimeNotSupported }

// Hashes returns the supported hash sets.
func (f *Fs) Hashes() hash.Set { return hash.Set(hash.None) }

// List the objects and directories in dir into entries.
func (f *Fs) List(ctx context.Context, dir string) (fs.DirEntries, error) {
	return nil, errNotImplemented
}

// NewObject finds the Object at remote.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	return nil, errNotImplemented
}

// Put uploads the object.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	return nil, errNotImplemented
}

// Mkdir makes the directory.
func (f *Fs) Mkdir(ctx context.Context, dir string) error { return errNotImplemented }

// Rmdir removes the directory.
func (f *Fs) Rmdir(ctx context.Context, dir string) error { return errNotImplemented }

// Check the interfaces are satisfied
var _ fs.Fs = (*Fs)(nil)
