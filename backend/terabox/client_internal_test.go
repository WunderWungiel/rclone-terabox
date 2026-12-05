package terabox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/rclone/rclone/lib/rest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fastBackoff makes rate-limit waits short for the test.
func fastBackoff(t *testing.T) {
	old := rateLimitBackoff
	rateLimitBackoff = time.Millisecond
	t.Cleanup(func() { rateLimitBackoff = old })
}

func listOpts(dir string) *rest.Opts {
	return &rest.Opts{Method: http.MethodGet, Path: "/api/list", Parameters: url.Values{"dir": {dir}}}
}

// renameOpts is a filemanager call the fake answers with errno 0
// without touching its tree (opera "noop").
func renameOpts() *rest.Opts {
	return &rest.Opts{
		Method:      http.MethodPost,
		Path:        "/api/filemanager",
		Parameters:  url.Values{"opera": {"noop"}},
		Body:        strings.NewReader(url.Values{"filelist": {`[{"path":"/a","newname":"b"}]`}}.Encode()),
		ContentType: "application/x-www-form-urlencoded",
	}
}

func TestRetryOnRateLimit(t *testing.T) {
	fastBackoff(t)
	ft := newFake(t)
	ft.failNext["/api/list"] = []int{31034, 31034}
	f := newTestFs(context.Background(), t, ft, nil)
	var out api.ResponseList
	_, err := f.call(context.Background(), listOpts("/"), false, &out)
	require.NoError(t, err)
	assert.Equal(t, 3, ft.hit("/api/list"))
}

func TestRateLimitBounded(t *testing.T) {
	fastBackoff(t)
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 3
	ft := newFake(t)
	ft.alwaysErrno["/api/list"] = 31034
	f := newTestFs(ctx, t, ft, nil)
	start := time.Now()
	_, err := f.call(ctx, listOpts("/"), false, nil)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 31034, apiErr.Errno)
	assert.Equal(t, 3, ft.hit("/api/list"))
	assert.Less(t, time.Since(start), time.Second)
}

func TestRetryHTTP(t *testing.T) {
	fastBackoff(t)
	for _, status := range []int{429, 500, 502, 503, 504, 509} {
		ft := newFake(t)
		ft.failHTTP["/api/list"] = []int{status}
		f := newTestFs(context.Background(), t, ft, nil)
		_, err := f.call(context.Background(), listOpts("/"), false, nil)
		require.NoError(t, err, "status %d", status)
		assert.Equal(t, 2, ft.hit("/api/list"), "status %d", status)
	}
	ft := newFake(t)
	ft.failHTTP["/api/list"] = []int{400}
	f := newTestFs(context.Background(), t, ft, nil)
	_, err := f.call(context.Background(), listOpts("/"), false, nil)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 400, apiErr.Status)
	assert.Equal(t, 1, ft.hit("/api/list"))
}

func TestRetryRewindsBody(t *testing.T) {
	ft := newFake(t)
	ft.failHTTP["/api/filemanager"] = []int{500}
	f := newTestFs(context.Background(), t, ft, nil)
	f.jsToken = ft.jsToken
	_, err := f.call(context.Background(), renameOpts(), true, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, ft.hit("/api/filemanager"))
	assert.Equal(t, `[{"path":"/a","newname":"b"}]`, ft.forms["/api/filemanager"].Get("filelist"))
}

func TestBadCookieClassified(t *testing.T) {
	assert.True(t, api.IsBadCookie(&api.Error{Errno: 104}))
	assert.True(t, api.IsBadCookie(&api.Error{Errno: -6, Header: http.Header{}}))
	assert.True(t, api.IsBadCookie(&api.Error{Errno: -6}))
	assert.False(t, api.IsBadCookie(&api.Error{Errno: -6, Header: http.Header{"Url-Domain-Prefix": {"dm"}}}))
	assert.False(t, api.IsBadCookie(&api.Error{Errno: -9}))

	ft := newFake(t)
	f := newTestFs(context.Background(), t, ft, configmap.Simple{"cookie": "ndus=expired"})
	require.Nil(t, f.recoverAuth)
	_, err := f.call(context.Background(), listOpts("/"), false, nil)
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrBadCookie), "err = %v", err)
	assert.True(t, fserrors.IsFatalError(err))
	assert.False(t, fserrors.ShouldRetry(err))
	assert.Contains(t, err.Error(), "rclone config reconnect TestFake:")
	assert.Contains(t, err.Error(), "rclone config update TestFake cookie")
	assert.Equal(t, 1, ft.hit("/api/list"))
}

func TestMinus6WithPrefixSwitchesBaseURL(t *testing.T) {
	ft := newFake(t)
	ft.domainPrefix = "dm"
	m := configmap.Simple{}
	f := newTestFs(context.Background(), t, ft, m)
	_, err := f.call(context.Background(), listOpts("/"), false, nil)
	require.NoError(t, err)
	require.Len(t, ft.hosts, 2)
	assert.True(t, strings.HasPrefix(ft.hosts[0], "www.terabox.test:"), ft.hosts[0])
	assert.True(t, strings.HasPrefix(ft.hosts[1], "dm.terabox.test:"), ft.hosts[1])
	want := strings.Replace(ft.baseURL(), "www.", "dm.", 1)
	assert.Equal(t, want, m["base_url"])
	assert.Equal(t, want, f.currentBaseURL())
}

func TestJsTokenRefreshNoStampede(t *testing.T) {
	ft := newFake(t)
	f := newTestFs(context.Background(), t, ft, nil)
	f.jsToken = "stale" // the fake only accepts "goodtoken"
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = f.call(context.Background(), renameOpts(), true, nil)
		})
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "goroutine %d", i)
	}
	assert.Equal(t, 1, ft.hit("/"))
}

func TestEnsureTokenFetchesOnce(t *testing.T) {
	ft := newFake(t)
	f := newTestFs(context.Background(), t, ft, nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := f.call(context.Background(), renameOpts(), true, nil)
			assert.NoError(t, err)
		})
	}
	wg.Wait()
	assert.Equal(t, 1, ft.hit("/"))
	assert.Equal(t, 8, ft.hit("/api/filemanager"))
}

func TestStaleTokenTwiceFails(t *testing.T) {
	ft := newFake(t)
	ft.tokenAlwaysStale = true
	f := newTestFs(context.Background(), t, ft, nil)
	f.jsToken = "stale"
	_, err := f.call(context.Background(), renameOpts(), true, nil)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 450016, apiErr.Errno)
	assert.Equal(t, 1, ft.hit("/"))
	assert.Equal(t, 2, ft.hit("/api/filemanager"))
}

func TestCookieNotLogged(t *testing.T) {
	const secret = "SECRETCOOKIEVALUE123"
	var buf bytes.Buffer
	var mu sync.Mutex
	fs.SetLogger(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.Level(-100)}))
	t.Cleanup(func() { fs.SetLogger(slog.Default().Handler()) })
	ci := fs.GetConfig(context.Background())
	oldLevel := ci.LogLevel
	ci.LogLevel = fs.LogLevelDebug
	t.Cleanup(func() { ci.LogLevel = oldLevel })
	ctx := context.Background()
	ft := newFake(t)
	f := newTestFs(ctx, t, ft, configmap.Simple{"cookie": "ndus=" + secret})
	_, err := f.call(ctx, listOpts("/"), false, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), secret)
	mu.Lock()
	defer mu.Unlock()
	assert.NotEmpty(t, buf.String(), "expected some debug logging")
	assert.NotContains(t, buf.String(), secret)
}

type lockedWriter struct {
	w  *bytes.Buffer
	mu *sync.Mutex
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
