// Package terabox provides an interface to the Terabox storage service.
//
// It talks to the unofficial web API, authenticated with the browser
// session cookie (ndus), which it gets by logging in with email and
// password.
package terabox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/configstruct"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/encoder"
	"github.com/rclone/rclone/lib/rest"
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
		Overview: &overview.BackendConfig{
			Backend:          "terabox",
			Name:             "Terabox",
			Tier:             "Tier 4",
			Maintainers:      "Third party",
			FeaturesScore:    1,
			IntegrationTests: "Passing",
			DataIntegrity:    "Hash",
			Performance:      "Medium",
			Adoption:         "Experimental",
			Docs:             "Partial",
			Security:         "Medium",
			Virtual:          false,
			Remote:           "TestTerabox:",
			Features: []string{
				"About",
				"CanHaveEmptyDirectories",
				"CaseInsensitive",
				"CleanUp",
				"Copy",
				"DirMove",
				"Move",
				"Purge",
			},
			Hashes:    []string{"md5", "terabox"},
			Precision: int64(time.Second),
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
			Name:     "hard_delete",
			Help:     "Delete files permanently instead of moving them to the trash.\n\nOnly the deleted items are removed from the trash; the rest of it is\nleft alone (rclone cleanup empties it).",
			Default:  false,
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
	HardDelete        bool                 `config:"hard_delete"`
	Enc               encoder.MultiEncoder `config:"encoding"`
}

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
	f, err := newFs(ctx, name, root, m, nil)
	if f == nil {
		return nil, err
	}
	return f, err
}

// newFs is NewFs with an optional HTTP client (for tests).
//
// It logs in if there is no stored cookie, then checks the session with
// /api/check/login, so a dead session fails here and not mid-transfer.
// If root is a file it returns the Fs of its parent and fs.ErrorIsFile.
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
	f.features = (&fs.Features{
		CanHaveEmptyDirectories: true,
		CaseInsensitive:         true, // D8
	}).Fill(ctx, f)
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
	if f.root != "" {
		it, err := f.stat(ctx, "", false)
		switch {
		case err == nil && it.Isdir == 0:
			f.root = path.Dir(f.root)
			if f.root == "." {
				f.root = ""
			}
			return f, fs.ErrorIsFile
		case err != nil && !errors.Is(err, fs.ErrorObjectNotFound):
			return nil, err
		}
	}
	return f, nil
}

// Name of the remote (as passed into NewFs)
func (f *Fs) Name() string { return f.name }

// Root of the remote (as passed into NewFs)
func (f *Fs) Root() string { return f.root }

// Features returns the optional features of this Fs
func (f *Fs) Features() *fs.Features { return f.features }

// Precision of the ModTimes in this Fs: local_mtime has seconds (D4).
func (f *Fs) Precision() time.Duration { return time.Second }

// Hashes returns the supported hash sets (D3).
func (f *Fs) Hashes() hash.Set { return hash.NewHashSet(hash.MD5, TeraboxHash) }

// absPath returns the Terabox path of remote (relative to the root).
func (f *Fs) absPath(remote string) string {
	return api.Path(f.opt.Enc.FromStandardPath(path.Join(f.root, remote)))
}

// stat returns the item at remote, with a download link if dlink.
// A missing item gives fs.ErrorObjectNotFound.
func (f *Fs) stat(ctx context.Context, remote string, dlink bool) (*api.Item, error) {
	target, err := json.Marshal([]string{f.absPath(remote)})
	if err != nil {
		return nil, err
	}
	d := "0"
	if dlink {
		d = "1"
	}
	opts := rest.Opts{
		Method:     http.MethodGet,
		Path:       "/api/filemetas",
		Parameters: url.Values{"target": {string(target)}, "dlink": {d}},
	}
	var r api.ResponseItemInfo
	_, err = f.call(ctx, &opts, false, &r)
	if len(r.List) == 1 && r.List[0].Errno == errnoNotFound {
		return nil, fs.ErrorObjectNotFound
	}
	// errno 12 says only "Some files already exist": the real reason
	// (e.g. -7, a name Terabox refuses) is the item's errno.
	if len(r.List) == 1 && r.List[0].Errno != 0 {
		code := r.List[0].Errno
		return nil, &api.Error{Errno: code, Message: fmt.Sprintf("%s: %q", api.Description(code), f.absPath(remote))}
	}
	if err != nil {
		if isErrno(err, errnoNotFound) {
			return nil, fs.ErrorObjectNotFound
		}
		return nil, err
	}
	if len(r.List) != 1 {
		return nil, fmt.Errorf("terabox: filemetas answered %d items for one path", len(r.List))
	}
	return &r.List[0].Item, nil
}

// listPageSize is the number of items asked for per /api/list page.
const listPageSize = 1000

// listAll calls fn for every item in dir (relative to the root) until
// fn returns true. A missing dir gives fs.ErrorDirNotFound.
func (f *Fs) listAll(ctx context.Context, dir string, fn func(*api.Item) bool) error {
	for page := 1; ; page++ {
		opts := rest.Opts{
			Method: http.MethodGet,
			Path:   "/api/list",
			Parameters: url.Values{
				"dir":  {f.absPath(dir)},
				"page": {strconv.Itoa(page)},
				"num":  {strconv.Itoa(listPageSize)},
			},
		}
		var r api.ResponseList
		if _, err := f.call(ctx, &opts, false, &r); err != nil {
			if isErrno(err, errnoNotFound) {
				return fs.ErrorDirNotFound
			}
			return err
		}
		for _, it := range r.List {
			if fn(it) {
				return nil
			}
		}
		if len(r.List) < listPageSize {
			return nil
		}
	}
}

// List the objects and directories in dir into entries.
func (f *Fs) List(ctx context.Context, dir string) (entries fs.DirEntries, err error) {
	err = f.listAll(ctx, dir, func(it *api.Item) bool {
		remote := path.Join(dir, f.opt.Enc.ToStandardName(it.Name))
		if it.Isdir != 0 {
			d := fs.NewDir(remote, itemModTime(it)).SetID(strconv.FormatUint(it.ID, 10))
			entries = append(entries, d)
		} else {
			entries = append(entries, f.itemToObject(remote, it))
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// NewObject finds the Object at remote.
func (f *Fs) NewObject(ctx context.Context, remote string) (fs.Object, error) {
	it, err := f.stat(ctx, remote, false)
	if err != nil {
		return nil, err
	}
	if it.Isdir != 0 {
		return nil, fs.ErrorIsDir
	}
	return f.itemToObject(remote, it), nil
}

// About gets quota information. Free is total - used: Terabox's own
// free figure is the permanent base quota only (see docs/terabox.md).
func (f *Fs) About(ctx context.Context) (*fs.Usage, error) {
	opts := rest.Opts{
		Method:     http.MethodGet,
		Path:       "/api/quota",
		Parameters: url.Values{"checkexpire": {"1"}, "checkfree": {"1"}},
	}
	var q api.ResponseQuota
	if _, err := f.call(ctx, &opts, false, &q); err != nil {
		return nil, err
	}
	free := max(q.Total-q.Used, 0)
	return &fs.Usage{Total: fs.NewUsageValue(q.Total), Used: fs.NewUsageValue(q.Used), Free: fs.NewUsageValue(free)}, nil
}

// Put uploads the object, replacing an existing one.
func (f *Fs) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) (fs.Object, error) {
	if src.Size() < 0 {
		return nil, errUnknownSize
	}
	existing, err := f.NewObject(ctx, src.Remote())
	switch {
	case err == nil:
		return existing, existing.Update(ctx, in, src, options...)
	case !errors.Is(err, fs.ErrorObjectNotFound):
		return nil, err
	}
	o := &Object{fs: f, remote: src.Remote()}
	return o, o.upload(ctx, in, src, 0)
}

// errnoNotFound is the errno of a missing path.
const errnoNotFound = -9

// isErrno reports whether err is an API error with errno code.
func isErrno(err error, code int) bool {
	var apiErr *api.Error
	return errors.As(err, &apiErr) && apiErr.Errno == code
}

// Check the interfaces are satisfied
var (
	_ fs.Fs      = (*Fs)(nil)
	_ fs.Abouter = (*Fs)(nil)
)
