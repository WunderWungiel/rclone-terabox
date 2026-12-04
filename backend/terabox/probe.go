package terabox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/rest"
)

// ProbeClient is a bare HTTP client for the one-off cmd/terabox-probe
// tool. It is not used by the backend and not part of any stable API.
// It adds the common parameters and headers the web client sends, and
// nothing else: no retries, no decoding, no error classification. It
// returns exactly what the server sent.
type ProbeClient struct {
	srv *rest.Client

	// NoRedirect makes Do return 3xx answers instead of following them.
	NoRedirect bool

	mu      sync.Mutex
	cookie  string
	baseURL string
	jsToken string
}

// NewProbeClient makes a probe client. baseURL is the API host
// (e.g. https://www.terabox.com).
func NewProbeClient(ctx context.Context, cookie, baseURL, userAgent string) *ProbeClient {
	ctx, ci := fs.AddConfig(ctx)
	if userAgent != "" {
		ci.UserAgent = userAgent
	}
	return &ProbeClient{
		srv:     rest.NewClient(fshttp.NewClient(ctx)),
		cookie:  cookie,
		baseURL: strings.TrimSuffix(baseURL, "/"),
	}
}

// SetBaseURL changes the API host.
func (p *ProbeClient) SetBaseURL(u string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.baseURL = strings.TrimSuffix(u, "/")
}

// BaseURL returns the API host.
func (p *ProbeClient) BaseURL() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.baseURL
}

// SetCookie replaces the Cookie header value ("" sends none).
func (p *ProbeClient) SetCookie(c string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cookie = c
}

// Cookie returns the Cookie header value.
func (p *ProbeClient) Cookie() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cookie
}

// SetJsToken replaces the jsToken parameter ("" sends none).
func (p *ProbeClient) SetJsToken(t string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.jsToken = t
}

// JsToken returns the current jsToken.
func (p *ProbeClient) JsToken() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.jsToken
}

// Do makes one request. path is relative to the base URL, or an
// absolute http(s) URL (upload host, download links).
//
// If query is non-nil the common parameters (app_id, channel,
// clienttype and jsToken if known) are added to it; with a nil query
// the URL is sent as given.
func (p *ProbeClient) Do(ctx context.Context, method, path string, query url.Values, body io.Reader, contentType string) (status int, header http.Header, respBody []byte, err error) {
	return p.DoHeaders(ctx, method, path, query, nil, body, contentType)
}

// DoHeaders is Do with extra request headers (e.g. Range).
func (p *ProbeClient) DoHeaders(ctx context.Context, method, path string, query url.Values, headers map[string]string, body io.Reader, contentType string) (status int, header http.Header, respBody []byte, err error) {
	p.mu.Lock()
	cookie, base, token := p.cookie, p.baseURL, p.jsToken
	p.mu.Unlock()

	opts := rest.Opts{
		Method:       method,
		Body:         body,
		ContentType:  contentType,
		IgnoreStatus: true,
		NoRedirect:   p.NoRedirect,
		ExtraHeaders: map[string]string{
			"Referer":          base + "/",
			"X-Requested-With": "XMLHttpRequest",
			"Accept":           "application/json, text/plain, */*",
		},
	}
	if cookie != "" {
		opts.ExtraHeaders["Cookie"] = cookie
	}
	maps.Copy(opts.ExtraHeaders, headers)
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		opts.RootURL = path
	} else {
		opts.RootURL = base
		opts.Path = path
	}
	if query != nil {
		q := url.Values{}
		maps.Copy(q, query)
		q.Set("app_id", "250528")
		q.Set("channel", "dubox")
		q.Set("clienttype", "0")
		if token != "" {
			q.Set("jsToken", token)
		}
		opts.Parameters = q
	}
	resp, err := p.srv.Call(ctx, &opts)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, b, fmt.Errorf("reading body: %w", err)
	}
	return resp.StatusCode, resp.Header, b, nil
}

// jsToken markers in the home page: fn%28%22<token>%22%29
const (
	jsTokenStart = "fn%28%22"
	jsTokenEnd   = "%22%29"
)

// ScrapeJsToken extracts the jsToken from a home page body, or "".
func ScrapeJsToken(page string) string {
	_, after, ok := strings.Cut(page, jsTokenStart)
	if !ok {
		return ""
	}
	token, _, ok := strings.Cut(after, jsTokenEnd)
	if !ok {
		return ""
	}
	return token
}

// FetchJsToken scrapes the jsToken from the home page ("/", then
// "/main") and stores it for later calls.
func (p *ProbeClient) FetchJsToken(ctx context.Context) error {
	for _, path := range []string{"/", "/main"} {
		_, _, body, err := p.Do(ctx, http.MethodGet, path, nil, nil, "")
		if err != nil {
			return err
		}
		if t := ScrapeJsToken(string(body)); t != "" {
			p.SetJsToken(t)
			return nil
		}
	}
	return errors.New("terabox: jsToken not found in home page")
}
