package terabox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/hash"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mkRootFs runs the real NewFs code path against the fake at root.
func mkRootFs(t *testing.T, ft *fakeTerabox, root string) (*Fs, error) {
	t.Helper()
	m := configmap.Simple{"domain": ft.baseURL(), "cookie": "ndus=" + ft.cookie}
	return newFs(context.Background(), "TestFake", root, m, ft.client())
}

func TestNewFsBadCookie(t *testing.T) {
	ft := newFake(t)
	m := configmap.Simple{"domain": ft.baseURL(), "cookie": "ndus=wrong"}
	_, err := newFs(context.Background(), "TestFake", "", m, ft.client())
	require.Error(t, err)
	assert.True(t, errors.Is(err, api.ErrBadCookie), "got %v", err)
}

func TestNewFsRootIsFile(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/dir/f.txt", []byte("hello"))
	f, err := mkRootFs(t, ft, "dir/f.txt")
	require.ErrorIs(t, err, fs.ErrorIsFile)
	require.NotNil(t, f)
	assert.Equal(t, "dir", f.Root())

	// a directory root, or one that doesn't exist yet, is not a file
	f, err = mkRootFs(t, ft, "dir")
	require.NoError(t, err)
	assert.Equal(t, "dir", f.Root())
	_, err = mkRootFs(t, ft, "nope/deeper")
	require.NoError(t, err)
}

func TestNewFsFeatures(t *testing.T) {
	ft := newFake(t)
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	assert.True(t, f.Features().CanHaveEmptyDirectories)
	assert.True(t, f.Features().CaseInsensitive)
}

func TestListPaging(t *testing.T) {
	ft := newFake(t)
	for i := range 2499 {
		ft.addFile(fmt.Sprintf("/big/f%04d", i), []byte("x"))
	}
	ft.addFile("/big/sub/inner", []byte("y"))
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)

	before := ft.hit("/api/list")
	entries, err := f.List(context.Background(), "big")
	require.NoError(t, err)
	assert.Len(t, entries, 2500)
	assert.Equal(t, 3, ft.hit("/api/list")-before)

	var dir fs.Directory
	for _, e := range entries {
		if d, ok := e.(fs.Directory); ok {
			dir = d
		}
	}
	require.NotNil(t, dir)
	assert.Equal(t, "big/sub", dir.Remote())
	assert.NotEmpty(t, dir.ID())
	o, ok := entries[0].(fs.Object)
	require.True(t, ok)
	assert.Equal(t, "big/f0000", o.Remote())
	assert.Equal(t, int64(1), o.Size())

	_, err = f.List(context.Background(), "missing")
	assert.ErrorIs(t, err, fs.ErrorDirNotFound)
}

func TestListUnderRoot(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/r/a/b.txt", []byte("b"))
	f, err := mkRootFs(t, ft, "r")
	require.NoError(t, err)
	entries, err := f.List(context.Background(), "a")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, "a/b.txt", entries[0].Remote())
}

func TestNewObjectIsDir(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/d/f.txt", []byte("abc"))
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	_, err = f.NewObject(context.Background(), "d")
	assert.ErrorIs(t, err, fs.ErrorIsDir)
	_, err = f.NewObject(context.Background(), "d/missing")
	assert.ErrorIs(t, err, fs.ErrorObjectNotFound)
	o, err := f.NewObject(context.Background(), "d/f.txt")
	require.NoError(t, err)
	assert.Equal(t, "d/f.txt", o.Remote())
	assert.Equal(t, int64(3), o.Size())
	ider, ok := o.(fs.IDer)
	require.True(t, ok)
	assert.NotEmpty(t, ider.ID())
}

func TestAboutComputesFree(t *testing.T) {
	ft := newFake(t)
	ft.quota = map[string]any{"errno": 0, "total": 1000, "used": 300, "free": 1000}
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	u, err := f.About(context.Background())
	require.NoError(t, err)
	require.NotNil(t, u.Total)
	require.NotNil(t, u.Used)
	require.NotNil(t, u.Free)
	assert.Equal(t, int64(1000), *u.Total)
	assert.Equal(t, int64(300), *u.Used)
	assert.Equal(t, int64(700), *u.Free)
}

func TestHashHonoursType(t *testing.T) {
	ft := newFake(t)
	small := bytes.Repeat([]byte("a"), 1024)
	big := bytes.Repeat([]byte("b"), 5<<20)
	ft.addFile("/small", small)
	ft.addFile("/big", big)
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	ctx := context.Background()
	assert.True(t, f.Hashes().Contains(hash.MD5))
	assert.True(t, f.Hashes().Contains(TeraboxHash))

	o, err := f.NewObject(ctx, "small")
	require.NoError(t, err)
	h, err := o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, md5hex(small), h)
	h, err = o.Hash(ctx, TeraboxHash)
	require.NoError(t, err)
	assert.Equal(t, md5hex(small), h)

	o, err = f.NewObject(ctx, "big")
	require.NoError(t, err)
	h, err = o.Hash(ctx, hash.MD5)
	require.NoError(t, err)
	assert.Equal(t, "", h)
	h, err = o.Hash(ctx, TeraboxHash)
	require.NoError(t, err)
	assert.Equal(t, ft.md5Of("/big"), h)

	_, err = o.Hash(ctx, hash.SHA1)
	assert.ErrorIs(t, err, hash.ErrUnsupported)
}

func TestItemMD5Decoded(t *testing.T) {
	f := &Fs{}
	// from testdata/blockhash.json: create's obfuscated md5 of the 20 MiB file
	o := f.itemToObject("x", &api.Item{Size: 20971520, MD5: "c174ccae3h10356bc33b7520e7a86b3a"})
	assert.Equal(t, "b8bbf884c05789c96e03a6d5c2183047", o.md5)
	o = f.itemToObject("x", &api.Item{Size: 1, MD5: "e1e1d3d40573127e9ee0480caf1283d6"})
	assert.Equal(t, "e1e1d3d40573127e9ee0480caf1283d6", o.md5)
}

func TestModTime(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/m", []byte("m"))
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	assert.Equal(t, time.Second, f.Precision())
	o, err := f.NewObject(context.Background(), "m")
	require.NoError(t, err)
	assert.True(t, o.ModTime(context.Background()).Equal(time.Unix(1600000000, 0)))
}

// TestOverviewMatchesFs keeps the registered overview in step with what
// the backend really offers.
func TestOverviewMatchesFs(t *testing.T) {
	ft := newFake(t)
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	ri, err := fs.Find("terabox")
	require.NoError(t, err)
	ov := ri.Overview
	require.NotNil(t, ov)

	var features []string
	for name, on := range f.Features().Enabled() {
		if on {
			features = append(features, name)
		}
	}
	assert.ElementsMatch(t, features, ov.Features)
	var hashes []string
	for _, ht := range f.Hashes().Array() {
		hashes = append(hashes, ht.String())
	}
	assert.ElementsMatch(t, hashes, ov.Hashes)
	assert.Equal(t, int64(f.Precision()), ov.Precision)
	assert.Equal(t, "Passing", ov.IntegrationTests)
	assert.Equal(t, "Hash", ov.DataIntegrity)
}

// TestDefaultEncoding pins the encoder to what `rclone test info
// --terabox-encoding None` found unsafe (see "File names" in docs/terabox.md).
func TestDefaultEncoding(t *testing.T) {
	enc := defaultEncoding
	for _, name := range []string{
		"a*b", "a:b", "a<b", "a>b", "a?b", `a"b`, `a\b`, "a|b", "a/b",
		"a\x01b", "a\tb", "a\nb", "a\x1fb", "a\x7fb", "a\xbf\xfeb",
		"ab ", "ab.", ".", "..",
	} {
		assert.NotEqual(t, name, enc.FromStandardName(name), "%q must be encoded", name)
		assert.Equal(t, name, enc.Decode(enc.FromStandardName(name)), "%q must round-trip", name)
	}
	for _, name := range []string{
		" ab", ".ab", "~ab", "a#b", "a%b", "a&b", "a+b", "a'b", "a`b", "a$b",
		"a;b", "a!b", "a[b]", "a b", "a.b", "ü ñ ï",
	} {
		assert.Equal(t, name, enc.FromStandardName(name), "%q is safe and must not be encoded", name)
	}
}

// TestNewObjectInvalidName: filemetas answers errno 12 ("Some files
// already exist") with info[0].errno -7 for a name Terabox refuses
// (seen live for emoji). The error must say the name is invalid.
func TestNewObjectInvalidName(t *testing.T) {
	ft := newFake(t)
	f, err := mkRootFs(t, ft, "")
	require.NoError(t, err)
	_, err = f.NewObject(context.Background(), "emoji-\U0001F600.txt")
	require.Error(t, err)
	assert.True(t, isErrno(err, -7), "got %v", err)
	assert.Contains(t, err.Error(), "Invalid file name")
	assert.Contains(t, err.Error(), "emoji-\U0001F600.txt")
	assert.NotContains(t, err.Error(), "already exist")
}
