package terabox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var uploadMtime = time.Unix(1600000000, 0)

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.New(rand.NewSource(int64(n))).Read(b)
	return b
}

// mkUploadFs is an Fs on the fake with low-level-retries 2 and extra
// options.
func mkUploadFs(t *testing.T, ft *fakeTerabox, extra configmap.Simple) *Fs {
	t.Helper()
	return mkUploadFsClient(t, ft, extra, ft.client())
}

func mkUploadFsClient(t *testing.T, ft *fakeTerabox, extra configmap.Simple, client *http.Client) *Fs {
	t.Helper()
	ctx, ci := fs.AddConfig(context.Background())
	ci.LowLevelRetries = 2
	m := configmap.Simple{"domain": ft.baseURL(), "cookie": "ndus=" + ft.cookie}
	for k, v := range extra {
		m[k] = v
	}
	f, err := newFs(ctx, "TestFake", "", m, client)
	require.NoError(t, err)
	return f
}

func putBytes(ctx context.Context, f *Fs, remote string, data []byte) (fs.Object, error) {
	src := object.NewStaticObjectInfo(remote, uploadMtime, int64(len(data)), true, nil, nil)
	return f.Put(ctx, bytes.NewReader(data), src)
}

func createBlocks(t *testing.T, ft *fakeTerabox) []string {
	t.Helper()
	ft.mu.Lock()
	defer ft.mu.Unlock()
	var bl []string
	require.NoError(t, json.Unmarshal([]byte(ft.forms["/api/create"].Get("block_list")), &bl))
	return bl
}

func checkUpload(t *testing.T, size int) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	data := randBytes(size)
	o, err := putBytes(context.Background(), f, "dir/f.bin", data)
	require.NoError(t, err)
	assert.Equal(t, data, ft.file("/dir/f.bin"))
	assert.Equal(t, int64(size), o.Size())
	assert.True(t, o.ModTime(context.Background()).Equal(uploadMtime))
	var want []string
	for off := 0; off < size; off += chunkSize {
		want = append(want, md5hex(data[off:min(off+chunkSize, size)]))
	}
	assert.Equal(t, want, createBlocks(t, ft))
	h, err := o.Hash(context.Background(), TeraboxHash)
	require.NoError(t, err)
	assert.Equal(t, teraboxMD5(data), h)
	// precreate gets the placeholder list (D10)
	ft.mu.Lock()
	pre := ft.forms["/api/precreate"].Get("block_list")
	ft.mu.Unlock()
	assert.NotContains(t, pre, want[0])
}

func TestUploadSmall(t *testing.T)      { checkUpload(t, 1) }
func TestUploadExactChunk(t *testing.T) { checkUpload(t, chunkSize) }
func TestUploadMultiChunk(t *testing.T) {
	checkUpload(t, chunkSize+1)
	checkUpload(t, 5*chunkSize)
}

func TestUploadChunkMD5MismatchRetried(t *testing.T) {
	ft := newFake(t)
	ft.chunkBadMD5[1] = 1
	f := mkUploadFs(t, ft, nil)
	data := randBytes(3 * chunkSize)
	_, err := putBytes(context.Background(), f, "f.bin", data)
	require.NoError(t, err)
	assert.Equal(t, data, ft.file("/f.bin"))
	ft.mu.Lock()
	assert.Equal(t, 2, ft.chunkPosts[1])
	assert.Equal(t, 1, ft.chunkPosts[0])
	ft.mu.Unlock()
}

func TestUploadCancelNoCreate(t *testing.T) {
	ft := newFake(t)
	client := ft.client()
	f := mkUploadFsClient(t, ft, configmap.Simple{"upload_concurrency": "2"}, client)
	base := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ft.onChunk = func(seq int) {
		if seq == 0 {
			cancel()
		}
	}
	ft.chunkDelay = 20 * time.Millisecond
	_, err := putBytes(ctx, f, "f.bin", randBytes(6*chunkSize))
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
	assert.Equal(t, 0, ft.hit("/api/create"))
	assert.Nil(t, ft.file("/f.bin"))
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > base && time.Now().Before(deadline) {
		client.CloseIdleConnections()
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), base)
}

func TestUploadChunkPermanentFailNoCreate(t *testing.T) {
	ft := newFake(t)
	ft.chunkFail[2] = -1
	f := mkUploadFs(t, ft, nil)
	_, err := putBytes(context.Background(), f, "f.bin", randBytes(4*chunkSize))
	require.Error(t, err)
	assert.Equal(t, 0, ft.hit("/api/create"))
	ft.mu.Lock()
	assert.Equal(t, 2, ft.chunkPosts[2]) // low-level-retries
	ft.mu.Unlock()
}

func TestUploadCreateMD5Mismatch(t *testing.T) {
	ft := newFake(t)
	ft.badCreateMD5 = true
	f := mkUploadFs(t, ft, nil)
	_, err := putBytes(context.Background(), f, "f.bin", randBytes(100))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "md5")
}

func TestUploadTooBigFree(t *testing.T) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	src := object.NewStaticObjectInfo("huge", uploadMtime, 4<<30+1, true, nil, nil)
	_, err := f.Put(context.Background(), bytes.NewReader(nil), src)
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 58, apiErr.Errno)
	assert.Equal(t, 0, ft.hit("/api/precreate"))
}

func TestUploadPremiumAllowsBig(t *testing.T) {
	ft := newFake(t)
	ft.vip = true
	f := mkUploadFs(t, ft, nil)
	assert.NoError(t, f.checkSize(context.Background(), 4<<30+1))
	assert.Error(t, f.checkSize(context.Background(), 128<<30+1))
	assert.Equal(t, 1, ft.hit("/rest/2.0/membership/proxy/user"))
}

func TestUploadUnknownSize(t *testing.T) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	src := object.NewStaticObjectInfo("u", uploadMtime, -1, true, nil, nil)
	_, err := f.Put(context.Background(), bytes.NewReader([]byte("x")), src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown size")
}

func TestUpdateReplaces(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/u.txt", []byte("old content"))
	f := mkUploadFs(t, ft, nil)
	ctx := context.Background()
	o, err := f.NewObject(ctx, "u.txt")
	require.NoError(t, err)
	newData := []byte("brand new content")
	src := object.NewStaticObjectInfo("u.txt", uploadMtime, int64(len(newData)), true, nil, nil)
	require.NoError(t, o.Update(ctx, bytes.NewReader(newData), src))
	assert.Equal(t, newData, ft.file("/u.txt"))
	assert.Equal(t, int64(len(newData)), o.Size())
	ft.mu.Lock()
	assert.Equal(t, "3", ft.queries["/api/create"].Get("rtype"))
	ft.mu.Unlock()
	b, err := openAll(t, o)
	require.NoError(t, err)
	assert.Equal(t, newData, b)

	// Put onto an existing file replaces it too
	newer := []byte("newer")
	_, err = putBytes(ctx, f, "u.txt", newer)
	require.NoError(t, err)
	assert.Equal(t, newer, ft.file("/u.txt"))
}

func TestPutEmptyFile(t *testing.T) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	o, err := putBytes(context.Background(), f, "empty", nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), o.Size())
	assert.Equal(t, []byte(nil), ft.file("/empty"))
	assert.Equal(t, 0, ft.hit("/rest/2.0/pcs/superfile2"))
	assert.Equal(t, []string{emptyMD5}, createBlocks(t, ft))
}

func TestUploadConcurrencyLimit(t *testing.T) {
	ft := newFake(t)
	ft.chunkDelay = 30 * time.Millisecond
	f := mkUploadFs(t, ft, configmap.Simple{"upload_concurrency": "2"})
	_, err := putBytes(context.Background(), f, "f.bin", randBytes(6*chunkSize))
	require.NoError(t, err)
	ft.mu.Lock()
	assert.Equal(t, 2, ft.maxInFlight)
	ft.mu.Unlock()
}

func TestCreateMD5Decoded(t *testing.T) {
	// testdata/create_empty_ok.json: the obfuscated md5 of an empty file
	assert.Equal(t, emptyMD5, plainMD5("8e23f7635tb64136eddb0719602bc477"))
}
