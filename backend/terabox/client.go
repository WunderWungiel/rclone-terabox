package terabox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/pacer"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/time/rate"
)

const (
	minSleep      = 10 * time.Millisecond
	maxSleep      = 2 * time.Second
	decayConstant = 2
)

// retryErrorCodes are the HTTP statuses that are retried.
var retryErrorCodes = []int{
	408, // Request Timeout
	429, // Too Many Requests
	500, // Internal Server Error
	502, // Bad Gateway
	503, // Service Unavailable
	504, // Gateway Timeout
	509, // Bandwidth Limit Exceeded
}

// rateLimitBackoff is how long a call waits after a rate-limit answer
// before it is retried.
var rateLimitBackoff = 5 * time.Second

// Fs represents a remote Terabox drive.
type Fs struct {
	name  string
	root  string
	opt   Options
	m     configmap.Mapper
	srv   *rest.Client
	pacer *fs.Pacer
	// fmLimit spaces filemanager calls (see fileManagerInterval).
	fmLimit *rate.Limiter

	// mu guards the session state below.
	mu      sync.RWMutex
	baseURL string
	cookie  string
	jsToken string

	// tokenMu serialises jsToken fetches.
	tokenMu sync.Mutex

	// loginMu serialises logins and guards lastLogin.
	loginMu   sync.Mutex
	lastLogin time.Time

	features *fs.Features

	// uploadMu guards premium and uploadRoot, each asked for once.
	uploadMu   sync.Mutex
	premium    *bool
	uploadRoot string

	// recoverAuth is called once per call when the cookie is rejected,
	// with the cookie that was rejected. If it returns nil the call is
	// retried once.
	recoverAuth func(ctx context.Context, usedCookie string) error
}

// String describes the Fs.
func (f *Fs) String() string {
	return fmt.Sprintf("Terabox root '%s'", f.root)
}

// newClientFs makes an Fs with its HTTP client and pacer, without
// talking to the server.
func newClientFs(ctx context.Context, name string, opt *Options, m configmap.Mapper) *Fs {
	base := opt.BaseURL
	if base == "" {
		base = opt.Domain
	}
	if base == "" {
		base = defaultDomain
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	// The HTTP transport stamps its configured User-Agent on every
	// request, so set ours there.
	ctx, ci := fs.AddConfig(ctx)
	if opt.UserAgent != "" {
		ci.UserAgent = opt.UserAgent
	}
	f := &Fs{
		name:    name,
		opt:     *opt,
		m:       m,
		baseURL: strings.TrimSuffix(base, "/"),
		cookie:  api.ParseCookie(opt.Cookie),
		pacer:   fs.NewPacer(ctx, pacer.NewDefault(pacer.MinSleep(minSleep), pacer.MaxSleep(maxSleep), pacer.DecayConstant(decayConstant))),
		fmLimit: rate.NewLimiter(rate.Every(fileManagerInterval), 1),
	}
	f.setHTTPClient(fshttp.NewClient(ctx))
	return f
}

// setHTTPClient replaces the HTTP client (tests use it to reach a fake).
func (f *Fs) setHTTPClient(c *http.Client) {
	f.srv = rest.NewClient(c).SetErrorHandler(errorHandler)
}

// errorHandler turns a non-2xx answer into an *api.Error.
func errorHandler(resp *http.Response) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		return fmt.Errorf("error reading error out of body: %w", err)
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return &api.Error{Status: resp.StatusCode, Message: msg, Header: resp.Header}
}

func (f *Fs) currentCookie() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.cookie
}

func (f *Fs) currentToken() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.jsToken
}

func (f *Fs) currentBaseURL() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.baseURL
}

// setCookie replaces the session cookie and saves it via the config
// mapper (rclone decides whether that persists).
func (f *Fs) setCookie(v string) {
	f.mu.Lock()
	f.cookie = v
	f.mu.Unlock()
	f.m.Set("cookie", v)
}

// switchBaseURL moves the account to https://<prefix>.<domain> (keeping
// the current scheme and port) and saves it via the config mapper.
func (f *Fs) switchBaseURL(prefix string) error {
	u, err := url.Parse(f.currentBaseURL())
	if err != nil {
		return fmt.Errorf("terabox: bad base URL: %w", err)
	}
	labels := strings.Split(u.Hostname(), ".")
	if len(labels) < 2 {
		return fmt.Errorf("terabox: can't move base URL host %q to prefix %q", u.Hostname(), prefix)
	}
	host := prefix + "." + strings.Join(labels[len(labels)-2:], ".")
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	nu := u.Scheme + "://" + host
	f.mu.Lock()
	changed := f.baseURL != nu
	f.baseURL = nu
	f.mu.Unlock()
	if changed {
		fs.Infof(f, "Terabox serves this account from %s: switching to it", nu)
		f.m.Set("base_url", nu)
	}
	return nil
}

// badCookieError is the fatal error for a session that can't be
// recovered.
func (f *Fs) badCookieError(cause error) error {
	return fserrors.FatalError(fserrors.NoRetryError(fmt.Errorf(
		"%w: Terabox needs you to sign in again: run `rclone config reconnect %s:`, or log in at terabox.com in a browser and run `rclone config update %s cookie <ndus value>` (%v)",
		api.ErrBadCookie, f.name, f.name, cause)))
}

// call makes one API call: the only way the backend talks to the API.
//
// It adds the common parameters and headers, runs the request through
// the pacer (bounded by --low-level-retries), decodes the JSON answer
// into out and turns a non-zero errno into an *api.Error. opts.Body must
// be nil or an io.ReadSeeker: it is rewound for every attempt.
//
// Outside the pacer it recovers, once each, from a stale jsToken
// (refetch), a moved account (-6 with Url-Domain-Prefix) and a rejected
// cookie (recoverAuth). A rejected cookie that can't be recovered is a
// fatal error.
func (f *Fs) call(ctx context.Context, opts *rest.Opts, needToken bool, out any) (*http.Response, error) {
	return f.callCheck(ctx, opts, needToken, out, nil)
}

// callCheck is call with a check of the decoded answer: if check
// returns an error the attempt is retried like a transient failure
// (bounded by --low-level-retries).
func (f *Fs) callCheck(ctx context.Context, opts *rest.Opts, needToken bool, out any, check func() error) (*http.Response, error) {
	if needToken {
		if err := f.ensureToken(ctx); err != nil {
			return nil, err
		}
	}
	var tokenRefreshed, baseSwitched, authRecovered bool
	for {
		usedCookie, usedToken := f.currentCookie(), f.currentToken()
		resp, err := f.callOnce(ctx, opts, out, check)
		var apiErr *api.Error
		if !errors.As(err, &apiErr) {
			return resp, err
		}
		prefix := apiErr.Header.Get("Url-Domain-Prefix")
		switch {
		case api.IsStaleToken(apiErr.Errno) && !tokenRefreshed:
			tokenRefreshed = true
			fs.Debugf(f, "jsToken rejected (errno %d): fetching a new one", apiErr.Errno)
			if rerr := f.refreshToken(ctx, usedToken); rerr != nil {
				return resp, rerr
			}
			continue
		case apiErr.Errno == -6 && prefix != "" && !baseSwitched:
			baseSwitched = true
			if serr := f.switchBaseURL(prefix); serr != nil {
				return resp, serr
			}
			continue
		case api.IsBadCookie(apiErr):
			fs.Debugf(f, "session cookie rejected (errno %d)", apiErr.Errno)
			if f.recoverAuth != nil && !authRecovered {
				authRecovered = true
				if rerr := f.recoverAuth(ctx, usedCookie); rerr != nil {
					return resp, rerr
				}
				continue
			}
			return resp, f.badCookieError(err)
		}
		return resp, err
	}
}

// callOnce runs one request through the pacer.
func (f *Fs) callOnce(ctx context.Context, opts *rest.Opts, out any, check func() error) (*http.Response, error) {
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		f.mu.RLock()
		base, cookie, token := f.baseURL, f.cookie, f.jsToken
		f.mu.RUnlock()

		o := *opts
		if o.RootURL == "" {
			o.RootURL = base
		}
		q := url.Values{}
		maps.Copy(q, opts.Parameters)
		q.Set("app_id", "250528")
		q.Set("channel", "dubox")
		q.Set("clienttype", "0")
		if token != "" {
			q.Set("jsToken", token)
		}
		o.Parameters = q
		o.ExtraHeaders = f.headers(base, cookie, opts.ExtraHeaders)
		if opts.Body != nil {
			rs, ok := opts.Body.(io.ReadSeeker)
			if !ok {
				return false, errors.New("terabox: request body must be an io.ReadSeeker")
			}
			if _, err := rs.Seek(0, io.SeekStart); err != nil {
				return false, err
			}
		}
		var err error
		resp, err = f.srv.Call(ctx, &o)
		if err == nil {
			err = decodeAnswer(resp, out)
		}
		if err == nil && check != nil {
			if err = check(); err != nil {
				return ctx.Err() == nil, err
			}
		}
		return shouldRetry(ctx, resp, err)
	})
	return resp, err
}

// headers returns the headers every request carries plus extra.
func (f *Fs) headers(base, cookie string, extra map[string]string) map[string]string {
	h := map[string]string{
		"Referer":          base + "/",
		"X-Requested-With": "XMLHttpRequest",
		"Accept":           "application/json, text/plain, */*",
	}
	if cookie != "" {
		h["Cookie"] = cookie
	}
	maps.Copy(h, extra)
	return h
}

// decodeAnswer reads a JSON answer, returning an *api.Error for a
// non-zero errno/error_code and otherwise decoding it into out.
func decodeAnswer(resp *http.Response, out any) error {
	body, err := rest.ReadBody(resp)
	if err != nil {
		return fmt.Errorf("terabox: reading answer: %w", err)
	}
	var env struct {
		api.Envelope
		ErrMsg string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("terabox: answer is not JSON (HTTP %d, %d bytes): %w", resp.StatusCode, len(body), err)
	}
	if code := env.Code(); code != 0 {
		// errno 12 (batch failed) carries the per-item reasons
		// (info[].errno) in the body: decode them for the caller.
		if code == 12 {
			if out != nil {
				_ = json.Unmarshal(body, out)
			}
			// A transient item errno (e.g. 31034, rate limit, seen
			// live on deletes) stands for the whole call, so the
			// pacer waits and retries it.
			if item := transientItemErrno(body); item != 0 {
				code = item
			}
		}
		return &api.Error{Errno: code, Status: resp.StatusCode, Message: env.ErrMsg, Header: resp.Header}
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("terabox: decoding answer: %w", err)
		}
	}
	return nil
}

// transientItemErrno returns the first rate-limit or retryable errno
// in the info[] items of a batch answer, or 0.
func transientItemErrno(body []byte) int {
	var items struct {
		Info []struct {
			Errno int `json:"errno"`
		} `json:"info"`
	}
	if json.Unmarshal(body, &items) != nil {
		return 0
	}
	for _, it := range items.Info {
		if api.IsRateLimit(it.Errno) || api.IsRetryable(it.Errno) {
			return it.Errno
		}
	}
	return 0
}

// shouldRetry returns whether resp/err deserve a retry, and err.
func shouldRetry(ctx context.Context, resp *http.Response, err error) (bool, error) {
	if fserrors.ContextError(ctx, &err) {
		return false, err
	}
	if err == nil || fserrors.IsNoRetryError(err) {
		return false, err
	}
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		if api.IsRateLimit(apiErr.Errno) || apiErr.Status == http.StatusTooManyRequests {
			return waitRateLimit(ctx, err)
		}
		if apiErr.Errno != 0 {
			return api.IsRetryable(apiErr.Errno), err
		}
		return slices.Contains(retryErrorCodes, apiErr.Status), err
	}
	return fserrors.ShouldRetry(err) || fserrors.ShouldRetryHTTP(resp, retryErrorCodes), err
}

// waitRateLimit waits rateLimitBackoff (or until ctx is done) and then
// says to retry. The wait happens here, in the limited call, and not
// through the pacer: a pacer.RetryAfterError only delays the call after
// the next one and would space every other call too. Having waited, the
// error asks the pacer for no extra backoff. Retries stay bounded by
// --low-level-retries.
func waitRateLimit(ctx context.Context, err error) (bool, error) {
	t := time.NewTimer(rateLimitBackoff)
	defer t.Stop()
	select {
	case <-t.C:
		return true, pacer.RetryAfterError(err, 0)
	case <-ctx.Done():
		return false, err
	}
}

// ensureToken fetches the jsToken if there is none yet.
func (f *Fs) ensureToken(ctx context.Context) error {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.currentToken() != "" {
		return nil
	}
	return f.fetchToken(ctx)
}

// refreshToken fetches a new jsToken unless another caller already
// replaced used.
func (f *Fs) refreshToken(ctx context.Context, used string) error {
	f.tokenMu.Lock()
	defer f.tokenMu.Unlock()
	if f.currentToken() != used {
		return nil
	}
	return f.fetchToken(ctx)
}

// fetchToken scrapes the jsToken from the home page. Call with tokenMu
// held.
func (f *Fs) fetchToken(ctx context.Context) error {
	for _, p := range []string{"/", "/main"} {
		var body []byte
		err := f.pacer.Call(func() (bool, error) {
			base := f.currentBaseURL()
			opts := rest.Opts{Method: http.MethodGet, RootURL: base, Path: p, ExtraHeaders: f.headers(base, f.currentCookie(), nil)}
			resp, err := f.srv.Call(ctx, &opts)
			if err == nil {
				body, err = rest.ReadBody(resp)
			}
			return shouldRetry(ctx, resp, err)
		})
		if err != nil {
			return fmt.Errorf("terabox: fetching jsToken: %w", err)
		}
		if t := ScrapeJsToken(string(body)); t != "" {
			f.mu.Lock()
			f.jsToken = t
			f.mu.Unlock()
			return nil
		}
	}
	return errors.New("terabox: no jsToken in the home page")
}
