package terabox

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/rest"
	"golang.org/x/sync/errgroup"
)

const (
	// chunkSize is the upload chunk size for every account (D12). It
	// equals the block size of TeraboxHash.
	chunkSize = blockSize
	// emptyMD5 is the MD5 of no bytes: the only block of an empty file
	// (D5).
	emptyMD5 = "d41d8cd98f00b204e9800998ecf8427e"
	// freeSizeLimit and premiumSizeLimit are the largest files an
	// account can upload. Above them precreate answers errnoTooBig (D12).
	freeSizeLimit    = 4 * fs.Gibi
	premiumSizeLimit = 128 * fs.Gibi
	errnoTooBig      = 58
)

// placeholderBlocks is the block list sent to precreate (D10): one fake
// MD5 for a single-chunk file, two for more. The real list goes to
// create, so the content can be streamed.
var placeholderBlocks = []string{"5910a591dd8fc18c32a8f3df4fdc1761", "a5fc157d78e6ad1c7e114b056c92821e"}

// errUnknownSize is returned for uploads of unknown size.
var errUnknownSize = errors.New("terabox: can't upload files of unknown size")

// isPremium reports whether the account is premium, asking once.
func (f *Fs) isPremium(ctx context.Context) (bool, error) {
	f.uploadMu.Lock()
	defer f.uploadMu.Unlock()
	if f.premium != nil {
		return *f.premium, nil
	}
	opts := rest.Opts{
		Method:     http.MethodGet,
		Path:       "/rest/2.0/membership/proxy/user",
		Parameters: url.Values{"method": {"query"}},
	}
	var r api.ResponseUser
	if _, err := f.call(ctx, &opts, false, &r); err != nil {
		return false, err
	}
	vip := r.Data.MemberInfo.IsVIP != 0
	f.premium = &vip
	return vip, nil
}

// checkSize fails with errno 58, as precreate would, if the account
// can't store a file of size bytes.
func (f *Fs) checkSize(ctx context.Context, size int64) error {
	limit := int64(freeSizeLimit)
	if size <= limit {
		return nil
	}
	premium, err := f.isPremium(ctx)
	if err != nil {
		return err
	}
	if premium {
		limit = int64(premiumSizeLimit)
	}
	if size > limit {
		return &api.Error{Errno: errnoTooBig, Message: fmt.Sprintf("file of %d bytes is over the account's upload limit of %d bytes", size, limit)}
	}
	return nil
}

// uploadURL returns the root URL of the upload host, asking once.
func (f *Fs) uploadURL(ctx context.Context) (string, error) {
	f.uploadMu.Lock()
	defer f.uploadMu.Unlock()
	if f.uploadRoot != "" {
		return f.uploadRoot, nil
	}
	opts := rest.Opts{
		Method:     http.MethodGet,
		Path:       "/rest/2.0/pcs/file",
		Parameters: url.Values{"method": {"locateupload"}},
	}
	var r api.ResponseFileLocateUpload
	if _, err := f.call(ctx, &opts, false, &r); err != nil {
		return "", err
	}
	if r.Host == "" {
		return "", errors.New("terabox: locateupload gave no upload host")
	}
	scheme := "https"
	if u, err := url.Parse(f.currentBaseURL()); err == nil && u.Scheme != "" {
		scheme = u.Scheme
	}
	f.uploadRoot = scheme + "://" + r.Host
	return f.uploadRoot, nil
}

// blockListMD5 is TeraboxHash given the block MD5s.
func blockListMD5(blocks []string) string {
	if len(blocks) == 1 {
		return blocks[0]
	}
	j, _ := json.Marshal(blocks)
	sum := md5.Sum(j)
	return hex.EncodeToString(sum[:])
}

// upload stores size bytes from in at remote and returns the new item.
// rtype 0 fails if remote exists, 3 replaces it (D6).
//
// It streams (D10): precreate gets a placeholder block list, the chunks
// are read one at a time and uploaded with up to upload_concurrency in
// flight, and create gets the real list. On any failure create is not
// called, so no partial file is left.
func (f *Fs) upload(ctx context.Context, remote string, in io.Reader, size int64, modTime time.Time, rtype int) (*api.Item, error) {
	if size < 0 {
		return nil, errUnknownSize
	}
	if err := f.checkSize(ctx, size); err != nil {
		return nil, err
	}
	p := f.absPath(remote)
	target := strings.TrimSuffix(path.Dir(p), "/") + "/"
	mtime := strconv.FormatInt(modTime.Unix(), 10)
	sizeStr := strconv.FormatInt(size, 10)

	pre := placeholderBlocks[:1]
	switch {
	case size == 0:
		pre = []string{emptyMD5}
	case size > chunkSize:
		pre = placeholderBlocks
	}
	preJSON, _ := json.Marshal(pre)
	var pr api.ResponsePrecreate
	if err := f.callMultipart(ctx, "", "/api/precreate", nil, [][2]string{
		{"path", p}, {"autoinit", "1"}, {"local_mtime", mtime}, {"file_limit_switch_v34", "true"},
		{"size", sizeStr}, {"target_path", target}, {"block_list", string(preJSON)},
	}, &pr); err != nil {
		return nil, err
	}

	blocks := []string{emptyMD5}
	if size > 0 {
		var err error
		blocks, err = f.uploadChunks(ctx, p, pr.UploadID, in, size)
		if err != nil {
			return nil, err
		}
	}

	want := blockListMD5(blocks)
	blJSON, _ := json.Marshal(blocks)
	var cr api.ResponseCreate
	if err := f.callMultipart(ctx, "", "/api/create", url.Values{"isdir": {"0"}, "rtype": {strconv.Itoa(rtype)}}, [][2]string{
		{"path", p}, {"local_mtime", mtime}, {"uploadid", pr.UploadID}, {"size", sizeStr},
		{"target_path", target}, {"block_list", string(blJSON)},
	}, &cr); err != nil {
		return nil, err
	}
	if got := plainMD5(cr.MD5); got != want {
		return nil, fmt.Errorf("terabox: uploaded %q but the server reports md5 %q, want %q", remote, got, want)
	}
	if cr.Path == "" {
		cr.Path = p
	}
	return &api.Item{ID: cr.ID, Path: cr.Path, Name: path.Base(cr.Path), MD5: want, Size: size, LocalMtime: modTime.Unix()}, nil
}

// uploadChunks reads size bytes from in in chunkSize pieces and uploads
// them, returning their MD5s in order.
func (f *Fs) uploadChunks(ctx context.Context, p, uploadID string, in io.Reader, size int64) ([]string, error) {
	root, err := f.uploadURL(ctx)
	if err != nil {
		return nil, err
	}
	n := int((size + chunkSize - 1) / chunkSize)
	blocks := make([]string, n)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(f.opt.UploadConcurrency, 1))
	var readErr error
	for i := range n {
		if gctx.Err() != nil {
			break
		}
		buf := make([]byte, min(int64(chunkSize), size-int64(i)*chunkSize))
		if _, err := io.ReadFull(in, buf); err != nil {
			readErr = fmt.Errorf("terabox: reading chunk %d of %q: %w", i, p, err)
			cancel()
			break
		}
		sum := md5.Sum(buf)
		blocks[i] = hex.EncodeToString(sum[:])
		g.Go(func() error {
			return f.uploadChunk(gctx, root, p, uploadID, i, buf, blocks[i])
		})
	}
	err = g.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return blocks, nil
}

// uploadChunk uploads chunk i. An answer with another MD5 is retried.
func (f *Fs) uploadChunk(ctx context.Context, root, p, uploadID string, i int, chunk []byte, sum string) error {
	q := url.Values{
		"method":     {"upload"},
		"path":       {p},
		"uploadid":   {uploadID},
		"partseq":    {strconv.Itoa(i)},
		"uploadsign": {"0"},
	}
	var r api.ResponseUploadedChunk
	body, ctype, length := multipartBody(nil, chunk)
	opts := rest.Opts{
		Method:        http.MethodPost,
		RootURL:       root,
		Path:          "/rest/2.0/pcs/superfile2",
		Parameters:    q,
		Body:          body,
		ContentType:   ctype,
		ContentLength: &length,
	}
	_, err := f.callCheck(ctx, &opts, false, &r, func() error {
		if r.MD5 != sum {
			return fmt.Errorf("terabox: chunk %d of %q: server md5 %q, want %q", i, p, r.MD5, sum)
		}
		return nil
	})
	return err
}

// callMultipart POSTs fields as multipart/form-data to pth.
func (f *Fs) callMultipart(ctx context.Context, root, pth string, q url.Values, fields [][2]string, out any) error {
	body, ctype, length := multipartBody(fields, nil)
	opts := rest.Opts{
		Method:        http.MethodPost,
		RootURL:       root,
		Path:          pth,
		Parameters:    q,
		Body:          body,
		ContentType:   ctype,
		ContentLength: &length,
	}
	_, err := f.call(ctx, &opts, true, out)
	return err
}

// multipartBody builds a multipart/form-data body of fields and, if
// file is not nil, a "file" part, without copying file.
func multipartBody(fields [][2]string, file []byte) (io.ReadSeeker, string, int64) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, kv := range fields {
		_ = w.WriteField(kv[0], kv[1])
	}
	parts := [][]byte{}
	if file != nil {
		_, _ = w.CreateFormFile("file", "blob")
		parts = append(parts, bytes.Clone(buf.Bytes()), file)
		buf.Reset()
	}
	_ = w.Close()
	parts = append(parts, buf.Bytes())
	r := concatReaderAt(parts)
	return io.NewSectionReader(r, 0, r.size()), w.FormDataContentType(), r.size()
}

// concatReaderAt reads the concatenation of its slices.
type concatReaderAt [][]byte

func (c concatReaderAt) size() (n int64) {
	for _, p := range c {
		n += int64(len(p))
	}
	return n
}

// ReadAt implements io.ReaderAt.
func (c concatReaderAt) ReadAt(b []byte, off int64) (int, error) {
	n := 0
	for _, p := range c {
		if off >= int64(len(p)) {
			off -= int64(len(p))
			continue
		}
		k := copy(b[n:], p[off:])
		n += k
		off = 0
		if n == len(b) {
			return n, nil
		}
	}
	return n, io.EOF
}
