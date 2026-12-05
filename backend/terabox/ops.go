package terabox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/rest"
)

// taskTimeout is how long an async filemanager task is polled.
var taskTimeout = 2 * time.Minute

// trashRetryWait is the first wait before asking again to remove a
// just-deleted item from the trash; it doubles on each try.
var trashRetryWait = time.Second

const (
	// trashTries is how often a hard delete asks to remove the items
	// from the trash.
	trashTries = 5
	// errnoTrashNotReady is what recycle/delete answers right after the
	// delete, before the trash entry exists (seen live).
	errnoTrashNotReady = 31001
)

const (
	taskPollMin = 100 * time.Millisecond
	taskPollMax = 5 * time.Second
	// errnoExists is the errno of a target that already exists.
	errnoExists = -8
)

// fileManagerInterval is the least time between two filemanager calls
// of one Fs: Terabox accepts about one delete per second per account
// and refuses the rest with errno 31034 (seen live).
var fileManagerInterval = time.Second

// fileManager runs a filemanager operation (delete, copy, move,
// rename) on items and waits for it. For delete only items' Path is
// used. A failed item gives an *api.Error with that item's errno.
func (f *Fs) fileManager(ctx context.Context, opera string, items []api.OperationalItem) error {
	var list any = items
	if opera == "delete" {
		paths := make([]string, len(items))
		for i, it := range items {
			paths[i] = it.Path
		}
		list = paths
	}
	fl, err := json.Marshal(list)
	if err != nil {
		return err
	}
	async := "1"
	if opera == "copy" {
		async = "2"
	}
	opts := rest.Opts{
		Method:      http.MethodPost,
		Path:        "/api/filemanager",
		Parameters:  url.Values{"opera": {opera}, "async": {async}, "onnest": {"fail"}},
		Body:        strings.NewReader(url.Values{"filelist": {string(fl)}}.Encode()),
		ContentType: "application/x-www-form-urlencoded",
	}
	if err := f.fmLimit.Wait(ctx); err != nil {
		return err
	}
	var r api.ResponseOperational
	_, err = f.call(ctx, &opts, true, &r)
	for _, it := range r.Info {
		if it.Errno != 0 {
			return &api.Error{Errno: it.Errno, Message: fmt.Sprintf("%s %q failed", opera, it.Path)}
		}
	}
	if err != nil {
		return err
	}
	if r.TaskID != 0 {
		return f.waitTask(ctx, r.TaskID)
	}
	return nil
}

// waitTask polls an async task until it ends or taskTimeout passes.
func (f *Fs) waitTask(ctx context.Context, id int64) error {
	deadline := time.Now().Add(taskTimeout)
	sleep := taskPollMin
	for {
		t := time.NewTimer(min(sleep, max(time.Until(deadline), 0)))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
		opts := rest.Opts{
			Method:     http.MethodGet,
			Path:       "/share/taskquery",
			Parameters: url.Values{"taskid": {strconv.FormatInt(id, 10)}},
		}
		var r api.ResponseTask
		if _, err := f.call(ctx, &opts, false, &r); err != nil {
			return fmt.Errorf("terabox: task %d: %w", id, err)
		}
		for _, it := range r.List {
			if it.ErrorCode != 0 {
				return fmt.Errorf("terabox: task %d failed: %w", id, &api.Error{Errno: it.ErrorCode})
			}
		}
		switch r.Status {
		case "success":
			return nil
		case "failed":
			return fmt.Errorf("terabox: task %d failed: %w", id, &api.Error{Errno: r.TaskErrno})
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("terabox: task %d still %q after %v", id, r.Status, taskTimeout)
		}
		sleep = min(sleep*2, taskPollMax)
	}
}

// mkdirAbs creates the directory at Terabox path p (the API creates the
// parents). An existing directory is fine; an existing file is not.
func (f *Fs) mkdirAbs(ctx context.Context, p string) error {
	if p == "/" {
		return nil
	}
	var r api.ResponseCreate
	err := f.callMultipart(ctx, "", "/api/create", url.Values{"isdir": {"1"}, "rtype": {"0"}}, [][2]string{
		{"path", p}, {"isdir", "1"}, {"rtype", "0"},
	}, &r)
	if isErrno(err, errnoExists) {
		return nil
	}
	return err
}

// Mkdir makes the directory and its parents.
func (f *Fs) Mkdir(ctx context.Context, dir string) error {
	p := f.absPath(dir)
	if p == "/" {
		return nil
	}
	err := f.mkdirAbs(ctx, p)
	if err != nil {
		return err
	}
	// mkdirAbs accepts -8 for an existing file too: check.
	it, err := f.stat(ctx, dir, false)
	if err != nil {
		return err
	}
	if it.Isdir == 0 {
		return fmt.Errorf("terabox: can't make directory %q: %w", dir, fs.ErrorIsFile)
	}
	return nil
}

// deletePaths deletes the items at Terabox paths ps (moving them to the
// trash). With hard_delete it then removes them from the trash by id;
// it never empties the whole trash.
func (f *Fs) deletePaths(ctx context.Context, ps []string, ids []uint64) error {
	items := make([]api.OperationalItem, len(ps))
	for i, p := range ps {
		items[i] = api.OperationalItem{Path: p}
	}
	if err := f.fileManager(ctx, "delete", items); err != nil {
		if isErrno(err, errnoNotFound) {
			return fs.ErrorObjectNotFound
		}
		return err
	}
	if !f.opt.HardDelete || len(ids) == 0 {
		return nil
	}
	f.removeFromTrash(ctx, ids)
	return nil
}

// removeFromTrash removes the items with ids from the trash, waiting for
// their trash entries to appear. The items are already deleted, so a
// failure here is logged, not returned: a retried delete would only
// find them gone.
func (f *Fs) removeFromTrash(ctx context.Context, ids []uint64) {
	fl, _ := json.Marshal(ids)
	wait := trashRetryWait
	var err error
	for try := 1; try <= trashTries; try++ {
		opts := rest.Opts{
			Method:      http.MethodPost,
			Path:        "/api/recycle/delete",
			Body:        strings.NewReader(url.Values{"fidlist": {string(fl)}}.Encode()),
			ContentType: "application/x-www-form-urlencoded",
		}
		if _, err = f.call(ctx, &opts, true, nil); !isErrno(err, errnoTrashNotReady) || try == trashTries {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			err = ctx.Err()
		case <-t.C:
		}
		if ctx.Err() != nil {
			break
		}
		wait *= 2
	}
	if err != nil {
		fs.Errorf(f, "hard_delete: deleted, but removing %d item(s) from the trash failed (they stay there until rclone cleanup): %v", len(ids), err)
	}
}

// purgeCheck deletes dir, which must be empty if check.
func (f *Fs) purgeCheck(ctx context.Context, dir string, check bool) error {
	p := f.absPath(dir)
	if p == "/" {
		return errors.New("terabox: refusing to remove the root of the drive")
	}
	it, err := f.stat(ctx, dir, false)
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return fs.ErrorDirNotFound
	}
	if err != nil {
		return err
	}
	if it.Isdir == 0 {
		return fs.ErrorIsFile
	}
	if check {
		empty := true
		if err := f.listAll(ctx, dir, func(*api.Item) bool { empty = false; return true }); err != nil {
			return err
		}
		if !empty {
			return fs.ErrorDirectoryNotEmpty
		}
	}
	err = f.deletePaths(ctx, []string{p}, []uint64{it.ID})
	if errors.Is(err, fs.ErrorObjectNotFound) {
		return fs.ErrorDirNotFound
	}
	return err
}

// Rmdir removes the directory if it is empty.
func (f *Fs) Rmdir(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, true)
}

// Purge removes the directory and everything in it.
func (f *Fs) Purge(ctx context.Context, dir string) error {
	return f.purgeCheck(ctx, dir, false)
}

// Remove deletes the object.
func (o *Object) Remove(ctx context.Context) error {
	return o.fs.deletePaths(ctx, []string{o.fs.absPath(o.remote)}, []uint64{o.id})
}

// CleanUp empties the trash.
func (f *Fs) CleanUp(ctx context.Context) error {
	opts := rest.Opts{
		Method:     http.MethodPost,
		Path:       "/api/recycle/clear",
		Parameters: url.Values{"async": {"1"}},
	}
	_, err := f.call(ctx, &opts, true, nil)
	return err
}

// copyOrMove copies or moves src to remote. An existing file at remote
// is deleted first: Terabox refuses to overwrite (D11).
func (f *Fs) copyOrMove(ctx context.Context, opera string, src fs.Object, remote string) (fs.Object, error) {
	srcObj, ok := src.(*Object)
	if !ok {
		if opera == "copy" {
			return nil, fs.ErrorCantCopy
		}
		return nil, fs.ErrorCantMove
	}
	from := srcObj.fs.absPath(srcObj.remote)
	to := f.absPath(remote)
	if from == to {
		return nil, fmt.Errorf("terabox: can't %s %q onto itself", opera, remote)
	}
	if err := f.prepareTarget(ctx, remote, to, strings.EqualFold(from, to)); err != nil {
		return nil, err
	}
	err := f.fileManager(ctx, opera, []api.OperationalItem{{
		Path:        from,
		Destination: path.Dir(to),
		NewName:     path.Base(to),
		OnDuplicate: "overwrite",
	}})
	if err != nil {
		return nil, err
	}
	return f.NewObject(ctx, remote)
}

// prepareTarget makes the parent of Terabox path to and deletes a file
// already at remote (unless sameName: a case-only rename).
func (f *Fs) prepareTarget(ctx context.Context, remote, to string, sameName bool) error {
	if !sameName {
		it, err := f.stat(ctx, remote, false)
		switch {
		case err == nil && it.Isdir != 0:
			return fs.ErrorIsDir
		case err == nil:
			if err := f.deletePaths(ctx, []string{to}, []uint64{it.ID}); err != nil && !errors.Is(err, fs.ErrorObjectNotFound) {
				return err
			}
		case !errors.Is(err, fs.ErrorObjectNotFound):
			return err
		}
	}
	return f.mkdirAbs(ctx, path.Dir(to))
}

// Copy src to remote server-side.
func (f *Fs) Copy(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	return f.copyOrMove(ctx, "copy", src, remote)
}

// Move src to remote server-side.
func (f *Fs) Move(ctx context.Context, src fs.Object, remote string) (fs.Object, error) {
	return f.copyOrMove(ctx, "move", src, remote)
}

// DirMove moves srcRemote in src to dstRemote in f server-side.
func (f *Fs) DirMove(ctx context.Context, src fs.Fs, srcRemote, dstRemote string) error {
	srcFs, ok := src.(*Fs)
	if !ok {
		return fs.ErrorCantDirMove
	}
	from := srcFs.absPath(srcRemote)
	to := f.absPath(dstRemote)
	if from == "/" || to == "/" {
		return errors.New("terabox: can't move the root of the drive")
	}
	if !strings.EqualFold(from, to) {
		_, err := f.stat(ctx, dstRemote, false)
		if err == nil {
			return fs.ErrorDirExists
		}
		if !errors.Is(err, fs.ErrorObjectNotFound) {
			return err
		}
	}
	if err := f.mkdirAbs(ctx, path.Dir(to)); err != nil {
		return err
	}
	err := f.fileManager(ctx, "move", []api.OperationalItem{{
		Path:        from,
		Destination: path.Dir(to),
		NewName:     path.Base(to),
		OnDuplicate: "fail",
	}})
	if isErrno(err, errnoExists) {
		return fs.ErrorDirExists
	}
	if isErrno(err, errnoNotFound) {
		return fs.ErrorDirNotFound
	}
	return err
}

// Check the interfaces are satisfied
var (
	_ fs.Purger     = (*Fs)(nil)
	_ fs.Copier     = (*Fs)(nil)
	_ fs.Mover      = (*Fs)(nil)
	_ fs.DirMover   = (*Fs)(nil)
	_ fs.CleanUpper = (*Fs)(nil)
)
