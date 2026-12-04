package terabox

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/stretchr/testify/require"
)

// fakeHost is the host name tests use for the fake Terabox: every host
// is dialled to the fake's listener, so subdomains (dm.terabox.test)
// reach it too.
const fakeHost = "www.terabox.test"

// fixtureBody returns the "body" of testdata/<name>.json.
func fixtureBody(t testing.TB, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	require.NoError(t, err)
	var w struct {
		Body map[string]any `json:"body"`
	}
	require.NoError(t, json.Unmarshal(b, &w))
	return w.Body
}

type fakeItem struct {
	id    uint64
	isDir bool
	data  []byte
	mtime int64
}

// fakeTerabox is an in-memory Terabox web API.
type fakeTerabox struct {
	t   testing.TB
	srv *httptest.Server

	mu     sync.Mutex
	hits   map[string]int        // endpoint path -> requests
	hosts  []string              // Host of every request, in order
	forms  map[string]url.Values // last PostForm per endpoint
	nextID uint64
	tree   map[string]*fakeItem // path -> item ("/" always a dir)

	// cookie is the ndus value that is accepted.
	cookie string
	// badCookieAfter rejects the cookie after that many API calls have
	// been answered (0 = never).
	badCookieAfter int
	apiCalls       int

	jsToken          string // the token the home page serves
	tokenAlwaysStale bool   // reject every token

	// failNext queues errnos per endpoint, answered before anything else.
	failNext map[string][]int
	// failHTTP queues HTTP statuses per endpoint.
	failHTTP map[string][]int
	// alwaysErrno answers every request to the endpoint with that errno.
	alwaysErrno map[string]int
	// domainPrefix answers the first API call with -6 and this
	// Url-Domain-Prefix header.
	domainPrefix string
	prefixSent   bool
	// setCookie is sent as Set-Cookie on every API answer.
	setCookie string

	// download state: dlinkHits counts GETs on the download host,
	// lastRange is the Range header of the last one, dlinkFail answers
	// that many of them with 403, ignoreRange serves whole files, and
	// metasNoDlink leaves the dlink out of filemetas.
	dlinkHits    int
	lastRange    string
	dlinkFail    int
	ignoreRange  bool
	metasNoDlink bool
	queries      map[string]url.Values // last query per endpoint

	// quota, if set, is the /api/quota answer instead of the fixture.
	quota map[string]any

	// passport (login) state
	loginCalls    int
	captchaNext   bool // answer the next login with a verification request
	wrongPassword bool // answer every login as a failed one
}

func newFake(t testing.TB) *fakeTerabox {
	ft := &fakeTerabox{
		t:           t,
		hits:        map[string]int{},
		forms:       map[string]url.Values{},
		nextID:      1000,
		tree:        map[string]*fakeItem{"/": {id: 1, isDir: true}},
		cookie:      "good",
		jsToken:     "goodtoken",
		failNext:    map[string][]int{},
		failHTTP:    map[string][]int{},
		alwaysErrno: map[string]int{},
		queries:     map[string]url.Values{},
	}
	ft.srv = httptest.NewServer(http.HandlerFunc(ft.serve))
	t.Cleanup(ft.srv.Close)
	return ft
}

// baseURL is the fake's API base URL under fakeHost.
func (ft *fakeTerabox) baseURL() string {
	_, port, _ := net.SplitHostPort(ft.srv.Listener.Addr().String())
	return "http://" + fakeHost + ":" + port
}

// client returns an HTTP client that dials every host to the fake.
func (ft *fakeTerabox) client() *http.Client {
	addr := ft.srv.Listener.Addr().String()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	return &http.Client{Transport: tr}
}

func (ft *fakeTerabox) hit(p string) int {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return ft.hits[p]
}

func (ft *fakeTerabox) addFile(p string, data []byte) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	ft.mkdirAllLocked(path.Dir(p))
	ft.nextID++
	ft.tree[p] = &fakeItem{id: ft.nextID, data: data, mtime: 1600000000}
}

func (ft *fakeTerabox) mkdirAllLocked(p string) {
	for d := p; d != "/" && d != "."; d = path.Dir(d) {
		if _, ok := ft.tree[d]; !ok {
			ft.nextID++
			ft.tree[d] = &fakeItem{id: ft.nextID, isDir: true}
		}
	}
}

func (ft *fakeTerabox) reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if ft.setCookie != "" {
		w.Header().Add("Set-Cookie", ft.setCookie)
	}
	_ = json.NewEncoder(w).Encode(v)
}

func errnoBody(code int) map[string]any {
	return map[string]any{"errno": code, "request_id": 1}
}

// tokenEndpoints need a valid jsToken (D2).
var tokenEndpoints = map[string]int{"/api/filemanager": 450016, "/api/precreate": 4000023}

func (ft *fakeTerabox) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p := r.URL.Path
	ft.mu.Lock()
	ft.hits[p]++
	ft.hosts = append(ft.hosts, r.Host)
	ft.forms[p] = r.PostForm
	ft.queries[p] = r.URL.Query()
	if strings.HasPrefix(p, "/file/") {
		ft.mu.Unlock()
		ft.serveDlink(w, r)
		return
	}
	if strings.HasPrefix(p, "/passport/") || strings.HasPrefix(p, "/wap/") {
		ft.mu.Unlock()
		if !ft.servePassport(w, r) {
			http.NotFound(w, r)
		}
		return
	}
	if p == "/" || p == "/main" {
		token := ft.jsToken
		ft.mu.Unlock()
		_, _ = fmt.Fprintf(w, `<html><script>decodeURIComponent("function%%20fn%%28a%%29%%7Bwindow.jsToken%%20%%3D%%20a%%7D%%3Bfn%%28%%22%s%%22%%29")</script></html>`, token)
		return
	}
	if q := ft.failHTTP[p]; len(q) > 0 {
		ft.failHTTP[p] = q[1:]
		ft.mu.Unlock()
		http.Error(w, "fake failure", q[0])
		return
	}
	if ft.domainPrefix != "" && !ft.prefixSent {
		ft.prefixSent = true
		ft.mu.Unlock()
		w.Header().Set("Url-Domain-Prefix", ft.domainPrefix)
		ft.reply(w, errnoBody(-6))
		return
	}
	cookieOK := false
	if c, err := r.Cookie("ndus"); err == nil && c.Value == ft.cookie {
		cookieOK = ft.badCookieAfter == 0 || ft.apiCalls < ft.badCookieAfter
	}
	if !cookieOK {
		ft.mu.Unlock()
		ft.reply(w, errnoBody(-6))
		return
	}
	ft.apiCalls++
	if code, ok := tokenEndpoints[p]; ok && (ft.tokenAlwaysStale || r.Form.Get("jsToken") != ft.jsToken) {
		ft.mu.Unlock()
		ft.reply(w, errnoBody(code))
		return
	}
	if q := ft.failNext[p]; len(q) > 0 {
		ft.failNext[p] = q[1:]
		ft.mu.Unlock()
		ft.reply(w, errnoBody(q[0]))
		return
	}
	if code, ok := ft.alwaysErrno[p]; ok {
		ft.mu.Unlock()
		ft.reply(w, errnoBody(code))
		return
	}
	ft.mu.Unlock()
	switch p {
	case "/api/check/login":
		ft.reply(w, fixtureBody(ft.t, "checklogin"))
	case "/api/list":
		ft.serveList(w, r)
	case "/api/quota":
		if ft.quota != nil {
			ft.reply(w, ft.quota)
		} else {
			ft.reply(w, fixtureBody(ft.t, "quota"))
		}
	case "/api/filemetas":
		ft.serveFilemetas(w, r)
	case "/api/download":
		ft.serveDownload(w, r)
	case "/api/home/info":
		ft.reply(w, fixtureBody(ft.t, "homeinfo"))
	case "/rest/2.0/membership/proxy/user":
		ft.reply(w, fixtureBody(ft.t, "membership"))
	case "/rest/2.0/pcs/file":
		ft.reply(w, fixtureBody(ft.t, "locateupload"))
	case "/api/filemanager", "/api/precreate":
		ft.reply(w, errnoBody(0))
	default:
		http.NotFound(w, r)
	}
}

func (ft *fakeTerabox) item(p string, it *fakeItem) map[string]any {
	isdir := 0
	if it.isDir {
		isdir = 1
	}
	return map[string]any{
		"fs_id": it.id, "path": p, "server_filename": path.Base(p), "isdir": isdir,
		"size": len(it.data), "local_mtime": it.mtime, "server_mtime": it.mtime,
		"md5": teraboxMD5(it.data),
	}
}

// md5Of is the md5 the fake reports for the file at p.
func (ft *fakeTerabox) md5Of(p string) string {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	return teraboxMD5(ft.tree[p].data)
}

// teraboxMD5 is the md5 Terabox reports (D3): the content MD5 up to
// 4 MiB, above that the MD5 of the JSON list of 4 MiB block MD5s.
func teraboxMD5(b []byte) string {
	const block = 4 << 20
	if len(b) <= block {
		return md5hex(b)
	}
	var blocks []string
	for len(b) > 0 {
		n := min(len(b), block)
		blocks = append(blocks, md5hex(b[:n]))
		b = b[n:]
	}
	j, _ := json.Marshal(blocks)
	return md5hex(j)
}

// serveFilemetas answers /api/filemetas: errno 12 with info[].errno -9
// for a missing path, as observed.
func (ft *fakeTerabox) serveFilemetas(w http.ResponseWriter, r *http.Request) {
	var targets []string
	if err := json.Unmarshal([]byte(r.Form.Get("target")), &targets); err != nil {
		ft.reply(w, errnoBody(2))
		return
	}
	ft.mu.Lock()
	errno := 0
	info := []map[string]any{}
	for _, p := range targets {
		it, ok := ft.tree[p]
		if !ok {
			errno = 12
			info = append(info, map[string]any{"errno": -9})
			continue
		}
		m := ft.item(p, it)
		m["errno"] = 0
		if r.Form.Get("dlink") == "1" && !ft.metasNoDlink {
			m["dlink"] = ft.dlinkURL(it.id)
		}
		info = append(info, m)
	}
	ft.mu.Unlock()
	ft.reply(w, map[string]any{"errno": errno, "info": info})
}

func (ft *fakeTerabox) serveList(w http.ResponseWriter, r *http.Request) {
	dir := r.Form.Get("dir")
	ft.mu.Lock()
	d, ok := ft.tree[dir]
	if !ok || !d.isDir {
		ft.mu.Unlock()
		ft.reply(w, errnoBody(-9))
		return
	}
	var names []string
	for p := range ft.tree {
		if p != "/" && path.Dir(p) == dir {
			names = append(names, p)
		}
	}
	sort.Strings(names)
	page, _ := strconv.Atoi(r.Form.Get("page"))
	num, _ := strconv.Atoi(r.Form.Get("num"))
	if page < 1 {
		page = 1
	}
	if num < 1 || num > 1000 {
		num = 1000
	}
	start := min((page-1)*num, len(names))
	names = names[start:min(start+num, len(names))]
	list := []map[string]any{}
	for _, p := range names {
		list = append(list, ft.item(p, ft.tree[p]))
	}
	ft.mu.Unlock()
	ft.reply(w, map[string]any{"errno": 0, "list": list})
}

// newTestFs makes an Fs wired to the fake, with the given extra options.
func newTestFs(t testing.TB, ctx context.Context, ft *fakeTerabox, m configmap.Simple) *Fs {
	t.Helper()
	if m == nil {
		m = configmap.Simple{}
	}
	if _, ok := m["cookie"]; !ok {
		m["cookie"] = "ndus=" + ft.cookie + "; lang=en"
	}
	opt := &Options{
		Cookie:            m["cookie"],
		Domain:            ft.baseURL(),
		BaseURL:           m["base_url"],
		Email:             m["email"],
		Password:          m["password"],
		UserAgent:         defaultUserAgent,
		UploadConcurrency: 4,
	}
	f := newClientFs(ctx, "TestFake", opt, m)
	f.setHTTPClient(ft.client())
	return f
}

// md5hex is used by the fake to fill md5 fields.
func md5hex(b []byte) string {
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// dlinkURL is the download link of the item with id.
func (ft *fakeTerabox) dlinkURL(id uint64) string {
	_, port, _ := net.SplitHostPort(ft.srv.Listener.Addr().String())
	return fmt.Sprintf("http://d.terabox.test:%s/file/%d?sign=SIGN", port, id)
}

// serveDownload answers /api/download (fidlist=[id]).
func (ft *fakeTerabox) serveDownload(w http.ResponseWriter, r *http.Request) {
	var ids []uint64
	if err := json.Unmarshal([]byte(r.Form.Get("fidlist")), &ids); err != nil || len(ids) != 1 {
		ft.reply(w, errnoBody(2))
		return
	}
	ft.reply(w, map[string]any{"errno": 0, "dlink": []map[string]any{
		{"fs_id": strconv.FormatUint(ids[0], 10), "dlink": ft.dlinkURL(ids[0])},
	}})
}

// serveDlink serves file content from the download host: it needs the
// cookie (D7) and honours Range unless ignoreRange.
func (ft *fakeTerabox) serveDlink(w http.ResponseWriter, r *http.Request) {
	ft.mu.Lock()
	ft.dlinkHits++
	ft.lastRange = r.Header.Get("Range")
	if ft.dlinkFail > 0 {
		ft.dlinkFail--
		ft.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error_code":31045,"error_msg":"expired"}`))
		return
	}
	if c, err := r.Cookie("ndus"); err != nil || c.Value != ft.cookie {
		ft.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error_code":31045,"error_msg":"user not exists"}`))
		return
	}
	id, _ := strconv.ParseUint(path.Base(r.URL.Path), 10, 64)
	var data []byte
	for _, it := range ft.tree {
		if it.id == id {
			data = it.data
		}
	}
	ignore := ft.ignoreRange
	ft.mu.Unlock()
	if data == nil {
		http.NotFound(w, r)
		return
	}
	if ignore {
		r.Header.Del("Range")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}
