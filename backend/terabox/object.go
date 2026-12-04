package terabox

import (
	"context"
	"encoding/hex"
	"io"
	"strconv"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// Object describes a Terabox file.
type Object struct {
	fs      *Fs
	remote  string
	id      uint64
	size    int64
	modTime time.Time
	md5     string // TeraboxHash, plain hex
	dlink   string
}

// itemModTime is the modification time of it: local_mtime (sent at
// upload, D4), else the server's.
func itemModTime(it *api.Item) time.Time {
	if it.LocalMtime > 0 {
		return time.Unix(it.LocalMtime, 0)
	}
	return time.Unix(it.ServerModifiedTime, 0)
}

// plainMD5 returns s as plain hex, decoding Terabox's obfuscated form
// (D3) if s isn't hex already.
func plainMD5(s string) string {
	if _, err := hex.DecodeString(s); err == nil {
		return s
	}
	return api.DecodeMD5(s)
}

// itemToObject makes an Object at remote from it.
func (f *Fs) itemToObject(remote string, it *api.Item) *Object {
	return &Object{
		fs:      f,
		remote:  remote,
		id:      it.ID,
		size:    it.Size,
		modTime: itemModTime(it),
		md5:     plainMD5(it.MD5),
		dlink:   it.DownloadLink,
	}
}

// Fs returns the parent Fs.
func (o *Object) Fs() fs.Info { return o.fs }

// String returns the remote path.
func (o *Object) String() string {
	if o == nil {
		return "<nil>"
	}
	return o.remote
}

// Remote returns the remote path.
func (o *Object) Remote() string { return o.remote }

// Size returns the size in bytes.
func (o *Object) Size() int64 { return o.size }

// ModTime returns the modification time.
func (o *Object) ModTime(ctx context.Context) time.Time { return o.modTime }

// ID returns the Terabox fs_id.
func (o *Object) ID() string { return strconv.FormatUint(o.id, 10) }

// Storable says the object can be stored.
func (o *Object) Storable() bool { return true }

// Hash returns the hash of type t. MD5 is known only for files of at
// most one block, where Terabox's md5 is the content MD5 (D3).
func (o *Object) Hash(ctx context.Context, t hash.Type) (string, error) {
	switch t {
	case TeraboxHash:
		return o.md5, nil
	case hash.MD5:
		if o.size <= blockSize {
			return o.md5, nil
		}
		return "", nil
	}
	return "", hash.ErrUnsupported
}

// SetModTime is not possible without uploading again.
func (o *Object) SetModTime(ctx context.Context, modTime time.Time) error {
	return fs.ErrorCantSetModTimeWithoutDelete
}

// Open opens the object for reading.
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	return nil, errNotImplemented
}

// Update replaces the object's content.
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	return errNotImplemented
}

// Remove deletes the object.
func (o *Object) Remove(ctx context.Context) error { return errNotImplemented }

// Check the interfaces are satisfied
var (
	_ fs.Object = (*Object)(nil)
	_ fs.IDer   = (*Object)(nil)
)
