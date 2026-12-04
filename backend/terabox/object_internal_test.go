package terabox

import (
	"context"
	"io"
	"testing"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testContent is 100 distinct-ish bytes.
func testContent() []byte {
	b := make([]byte, 100)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

func openAll(t *testing.T, o fs.Object, options ...fs.OpenOption) ([]byte, error) {
	t.Helper()
	rc, err := o.Open(context.Background(), options...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func setupDownload(t *testing.T) (*fakeTerabox, fs.Object) {
	t.Helper()
	ft := newFake(t)
	ft.addFile("/d/f.bin", testContent())
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	o, err := f.NewObject(context.Background(), "d/f.bin")
	require.NoError(t, err)
	return ft, o
}

func TestOpenWhole(t *testing.T) {
	_, o := setupDownload(t)
	b, err := openAll(t, o)
	require.NoError(t, err)
	assert.Equal(t, testContent(), b)
}

func TestOpenRange(t *testing.T) {
	ft, o := setupDownload(t)
	b, err := openAll(t, o, &fs.RangeOption{Start: 10, End: 19})
	require.NoError(t, err)
	assert.Equal(t, testContent()[10:20], b)
	ft.mu.Lock()
	assert.Equal(t, "bytes=10-19", ft.lastRange)
	ft.mu.Unlock()

	b, err = openAll(t, o, &fs.SeekOption{Offset: 95})
	require.NoError(t, err)
	assert.Equal(t, testContent()[95:], b)
}

func TestOpenFallbackSign(t *testing.T) {
	ft, o := setupDownload(t)
	ft.metasNoDlink = true
	b, err := openAll(t, o, &fs.RangeOption{Start: 0, End: 4})
	require.NoError(t, err)
	assert.Equal(t, testContent()[:5], b)
	assert.Equal(t, 1, ft.hit("/api/download"))
	hi := fixtureBody(t, "homeinfo")["data"].(map[string]any)
	ft.mu.Lock()
	q := ft.queries["/api/download"]
	ft.mu.Unlock()
	assert.Equal(t, api.Sign(hi["sign3"].(string), hi["sign1"].(string)), q.Get("sign"))
}

func TestOpenRefetchesExpiredDlink(t *testing.T) {
	ft, o := setupDownload(t)
	b, err := openAll(t, o, &fs.RangeOption{Start: 0, End: 9})
	require.NoError(t, err)
	assert.Equal(t, testContent()[:10], b)
	metas := ft.hit("/api/filemetas")

	// the cached link expires: one refetch, then success
	ft.mu.Lock()
	ft.dlinkHits = 0
	ft.dlinkFail = 1
	ft.mu.Unlock()
	b, err = openAll(t, o, &fs.RangeOption{Start: 10, End: 19})
	require.NoError(t, err)
	assert.Equal(t, testContent()[10:20], b)
	assert.Equal(t, metas+1, ft.hit("/api/filemetas"))
	ft.mu.Lock()
	assert.Equal(t, 2, ft.dlinkHits)
	ft.dlinkHits = 0
	ft.dlinkFail = 2
	ft.mu.Unlock()

	// both fail: a plain error after exactly 2 dlink fetches
	_, err = openAll(t, o, &fs.RangeOption{Start: 20, End: 29})
	require.Error(t, err)
	ft.mu.Lock()
	assert.Equal(t, 2, ft.dlinkHits)
	ft.mu.Unlock()
}

func TestOpenServerIgnoresRange(t *testing.T) {
	ft, o := setupDownload(t)
	ft.ignoreRange = true
	b, err := openAll(t, o, &fs.RangeOption{Start: 10, End: 19})
	require.NoError(t, err)
	assert.Equal(t, testContent()[10:20], b)
	b, err = openAll(t, o, &fs.SeekOption{Offset: 90})
	require.NoError(t, err)
	assert.Equal(t, testContent()[90:], b)
}
