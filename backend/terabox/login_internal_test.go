package terabox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fserrors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// credsMap is a config with the fake's credentials and no cookie.
func credsMap(ft *fakeTerabox) configmap.Simple {
	return configmap.Simple{
		"domain":   ft.baseURL(),
		"email":    fakeEmail,
		"password": obscure.MustObscure(fakePassword),
	}
}

// mkFs runs the real NewFs code path against the fake.
func mkFs(t *testing.T, ft *fakeTerabox, m configmap.Simple) (*Fs, error) {
	t.Helper()
	if m["domain"] == "" {
		m["domain"] = ft.baseURL()
	}
	f, err := newFs(context.Background(), "TestFake", "", m, ft.client())
	if err != nil {
		return nil, err
	}
	return f, nil
}

func loginCalls(ft *fakeTerabox) int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.loginCalls
}

func setFakeCookie(ft *fakeTerabox, v string) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.cookie = v
}

func shortLoginInterval(t *testing.T, d time.Duration) {
	old := loginInterval
	loginInterval = d
	t.Cleanup(func() { loginInterval = old })
}

func TestNewFsLogsInWithoutCookie(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	_, err := mkFs(t, ft, m)
	require.NoError(t, err)
	assert.Equal(t, 1, loginCalls(ft))
	assert.Equal(t, "ndus=fresh1; lang=en", m["cookie"])
	assert.Equal(t, 1, ft.hit("/api/check/login"))
}

func TestNewFsReusesStoredCookie(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	m["cookie"] = "ndus=" + ft.cookie
	_, err := mkFs(t, ft, m)
	require.NoError(t, err)
	assert.Equal(t, 0, loginCalls(ft))
}

func TestNewFsNoCredentials(t *testing.T) {
	ft := newFake(t)
	_, err := mkFs(t, ft, configmap.Simple{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rclone config")
	assert.Equal(t, 0, loginCalls(ft))
}

func TestCookieExpiresMidRunRelogsOnce(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	m["cookie"] = "ndus=" + ft.cookie
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)
	ft.mu.Lock()
	ft.badCookieAfter = ft.apiCalls + 5
	ft.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if _, err := f.call(context.Background(), listOpts("/"), false, nil); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	assert.Empty(t, errs)
	assert.Equal(t, 1, loginCalls(ft))
	assert.Equal(t, "ndus=fresh1; lang=en", m["cookie"])
}

func TestCookieDiesMidRunNoCreds(t *testing.T) {
	ft := newFake(t)
	m := configmap.Simple{"cookie": "ndus=" + ft.cookie}
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)
	before := ft.hit("/api/list")
	ft.mu.Lock()
	ft.badCookieAfter = ft.apiCalls + 5
	ft.mu.Unlock()
	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for range 8 {
		wg.Go(func() {
			for range 10 {
				if _, err := f.call(context.Background(), listOpts("/"), false, nil); err != nil {
					mu.Lock()
					errs = append(errs, err)
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	require.Len(t, errs, 8)
	for _, err := range errs {
		assert.True(t, errors.Is(err, api.ErrBadCookie), "err = %v", err)
		assert.True(t, fserrors.IsFatalError(err))
		assert.Contains(t, err.Error(), "rclone config reconnect TestFake:")
		assert.Contains(t, err.Error(), "rclone config update TestFake cookie")
	}
	assert.Equal(t, 0, loginCalls(ft))
	assert.LessOrEqual(t, ft.hit("/api/list")-before, 5+8)
}

func TestReauthPicksUpConfigUpdate(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	m["cookie"] = "ndus=" + ft.cookie
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)
	// The user runs `rclone config update` with a new browser cookie.
	setFakeCookie(ft, "updated")
	m["cookie"] = "updated"
	_, err = f.call(context.Background(), listOpts("/"), false, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, loginCalls(ft))
	assert.Equal(t, "ndus=updated; lang=en", f.currentCookie())
}

func TestLoginRateLimited(t *testing.T) {
	shortLoginInterval(t, time.Hour)
	ft := newFake(t)
	m := credsMap(ft)
	m["cookie"] = "ndus=" + ft.cookie
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)

	setFakeCookie(ft, "rotated-1")
	_, err = f.call(context.Background(), listOpts("/"), false, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, loginCalls(ft))

	setFakeCookie(ft, "rotated-2")
	_, err = f.call(context.Background(), listOpts("/"), false, nil)
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrBadCookie))
	assert.True(t, fserrors.IsFatalError(err))
	assert.Equal(t, 1, loginCalls(ft))
}

func TestReloginAfterInterval(t *testing.T) {
	shortLoginInterval(t, 0)
	ft := newFake(t)
	m := credsMap(ft)
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)
	setFakeCookie(ft, "rotated")
	_, err = f.call(context.Background(), listOpts("/"), false, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, loginCalls(ft))
	assert.Equal(t, "ndus=fresh2; lang=en", m["cookie"])
}

func TestLoginCaptchaFatal(t *testing.T) {
	ft := newFake(t)
	ft.captchaNext = true
	_, err := mkFs(t, ft, credsMap(ft))
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrBadCookie), "err = %v", err)
	assert.True(t, fserrors.IsFatalError(err))
	assert.Contains(t, err.Error(), "captcha")
	assert.Contains(t, err.Error(), "rclone config reconnect TestFake:")
	assert.Equal(t, 1, loginCalls(ft))
}

func TestLoginWrongPassword(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	m["password"] = obscure.MustObscure("not-the-password")
	_, err := mkFs(t, ft, m)
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrBadCookie), "err = %v", err)
	assert.Contains(t, err.Error(), "wrong email or password")
	assert.Equal(t, 1, loginCalls(ft))
}

func TestConfigWizardLogsIn(t *testing.T) {
	ft := newFake(t)
	m := credsMap(ft)
	out, err := configure(context.Background(), "TestFake", m, fs.ConfigIn{}, ft.client())
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.Equal(t, "ndus=fresh1; lang=en", m["cookie"])
	assert.Equal(t, 1, loginCalls(ft))
}

func TestConfigWizardCaptchaAsksForCookie(t *testing.T) {
	ft := newFake(t)
	ft.captchaNext = true
	m := credsMap(ft)
	out, err := configure(context.Background(), "TestFake", m, fs.ConfigIn{}, ft.client())
	require.NoError(t, err)
	require.NotNil(t, out)
	require.NotNil(t, out.Option)
	assert.Equal(t, "cookie", out.Option.Name)
	assert.Contains(t, out.Option.Help, "ndus")

	// The user pastes the browser's ndus value.
	out, err = configure(context.Background(), "TestFake", m, fs.ConfigIn{State: out.State, Result: ft.cookie}, ft.client())
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.Equal(t, "ndus="+ft.cookie+"; lang=en", m["cookie"])
}

func TestConfigWizardCookieOnly(t *testing.T) {
	ft := newFake(t)
	m := configmap.Simple{"domain": ft.baseURL(), "cookie": "ndus=" + ft.cookie}
	out, err := configure(context.Background(), "TestFake", m, fs.ConfigIn{}, ft.client())
	require.NoError(t, err)
	assert.Nil(t, out)
	assert.Equal(t, 0, loginCalls(ft))
	assert.Equal(t, 1, ft.hit("/api/check/login"))

	m["cookie"] = "ndus=bad"
	_, err = configure(context.Background(), "TestFake", m, fs.ConfigIn{}, ft.client())
	assert.True(t, errors.Is(err, api.ErrBadCookie), "err = %v", err)
}

func TestPasswordNotLogged(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	fs.SetLogger(slog.NewTextHandler(&lockedWriter{w: &buf, mu: &mu}, &slog.HandlerOptions{Level: slog.Level(-100)}))
	t.Cleanup(func() { fs.SetLogger(slog.Default().Handler()) })
	ci := fs.GetConfig(context.Background())
	oldLevel := ci.LogLevel
	ci.LogLevel = fs.LogLevelDebug
	t.Cleanup(func() { ci.LogLevel = oldLevel })

	ft := newFake(t)
	m := credsMap(ft)
	f, err := mkFs(t, ft, m)
	require.NoError(t, err)
	setFakeCookie(ft, "rotated")
	shortLoginInterval(t, 0)
	_, err = f.call(context.Background(), listOpts("/"), false, nil)
	require.NoError(t, err)
	require.Equal(t, 2, loginCalls(ft))

	mu.Lock()
	defer mu.Unlock()
	logs := buf.String()
	assert.NotEmpty(t, logs)
	for _, secret := range []string{fakePassword, "fresh1", "fresh2", m["password"]} {
		assert.False(t, strings.Contains(logs, secret), "log contains %q", secret)
	}
}
