// Package terabox provides an interface to the Terabox storage service.
//
// It talks to the unofficial web API, authenticated with the browser
// session cookie (ndus), which it gets by logging in with email and
// password.
package terabox

import (
	"context"
	"errors"

	"github.com/rclone/rclone/backend/overview"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/encoder"
)

const (
	defaultDomain    = "https://www.terabox.com"
	defaultUserAgent = "terabox;1.42.2.150;PC;PC-Windows;10.0.22631;WindowsTeraBox"
)

// Register with Fs
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "terabox",
		Description: "Terabox",
		NewFs:       NewFs,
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
			Default:  4,
			Advanced: true,
		}, {
			Name:     config.ConfigEncoding,
			Help:     config.ConfigEncodingHelp,
			Advanced: true,
			Default: encoder.EncodeSlash |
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
				encoder.EncodeDot,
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

// NewFs constructs an Fs from the path, container:path
func NewFs(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
	return nil, errors.New("terabox: not implemented")
}
