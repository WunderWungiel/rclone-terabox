package terabox

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (ft *fakeTerabox) isDir(p string) bool {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	it, ok := ft.tree[p]
	return ok && it.isDir
}

func (ft *fakeTerabox) exists(p string) bool {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	_, ok := ft.tree[p]
	return ok
}

func (ft *fakeTerabox) trashLen() int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return len(ft.trash)
}

func TestMkdirNestedAndExisting(t *testing.T) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	ctx := context.Background()
	require.NoError(t, f.Mkdir(ctx, "a/b/c"))
	assert.True(t, ft.isDir("/a/b/c"))
	assert.True(t, ft.isDir("/a/b"))
	require.NoError(t, f.Mkdir(ctx, "a/b/c"))
	require.NoError(t, f.Mkdir(ctx, ""))

	ft.addFile("/file", []byte("x"))
	assert.Error(t, f.Mkdir(ctx, "file"))
}

func TestRmdirNotEmpty(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/d/f", []byte("x"))
	f := mkUploadFs(t, ft, nil)
	ctx := context.Background()
	assert.ErrorIs(t, f.Rmdir(ctx, "d"), fs.ErrorDirectoryNotEmpty)
	require.NoError(t, f.Mkdir(ctx, "empty"))
	require.NoError(t, f.Rmdir(ctx, "empty"))
	assert.False(t, ft.exists("/empty"))
	assert.ErrorIs(t, f.Rmdir(ctx, "missing"), fs.ErrorDirNotFound)
}

func TestRmdirRoot(t *testing.T) {
	ft := newFake(t)
	f := mkUploadFs(t, ft, nil)
	assert.Error(t, f.Rmdir(context.Background(), ""))
	assert.Error(t, f.Purge(context.Background(), ""))
	assert.Equal(t, 0, ft.hit("/api/filemanager"))

	// the root of a sub-directory remote can go
	ft.addFile("/sub/x", nil)
	ft.mu.Lock()
	delete(ft.tree, "/sub/x")
	ft.mu.Unlock()
	fsub, err := mkRootFs(t, ft, "sub")
	require.NoError(t, err)
	require.NoError(t, fsub.Rmdir(context.Background(), ""))
	assert.False(t, ft.exists("/sub"))
}

func TestCopyMoveNames(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"a+b & c%20#.txt", "ü ñ.bin", "x y.txt"} {
		ft := newFake(t)
		ft.addFile("/src/"+name, []byte(name))
		f := mkUploadFs(t, ft, nil)
		src, err := f.NewObject(ctx, "src/"+name)
		require.NoError(t, err)

		c, err := f.Copy(ctx, src, "dst/"+name)
		require.NoError(t, err, name)
		assert.Equal(t, "dst/"+name, c.Remote())
		assert.Equal(t, []byte(name), ft.file("/dst/"+name))
		assert.Equal(t, []byte(name), ft.file("/src/"+name))

		m, err := f.Move(ctx, src, "moved/"+name)
		require.NoError(t, err, name)
		assert.Equal(t, "moved/"+name, m.Remote())
		assert.Equal(t, []byte(name), ft.file("/moved/"+name))
		assert.False(t, ft.exists("/src/"+name))
	}
}

func TestCopyMoveOverwrite(t *testing.T) {
	ctx := context.Background()
	ft := newFake(t)
	ft.addFile("/a", []byte("new a"))
	ft.addFile("/b", []byte("old b"))
	ft.addFile("/c", []byte("old c"))
	f := mkUploadFs(t, ft, nil)
	a, err := f.NewObject(ctx, "a")
	require.NoError(t, err)
	_, err = f.Copy(ctx, a, "b")
	require.NoError(t, err)
	assert.Equal(t, []byte("new a"), ft.file("/b"))
	_, err = f.Move(ctx, a, "c")
	require.NoError(t, err)
	assert.Equal(t, []byte("new a"), ft.file("/c"))
	assert.False(t, ft.exists("/a"))
}

func TestDirMoveExists(t *testing.T) {
	ctx := context.Background()
	ft := newFake(t)
	ft.addFile("/from/f", []byte("f"))
	ft.addFile("/to/g", []byte("g"))
	f := mkUploadFs(t, ft, nil)
	assert.ErrorIs(t, f.DirMove(ctx, f, "from", "to"), fs.ErrorDirExists)
	require.NoError(t, f.DirMove(ctx, f, "from", "new/place"))
	assert.Equal(t, []byte("f"), ft.file("/new/place/f"))
	assert.False(t, ft.exists("/from"))
}

func TestDirMoveRoots(t *testing.T) {
	ctx := context.Background()
	ft := newFake(t)
	ft.addFile("/r1/f", []byte("f"))
	f1, err := mkRootFs(t, ft, "r1")
	require.NoError(t, err)
	f2, err := mkRootFs(t, ft, "r2")
	require.NoError(t, err)
	require.NoError(t, f2.DirMove(ctx, f1, "", ""))
	assert.Equal(t, []byte("f"), ft.file("/r2/f"))
}

func TestTaskPollingTimeout(t *testing.T) {
	old := taskTimeout
	taskTimeout = 50 * time.Millisecond
	defer func() { taskTimeout = old }()
	ft := newFake(t)
	ft.taskStatus = "running"
	ft.addFile("/a", []byte("a"))
	f := mkUploadFs(t, ft, nil)
	a, err := f.NewObject(context.Background(), "a")
	require.NoError(t, err)
	_, err = f.Copy(context.Background(), a, "b")
	require.Error(t, err)
	ft.mu.Lock()
	var id int64
	for k := range ft.tasks {
		id = k
	}
	ft.mu.Unlock()
	assert.Contains(t, err.Error(), "task "+strconv.FormatInt(id, 10))
	polls := ft.hit("/share/taskquery")
	assert.GreaterOrEqual(t, polls, 1)
	assert.LessOrEqual(t, polls, 10)
}

func TestTaskFailed(t *testing.T) {
	ft := newFake(t)
	ft.taskErrorCode = -7
	ft.addFile("/a", []byte("a"))
	f := mkUploadFs(t, ft, nil)
	a, err := f.NewObject(context.Background(), "a")
	require.NoError(t, err)
	_, err = f.Copy(context.Background(), a, "b")
	var apiErr *api.Error
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, -7, apiErr.Errno)
}

func TestDeleteDoesNotClearTrash(t *testing.T) {
	ctx := context.Background()
	for _, hard := range []string{"false", "true"} {
		ft := newFake(t)
		ft.addFile("/f", []byte("x"))
		ft.addFile("/p/q", []byte("y"))
		f := mkUploadFs(t, ft, configmap.Simple{"hard_delete": hard})
		o, err := f.NewObject(ctx, "f")
		require.NoError(t, err)
		require.NoError(t, o.Remove(ctx))
		assert.False(t, ft.exists("/f"))
		require.NoError(t, f.Purge(ctx, "p"))
		assert.False(t, ft.exists("/p"))
		require.NoError(t, f.Mkdir(ctx, "e"))
		require.NoError(t, f.Rmdir(ctx, "e"))
		assert.Equal(t, 0, ft.hit("/api/recycle/clear"))
		if hard == "false" {
			assert.Equal(t, 3, ft.trashLen())
			assert.Equal(t, 0, ft.hit("/api/recycle/delete"))
		}
	}
}

func TestCleanUpClearsTrash(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/f", []byte("x"))
	f := mkUploadFs(t, ft, nil)
	o, err := f.NewObject(context.Background(), "f")
	require.NoError(t, err)
	require.NoError(t, o.Remove(context.Background()))
	require.NoError(t, f.CleanUp(context.Background()))
	assert.Equal(t, 1, ft.hit("/api/recycle/clear"))
	assert.Equal(t, 0, ft.trashLen())
}

func TestHardDelete(t *testing.T) {
	ctx := context.Background()
	ft := newFake(t)
	ft.addFile("/keep", []byte("k"))
	ft.addFile("/f", []byte("x"))
	f := mkUploadFs(t, ft, configmap.Simple{"hard_delete": "true"})
	k, err := f.NewObject(ctx, "keep")
	require.NoError(t, err)
	// something already in the trash must stay there
	plain := mkUploadFs(t, ft, nil)
	kp, err := plain.NewObject(ctx, "keep")
	require.NoError(t, err)
	require.NoError(t, kp.Remove(ctx))
	_ = k

	o, err := f.NewObject(ctx, "f")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
	assert.Equal(t, 1, ft.hit("/api/recycle/delete"))
	assert.Equal(t, 1, ft.trashLen())
	ft.mu.Lock()
	_, kept := ft.trash[kp.(*Object).id]
	ft.mu.Unlock()
	assert.True(t, kept)
	assert.Equal(t, 0, ft.hit("/api/recycle/clear"))
}

func TestRemoveMissing(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/f", []byte("x"))
	f := mkUploadFs(t, ft, nil)
	o, err := f.NewObject(context.Background(), "f")
	require.NoError(t, err)
	ft.mu.Lock()
	delete(ft.tree, "/f")
	ft.mu.Unlock()
	err = o.Remove(context.Background())
	assert.True(t, errors.Is(err, fs.ErrorObjectNotFound), "got %v", err)
}

// Live: recycle/delete right after a delete answers errno 31001 until
// the trash entry exists.
func TestHardDeleteTrashNotReadyYet(t *testing.T) {
	old := trashRetryWait
	trashRetryWait = time.Millisecond
	defer func() { trashRetryWait = old }()
	ctx := context.Background()
	ft := newFake(t)
	ft.addFile("/f", []byte("x"))
	ft.addFile("/g", []byte("y"))
	f := mkUploadFs(t, ft, configmap.Simple{"hard_delete": "true"})

	ft.failNext["/api/recycle/delete"] = []int{31001, 31001}
	o, err := f.NewObject(ctx, "f")
	require.NoError(t, err)
	require.NoError(t, o.Remove(ctx))
	assert.Equal(t, 3, ft.hit("/api/recycle/delete"))
	assert.Equal(t, 0, ft.trashLen())

	// never ready: the delete still succeeds (the item is in the trash)
	ft.alwaysErrno["/api/recycle/delete"] = 31001
	g, err := f.NewObject(ctx, "g")
	require.NoError(t, err)
	require.NoError(t, g.Remove(ctx))
	assert.False(t, ft.exists("/g"))
	assert.Equal(t, 1, ft.trashLen())
}

// Live (restic prune, 50 GiB soak): a delete answers errno 12 with
// info[0].errno 31034 (rate limit). It must be waited out and retried
// like any rate limit, not returned.
func TestDeleteItemRateLimitRetried(t *testing.T) {
	fastBackoff(t)
	ft := newFake(t)
	ft.addFile("/f", []byte("x"))
	f := mkUploadFs(t, ft, nil)
	o, err := f.NewObject(context.Background(), "f")
	require.NoError(t, err)
	ft.mu.Lock()
	ft.itemErrnoNext["/api/filemanager"] = []int{31034} // mkUploadFs: 2 low-level retries
	ft.mu.Unlock()
	require.NoError(t, o.Remove(context.Background()))
	assert.False(t, ft.exists("/f"))
	assert.Equal(t, 2, ft.hit("/api/filemanager"))
}

// A per-item errno that is not transient (-7) is still returned at once.
func TestDeleteItemErrnoNotRetried(t *testing.T) {
	ft := newFake(t)
	ft.addFile("/f", []byte("x"))
	f := mkUploadFs(t, ft, nil)
	o, err := f.NewObject(context.Background(), "f")
	require.NoError(t, err)
	ft.mu.Lock()
	ft.itemErrnoNext["/api/filemanager"] = []int{-7}
	ft.mu.Unlock()
	err = o.Remove(context.Background())
	assert.True(t, isErrno(err, -7), "got %v", err)
	assert.Equal(t, 1, ft.hit("/api/filemanager"))
}

// Live (deleting a 3232-file restic repository with 8 checkers):
// Terabox accepts about one filemanager delete per second per account
// and refuses the rest with item errno 31034. Calls are spaced so that
// concurrent deletes aren't refused.
func TestFileManagerCallsSpaced(t *testing.T) {
	fastBackoff(t)
	old := fileManagerInterval
	fileManagerInterval = 60 * time.Millisecond
	t.Cleanup(func() { fileManagerInterval = old })
	ft := newFake(t)
	ft.fmMinGap = 20 * time.Millisecond
	const n = 8
	for i := range n {
		ft.addFile("/f"+strconv.Itoa(i), []byte("x"))
	}
	f := mkUploadFs(t, ft, nil)
	ctx := context.Background()
	var objs []fs.Object
	for i := range n {
		o, err := f.NewObject(ctx, "f"+strconv.Itoa(i))
		require.NoError(t, err)
		objs = append(objs, o)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i, o := range objs {
		wg.Go(func() { errs[i] = o.Remove(ctx) })
	}
	wg.Wait()
	for i, err := range errs {
		assert.NoError(t, err, "remove %d", i)
	}
	ft.mu.Lock()
	defer ft.mu.Unlock()
	assert.Equal(t, 0, ft.fmLimited, "filemanager calls refused as too frequent")
}

// The other tests don't model the filemanager rate limit: don't space
// their calls a second apart.
func init() { fileManagerInterval = time.Millisecond }
