package terabox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
)

// loginInterval is the least time between two automatic logins of one
// Fs. A failed login makes Terabox ask for verification (D15), so
// logins must stay rare.
var loginInterval = 10 * time.Minute

const cookieHelp = `Terabox wants a CAPTCHA or other verification before it lets rclone log in.

Log in at https://www.terabox.com in a web browser, open the developer
tools, find the cookie named "ndus" for terabox.com and paste its value
here (or the whole Cookie header).`

var (
	templateDataRe = regexp.MustCompile(`<script>var templateData = (.*?);</script>`)
	pcftokenRe     = regexp.MustCompile(`"pcftoken"\s*:\s*"([^"]+)"`)
)

// loginError is the fatal error for a refused login.
func (f *Fs) loginError(reason string) error {
	return fserrors.FatalError(fserrors.NoRetryError(fmt.Errorf(
		"%w: %s. Log in at terabox.com in a browser and run `rclone config update %s cookie <ndus value>`, or run `rclone config reconnect %s:` again later",
		api.ErrBadCookie, reason, f.name, f.name)))
}

// reauth recovers from a rejected cookie (installed as f.recoverAuth).
//
// If another goroutine already replaced usedCookie, or the config holds
// a different cookie (`rclone config update`, another rclone process),
// that cookie is used. Otherwise it logs in with email and password, at
// most once per loginInterval. Anything else is a fatal ErrBadCookie.
func (f *Fs) reauth(ctx context.Context, usedCookie string) error {
	f.loginMu.Lock()
	defer f.loginMu.Unlock()
	if f.currentCookie() != usedCookie {
		return nil
	}
	if v, ok := f.m.Get("cookie"); ok {
		if c := api.ParseCookie(v); c != "" && c != usedCookie {
			fs.Infof(f, "Session cookie rejected: using the cookie from the config")
			f.mu.Lock()
			f.cookie = c
			f.mu.Unlock()
			return nil
		}
	}
	if f.opt.Email == "" || f.opt.Password == "" {
		return f.badCookieError(errors.New("session cookie rejected and no email/password configured"))
	}
	if !f.lastLogin.IsZero() && time.Since(f.lastLogin) < loginInterval {
		return f.badCookieError(fmt.Errorf("session cookie rejected again within %v of the last login", loginInterval))
	}
	fs.Infof(f, "Session cookie rejected: logging in again")
	return f.login(ctx)
}

// login logs in with email and password and stores the new cookie.
// Call with loginMu held.
func (f *Fs) login(ctx context.Context) error {
	f.lastLogin = time.Now()
	password, err := obscure.Reveal(f.opt.Password)
	if err != nil {
		return fmt.Errorf("terabox: couldn't decrypt password: %w", err)
	}
	jar := map[string]string{}
	base, pcftoken, err := f.loginPage(ctx, f.currentBaseURL(), jar)
	if err != nil {
		return err
	}

	var pre map[string]any
	if err := f.passport(ctx, base, http.MethodPost, "/passport/prelogin", url.Values{
		"client": {"web"}, "pass_version": {"2.8"}, "clientfrom": {"h5"}, "pcftoken": {pcftoken}, "email": {f.opt.Email},
	}, jar, true, &pre); err != nil {
		return fmt.Errorf("terabox: login: prelogin: %w", err)
	}
	if code := jsonString(pre["code"]); code != "0" {
		return f.loginError(fmt.Sprintf("Terabox refused the login (prelogin code %s, errno %s): wrong email or password?", code, jsonString(pre["errno"])))
	}
	data, _ := pre["data"].(map[string]any)

	var pk struct {
		Code int `json:"code"`
		Data struct {
			PP1 string `json:"pp1"`
			PP2 string `json:"pp2"`
		} `json:"data"`
	}
	if err := f.passport(ctx, base, http.MethodGet, "/passport/getpubkey", nil, jar, true, &pk); err != nil {
		return fmt.Errorf("terabox: login: public key: %w", err)
	}
	pemKey, err := api.DecryptPubKey(pk.Data.PP1, pk.Data.PP2)
	if err != nil {
		return fmt.Errorf("terabox: login: %w", err)
	}
	encPwd, err := api.EncryptPassword(password, pemKey)
	if err != nil {
		return fmt.Errorf("terabox: login: %w", err)
	}
	seval, random := jsonString(data["seval"]), jsonString(data["random"])

	// The login itself is never retried: repeated logins make Terabox
	// ask for verification.
	var res map[string]any
	fs.Debugf(f, "Logging in to Terabox")
	if err := f.passport(ctx, base, http.MethodPost, "/passport/login", url.Values{
		"client": {"web"}, "pass_version": {"2.8"}, "clientfrom": {"h5"}, "pcftoken": {pcftoken},
		"prand": {api.PRand(seval, encPwd, f.opt.Email, jar["browserid"], random)},
		"email": {f.opt.Email}, "pwd": {encPwd}, "seval": {seval}, "random": {random},
		"timestamp": {jsonString(data["timestamp"])},
	}, jar, false, &res); err != nil {
		return fmt.Errorf("terabox: login: %w", err)
	}
	ndus := jar["ndus"]
	if jsonString(res["code"]) != "0" || ndus == "" {
		return f.loginError(fmt.Sprintf("Terabox refused the login (errno %s %q): it wants a captcha (verification), or it got a wrong email or password",
			jsonString(res["errno"]), jsonString(res["errmsg"])))
	}
	f.setCookie("ndus=" + ndus + "; lang=en")
	fs.Infof(f, "Logged in to Terabox")
	if d, ok := res["data"].(map[string]any); ok {
		if prefix := jsonString(d["url_domain_prefix"]); prefix != "" {
			if err := f.switchBaseURL(prefix); err != nil {
				fs.Debugf(f, "Ignoring url_domain_prefix: %v", err)
			}
		}
	}
	return nil
}

// loginPage loads the login page (following redirects by hand so the
// cookies they set are kept) and returns the host that served it and
// the pcftoken.
func (f *Fs) loginPage(ctx context.Context, base string, jar map[string]string) (string, string, error) {
	pagePath := "/wap/outlogin/login"
	for range 6 {
		var resp *http.Response
		var body []byte
		err := f.pacer.Call(func() (bool, error) {
			opts := rest.Opts{
				Method:       http.MethodGet,
				RootURL:      base,
				Path:         pagePath,
				NoRedirect:   true,
				IgnoreStatus: true,
				ExtraHeaders: map[string]string{},
			}
			if c := cookieHeader(jar); c != "" {
				opts.ExtraHeaders["Cookie"] = c
			}
			var err error
			resp, err = f.srv.Call(ctx, &opts)
			if err == nil {
				absorbCookies(jar, resp)
				body, err = rest.ReadBody(resp)
				if err == nil && resp.StatusCode/100 != 2 && resp.StatusCode/100 != 3 {
					err = &api.Error{Status: resp.StatusCode}
				}
			}
			return shouldRetry(ctx, resp, err)
		})
		if err != nil {
			return "", "", fmt.Errorf("terabox: login page: %w", err)
		}
		if resp.StatusCode/100 == 3 {
			loc, err := url.Parse(resp.Header.Get("Location"))
			if err != nil {
				return "", "", fmt.Errorf("terabox: login page redirect: %w", err)
			}
			if loc.IsAbs() {
				base = loc.Scheme + "://" + loc.Host
			}
			pagePath = loc.EscapedPath()
			if loc.RawQuery != "" {
				pagePath += "?" + loc.RawQuery
			}
			continue
		}
		pcftoken := ""
		if m := templateDataRe.FindSubmatch(body); m != nil {
			var td map[string]any
			if json.Unmarshal(m[1], &td) == nil {
				pcftoken = jsonString(td["pcftoken"])
			}
		}
		if pcftoken == "" {
			if m := pcftokenRe.FindSubmatch(body); m != nil {
				pcftoken = string(m[1])
			}
		}
		if pcftoken == "" {
			return "", "", errors.New("terabox: login page has no pcftoken (has the login page changed?)")
		}
		return base, pcftoken, nil
	}
	return "", "", errors.New("terabox: login page: too many redirects")
}

// jsonString renders a decoded JSON scalar as a string ("" for nil).
func jsonString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return fmt.Sprint(v)
}

// cookieHeader renders the jar as a Cookie header (sorted, stable).
func cookieHeader(jar map[string]string) string {
	names := make([]string, 0, len(jar))
	for n := range jar {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, n+"="+jar[n])
	}
	return strings.Join(parts, "; ")
}

// passport makes one request to a login endpoint with the login cookie
// jar, keeps the cookies the answer sets and decodes the JSON answer
// into out. retry=false makes a single attempt.
func (f *Fs) passport(ctx context.Context, base, method, path string, form url.Values, jar map[string]string, retry bool, out any) error {
	call := f.pacer.Call
	if !retry {
		call = f.pacer.CallNoRetry
	}
	var body []byte
	err := call(func() (bool, error) {
		opts := rest.Opts{
			Method:       method,
			RootURL:      base,
			Path:         path,
			ExtraHeaders: map[string]string{"Referer": base + "/"},
		}
		if c := cookieHeader(jar); c != "" {
			opts.ExtraHeaders["Cookie"] = c
		}
		if form != nil {
			opts.Body = strings.NewReader(form.Encode())
			opts.ContentType = "application/x-www-form-urlencoded"
		}
		resp, err := f.srv.Call(ctx, &opts)
		if err == nil {
			absorbCookies(jar, resp)
			body, err = rest.ReadBody(resp)
		}
		return shouldRetry(ctx, resp, err)
	})
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("answer is not JSON (%d bytes): %w", len(body), err)
	}
	return nil
}

func absorbCookies(jar map[string]string, resp *http.Response) {
	for _, c := range resp.Cookies() {
		jar[c.Name] = c.Value
	}
}

// configure is the RegInfo.Config state machine: it logs in once with
// email and password (storing the cookie), or asks for a browser cookie
// when Terabox wants a CAPTCHA, or checks a pasted cookie.
func configure(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn, client *http.Client) (*fs.ConfigOut, error) {
	opt, err := parseOptions(m)
	if err != nil {
		return nil, err
	}
	f := newClientFs(ctx, name, opt, m)
	if client != nil {
		f.setHTTPClient(client)
	}
	switch in.State {
	case "":
		if opt.Email != "" && opt.Password != "" {
			f.loginMu.Lock()
			err := f.login(ctx)
			f.loginMu.Unlock()
			if errors.Is(err, api.ErrBadCookie) {
				fs.Logf(nil, "%v", err)
				return fs.ConfigInput("cookie", "cookie", cookieHelp)
			}
			return nil, err
		}
		if f.currentCookie() != "" {
			return nil, f.checkLogin(ctx)
		}
		return fs.ConfigInput("cookie", "cookie", cookieHelp)
	case "cookie":
		c := api.ParseCookie(in.Result)
		if c == "" {
			return fs.ConfigInput("cookie", "cookie", cookieHelp)
		}
		f.setCookie(c)
		return nil, f.checkLogin(ctx)
	}
	return nil, fmt.Errorf("terabox: unknown config state %q", in.State)
}

// checkLogin checks the session with /api/check/login.
func (f *Fs) checkLogin(ctx context.Context) error {
	_, err := f.call(ctx, &rest.Opts{Method: http.MethodGet, Path: "/api/check/login"}, false, nil)
	return err
}
