package terabox

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/lib/readers"
	"github.com/rclone/rclone/lib/rest"
)

// Object describes a Terabox file.
type Object struct {
	fs      *Fs
	remote  string
	id      uint64
	size    int64
	modTime time.Time
	md5     string // TeraboxHash, plain hex

	mu    sync.Mutex // guards dlink
	dlink string     // cached download link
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

// downloadLink returns a download link for o: the cached one, else one
// from filemetas (dlink=1), else one from /api/download signed with the
// values of /api/home/info. The link is cached in o.
func (f *Fs) downloadLink(ctx context.Context, o *Object) (string, error) {
	o.mu.Lock()
	link := o.dlink
	o.mu.Unlock()
	if link != "" {
		return link, nil
	}
	it, err := f.stat(ctx, o.remote, true)
	if err != nil {
		return "", err
	}
	link = it.DownloadLink
	if link == "" {
		link, err = f.signedDownloadLink(ctx, o.id)
		if err != nil {
			return "", err
		}
	}
	o.mu.Lock()
	o.dlink = link
	o.mu.Unlock()
	return link, nil
}

// signedDownloadLink gets the download link of the file with id from
// /api/download.
func (f *Fs) signedDownloadLink(ctx context.Context, id uint64) (string, error) {
	var hi api.ResponseHomeInfo
	if _, err := f.call(ctx, &rest.Opts{Method: http.MethodGet, Path: "/api/home/info"}, false, &hi); err != nil {
		return "", err
	}
	opts := rest.Opts{
		Method: http.MethodGet,
		Path:   "/api/download",
		Parameters: url.Values{
			"type":       {"dlink"},
			"vip":        {"2"},
			"sign":       {api.Sign(hi.Data.Sign3, hi.Data.Sign1)},
			"timestamp":  {strconv.FormatInt(hi.Data.Timestamp, 10)},
			"need_speed": {"1"},
			"fidlist":    {"[" + strconv.FormatUint(id, 10) + "]"},
		},
	}
	var d api.ResponseDownload
	if _, err := f.call(ctx, &opts, false, &d); err != nil {
		return "", err
	}
	if len(d.DownloadLink) == 0 || d.DownloadLink[0].URL == "" {
		return "", errors.New("terabox: no download link for the file")
	}
	return d.DownloadLink[0].URL, nil
}

// Open opens the object for reading.
//
// The download host needs the cookie (D7). A link the host refuses
// (4xx) is fetched again once; a second refusal is returned. A body the
// host cuts short is resumed from the next byte (see resumingReader).
func (o *Object) Open(ctx context.Context, options ...fs.OpenOption) (io.ReadCloser, error) {
	fs.FixRangeOption(options, o.size)
	var offset, limit int64 = 0, -1
	var rest []fs.OpenOption
	for _, opt := range options {
		switch x := opt.(type) {
		case *fs.RangeOption:
			offset, limit = x.Decode(o.size)
		case *fs.SeekOption:
			offset, limit = x.Offset, -1
		default:
			rest = append(rest, opt)
		}
	}
	end := o.size - 1
	if limit >= 0 && offset+limit-1 < end {
		end = offset + limit - 1
	}
	body, err := o.open(ctx, options, offset, limit)
	if err != nil {
		return nil, err
	}
	return &resumingReader{ctx: ctx, o: o, options: rest, body: body, pos: offset, end: end}, nil
}

// open GETs the object's content with options, which ask for limit
// bytes (-1: all) from offset.
func (o *Object) open(ctx context.Context, options []fs.OpenOption, offset, limit int64) (io.ReadCloser, error) {
	for attempt := 1; ; attempt++ {
		link, err := o.fs.downloadLink(ctx, o)
		if err != nil {
			return nil, err
		}
		resp, err := o.fs.fetch(ctx, link, options)
		var apiErr *api.Error
		if attempt == 1 && errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500 {
			fs.Debugf(o, "download link refused (HTTP %d): fetching a new one", apiErr.Status)
			o.mu.Lock()
			if o.dlink == link {
				o.dlink = ""
			}
			o.mu.Unlock()
			continue
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK && (offset > 0 || limit >= 0) {
			// The host ignored Range: cut the range out of the whole body.
			if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("terabox: skipping to offset %d: %w", offset, err)
			}
			return readers.NewLimitedReadCloser(resp.Body, limit), nil
		}
		return resp.Body, nil
	}
}

// resumingReader reads bytes pos..end of o. When the download host cuts
// the body short (an error, or EOF before end), it opens the rest of the
// range again and carries on. It gives up after the low-level retries
// count of cuts in a row that delivered no bytes.
type resumingReader struct {
	ctx     context.Context
	o       *Object
	options []fs.OpenOption // the caller's options without Range/Seek
	body    io.ReadCloser
	pos     int64 // offset of the next byte
	end     int64 // offset of the last byte wanted
	tries   int   // cuts in a row without progress
	cutPos  int64 // pos at the last cut
}

func (r *resumingReader) Read(p []byte) (int, error) {
	for {
		n, err := r.body.Read(p)
		r.pos += int64(n)
		if err == io.EOF && r.pos <= r.end {
			err = io.ErrUnexpectedEOF
		}
		if err == nil || err == io.EOF || n > 0 {
			// Report the bytes now; a cut shows up again on the next Read.
			if err != nil && err != io.EOF {
				err = nil
			}
			return n, err
		}
		if rerr := r.resume(err); rerr != nil {
			return 0, rerr
		}
	}
}

// resume replaces the body cut short by cause with one starting at pos.
func (r *resumingReader) resume(cause error) error {
	if r.ctx.Err() != nil {
		return cause
	}
	if r.pos > r.cutPos {
		r.tries = 0
	}
	r.cutPos = r.pos
	r.tries++
	if r.tries > fs.GetConfig(r.ctx).LowLevelRetries {
		return fmt.Errorf("terabox: download cut short at byte %d, giving up: %w", r.pos, cause)
	}
	fs.Debugf(r.o, "download cut short at byte %d (%v): resuming (%d/%d)", r.pos, cause, r.tries, fs.GetConfig(r.ctx).LowLevelRetries)
	_ = r.body.Close()
	options := append([]fs.OpenOption{&fs.RangeOption{Start: r.pos, End: r.end}}, r.options...)
	body, err := r.o.open(r.ctx, options, r.pos, r.end-r.pos+1)
	if err != nil {
		r.body = io.NopCloser(eofReader{})
		return err
	}
	r.body = body
	return nil
}

// Close closes the current body.
func (r *resumingReader) Close() error { return r.body.Close() }

// eofReader is an empty body left after a failed resume.
type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// fetch GETs a download link through the pacer.
func (f *Fs) fetch(ctx context.Context, link string, options []fs.OpenOption) (*http.Response, error) {
	var resp *http.Response
	err := f.pacer.Call(func() (bool, error) {
		base := f.currentBaseURL()
		opts := rest.Opts{
			Method:       http.MethodGet,
			RootURL:      link,
			Options:      options,
			ExtraHeaders: f.headers(base, f.currentCookie(), nil),
		}
		var err error
		resp, err = f.srv.Call(ctx, &opts)
		return shouldRetry(ctx, resp, err)
	})
	return resp, err
}

// Update replaces the object's content in place (rtype 3, D6).
func (o *Object) Update(ctx context.Context, in io.Reader, src fs.ObjectInfo, options ...fs.OpenOption) error {
	return o.upload(ctx, in, src, 3)
}

// upload uploads src's content to o with rtype and updates o from it.
func (o *Object) upload(ctx context.Context, in io.Reader, src fs.ObjectInfo, rtype int) error {
	it, err := o.fs.upload(ctx, o.remote, in, src.Size(), src.ModTime(ctx), rtype)
	if err != nil {
		return err
	}
	o.mu.Lock()
	o.id, o.size, o.modTime, o.md5, o.dlink = it.ID, it.Size, itemModTime(it), it.MD5, ""
	o.mu.Unlock()
	return nil
}

// Check the interfaces are satisfied
var (
	_ fs.Object = (*Object)(nil)
	_ fs.IDer   = (*Object)(nil)
)
