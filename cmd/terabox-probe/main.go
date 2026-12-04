// Command terabox-probe is a one-off tool that exercises the Terabox web
// API against a real (throwaway!) account and records every raw answer
// in testdata-raw/ so the backend can be written from real behaviour.
//
// Usage:
//
//	go run ./cmd/terabox-probe -remote TestTerabox [-webfile /path] [-slow] [-q 1,3,15]
//
// It reads cookie, email and password of the remote from rclone.conf and
// never writes the config. It never prints or saves the password or the
// cookie values (Set-Cookie values are redacted in the records).
//
// Everything happens inside a fresh /rclone-probe-<unix> folder, which is
// deleted (to the trash) at the end, also when a step fails. The raw
// records contain download links, account ids and the jsToken: sanitise
// before copying anything into backend/terabox/testdata/.
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox"
	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/obscure"
	"golang.org/x/sync/errgroup"
)

const (
	outRoot          = "testdata-raw"
	defaultDomain    = "https://www.terabox.com"
	defaultUserAgent = "terabox;1.42.2.150;PC;PC-Windows;10.0.22631;WindowsTeraBox"
	chunkSize        = 4 * 1024 * 1024
	probeMtime       = 1600000000
	maxLogins        = 3
	// placeholder block list the reference sends at precreate
	placeholderMD5 = "5910a591dd8fc18c32a8f3df4fdc1761"
	placeholder2   = "a5fc157d78e6ad1c7e114b056c92821e"
	emptyMD5       = "d41d8cd98f00b204e9800998ecf8427e"
)

var rightOnly bool

type cookieSeen struct {
	Step    string `json:"step"`
	Name    string `json:"name"`
	Expires string `json:"expires,omitempty"`
	MaxAge  int    `json:"maxAge,omitempty"`
	Domain  string `json:"domain,omitempty"`
}

type probe struct {
	ctx        context.Context
	c          *terabox.ProbeClient
	ua         string
	out        string
	dir        string // remote probe folder
	goodCookie string
	email      string
	pass       string
	only       map[int]bool
	webFile    string
	slow       bool

	mu       sync.Mutex
	n        int
	summary  []string
	cookies  []cookieSeen
	fresh    map[string]string // newest Set-Cookie values from API (non-login) answers, memory only
	logins   int
	noSwitch bool // don't follow -6 + Url-Domain-Prefix (Q1)

	uploadHost string
	uploaded   map[string]uploadResult // name -> result
}

type uploadResult struct {
	Name      string
	Path      string
	Data      []byte
	Blocks    []string
	FsID      uint64
	CreateMD5 string
	Errno     int
}

type record struct {
	Step    string            `json:"step"`
	Request any               `json:"request,omitempty"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Cookies []cookieSeen      `json:"setCookies,omitempty"`
	Body    json.RawMessage   `json:"body,omitempty"`
	BodyRaw string            `json:"bodyText,omitempty"`
	Extra   string            `json:"extra,omitempty"`
}

func main() {
	remote := flag.String("remote", "TestTerabox", "rclone remote name (throwaway account!)")
	webFile := flag.String("webfile", "", "path of a file uploaded through the web UI/app to compare hashes with (optional)")
	slow := flag.Bool("slow", false, "re-download a dlink after 20 minutes (Q7)")
	only := flag.String("q", "", "comma separated question numbers to run (default all)")
	flag.BoolVar(&rightOnly, "right-only", false, "Q15: skip the wrong-password login")
	flag.Parse()
	if err := realMain(*remote, *webFile, *slow, *only); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func realMain(remote, webFile string, slow bool, only string) error {
	configfile.Install()
	get := func(k string) string { v, _ := config.FileGetValue(remote, k); return v }
	if get("type") != "terabox" {
		return fmt.Errorf("remote %q is not a terabox remote in the rclone config", remote)
	}
	pass := get("password")
	if pass != "" {
		var err error
		if pass, err = obscure.Reveal(pass); err != nil {
			return fmt.Errorf("couldn't reveal password: %w", err)
		}
	}
	base := get("base_url")
	if base == "" {
		base = get("domain")
	}
	if base == "" {
		base = defaultDomain
	}
	ua := get("user_agent")
	if ua == "" {
		ua = defaultUserAgent
	}
	now := time.Now().Unix()
	out := filepath.Join(outRoot, fmt.Sprintf("run-%d", now))
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	ctx := context.Background()
	p := &probe{
		ctx:        ctx,
		ua:         ua,
		out:        out,
		dir:        fmt.Sprintf("/rclone-probe-%d", now),
		goodCookie: api.ParseCookie(get("cookie")),
		email:      get("email"),
		pass:       pass,
		webFile:    webFile,
		slow:       slow,
		fresh:      map[string]string{},
		uploaded:   map[string]uploadResult{},
	}
	p.c = terabox.NewProbeClient(ctx, p.goodCookie, base, ua)
	if only != "" {
		p.only = map[int]bool{}
		for _, s := range strings.Split(only, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				return fmt.Errorf("bad -q: %w", err)
			}
			p.only[n] = true
		}
	}
	err := p.run()
	p.writeCookies()
	fmt.Println("\n=== Summary (raw records in " + out + "/) ===")
	for _, s := range p.summary {
		fmt.Println("-", s)
	}
	return err
}

func (p *probe) want(q int) bool { return p.only == nil || p.only[q] }

func (p *probe) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	fmt.Println("  *", s)
	p.mu.Lock()
	p.summary = append(p.summary, s)
	p.mu.Unlock()
}

func (p *probe) run() (err error) {
	if p.goodCookie == "" {
		p.note("setup: no cookie in the config")
	}
	if err := p.c.FetchJsToken(p.ctx); err != nil {
		p.note("setup: jsToken: %v", err)
	} else {
		p.note("setup: jsToken found (%d chars)", len(p.c.JsToken()))
	}
	code, _, err := p.call("setup-checklogin", http.MethodGet, "/api/check/login", url.Values{}, nil)
	if err != nil {
		return err
	}
	p.note("setup: check/login errno %d, base %s", code, p.c.BaseURL())
	if code, err = p.mkdir("setup-mkdir", p.dir); err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("couldn't create the probe folder: errno %d", code)
	}
	defer func() {
		if cerr := p.cleanup(); cerr != nil {
			fmt.Fprintln(os.Stderr, "WARNING: cleanup failed, delete", p.dir, "by hand:", cerr)
			if err == nil {
				err = cerr
			}
		}
	}()

	steps := []struct {
		q  int
		fn func() error
	}{
		{1, p.q1}, {2, p.q2}, {3, p.q3}, {5, p.q5}, {6, p.q6}, {7, p.q7}, {8, p.q8},
		{9, p.q9}, {10, p.q10}, {11, p.q11}, {12, p.q12}, {13, p.q13}, {14, p.q14}, {15, p.q15}, {16, p.q16},
	}
	for _, s := range steps {
		if !p.want(s.q) && !(s.q == 3 && (p.want(4) || p.want(7))) {
			continue
		}
		fmt.Printf("\n=== Q%d ===\n", s.q)
		if err := s.fn(); err != nil {
			p.note("Q%d: aborted: %v", s.q, err)
		}
	}
	return nil
}

// --- recording ---------------------------------------------------------

var redactFormKeys = []string{"pwd", "prand", "email"}

func (p *probe) save(step string, req any, status int, h http.Header, body []byte, extra string) {
	p.mu.Lock()
	p.n++
	n := p.n
	p.mu.Unlock()
	r := record{Step: step, Request: req, Status: status, Extra: extra, Headers: map[string]string{}}
	for _, k := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Retry-After", "Location", "Url-Domain-Prefix", "Logid", "Yld"} {
		if v := h.Get(k); v != "" {
			r.Headers[k] = v
		}
	}
	r.Cookies = p.seeCookies(step, h)
	switch {
	case json.Valid(body):
		r.Body = body
	case len(body) <= 4096:
		r.BodyRaw = string(body)
	default:
		sum := md5.Sum(body)
		r.BodyRaw = fmt.Sprintf("<%d bytes, md5 %x>", len(body), sum)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err == nil {
		err = os.WriteFile(filepath.Join(p.out, fmt.Sprintf("%03d-%s.json", n, step)), b, 0o600)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "couldn't save record:", err)
	}
	fmt.Printf("%03d %-34s HTTP %d (%d bytes)\n", n, step, status, len(body))
}

// seeCookies logs Set-Cookie names/expiry (never values) and remembers
// the newest values in memory.
func (p *probe) seeCookies(step string, h http.Header) []cookieSeen {
	var seen []cookieSeen
	for _, c := range (&http.Response{Header: h}).Cookies() {
		cs := cookieSeen{Step: step, Name: c.Name, MaxAge: c.MaxAge, Domain: c.Domain}
		if !c.Expires.IsZero() {
			cs.Expires = c.Expires.UTC().Format(time.RFC3339)
		}
		seen = append(seen, cs)
		if !strings.HasPrefix(step, "q15") {
			p.mu.Lock()
			p.fresh[c.Name] = c.Value
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.cookies = append(p.cookies, seen...)
	p.mu.Unlock()
	return seen
}

func (p *probe) writeCookies() {
	b, _ := json.MarshalIndent(p.cookies, "", "  ")
	_ = os.WriteFile(filepath.Join(p.out, "set-cookies.json"), b, 0o600)
}

func redactQuery(q url.Values) url.Values {
	if q == nil {
		return nil
	}
	r := url.Values{}
	for k, v := range q {
		r[k] = v
	}
	return r
}

func redactForm(f url.Values) url.Values {
	r := url.Values{}
	for k, v := range f {
		if slices.Contains(redactFormKeys, k) {
			r.Set(k, "<redacted>")
		} else {
			r[k] = v
		}
	}
	return r
}

func envelopeCode(body []byte) int {
	var e api.Envelope
	if json.Unmarshal(body, &e) != nil {
		return 0
	}
	return e.Code()
}

// exchange makes one request and records it. It follows a -6 +
// Url-Domain-Prefix answer once (unless noSwitch).
func (p *probe) exchange(step, method, pth string, query url.Values, headers map[string]string, body []byte, ctype string, reqDesc map[string]any) (int, http.Header, []byte, error) {
	for attempt := 0; ; attempt++ {
		var rd *bytes.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		var status int
		var h http.Header
		var b []byte
		var err error
		if rd != nil {
			status, h, b, err = p.c.DoHeaders(p.ctx, method, pth, query, headers, rd, ctype)
		} else {
			status, h, b, err = p.c.DoHeaders(p.ctx, method, pth, query, headers, nil, ctype)
		}
		if err != nil {
			return 0, nil, nil, fmt.Errorf("%s: %w", step, err)
		}
		if reqDesc == nil {
			reqDesc = map[string]any{}
		}
		reqDesc["method"], reqDesc["path"], reqDesc["query"], reqDesc["base"] = method, pth, redactQuery(query), p.c.BaseURL()
		if strings.HasPrefix(pth, "http") {
			reqDesc["path"] = "<absolute url>"
		}
		p.save(step, reqDesc, status, h, b, "")
		prefix := h.Get("Url-Domain-Prefix")
		if attempt == 0 && !p.noSwitch && prefix != "" && envelopeCode(b) == -6 {
			u, perr := url.Parse(p.c.BaseURL())
			if perr == nil {
				labels := strings.Split(u.Host, ".")
				if len(labels) >= 2 {
					nb := "https://" + prefix + "." + strings.Join(labels[len(labels)-2:], ".")
					p.note("%s: errno -6 with Url-Domain-Prefix %q: switching base %s -> %s", step, prefix, p.c.BaseURL(), nb)
					p.c.SetBaseURL(nb)
					continue
				}
			}
		}
		return status, h, b, nil
	}
}

// call sends a GET with query, or a POST with an urlencoded form.
func (p *probe) call(step, method, pth string, query, form url.Values) (int, []byte, error) {
	_, _, b, err := p.callFull(step, method, pth, query, form)
	return envelopeCode(b), b, err
}

func (p *probe) callFull(step, method, pth string, query, form url.Values) (int, http.Header, []byte, error) {
	desc := map[string]any{}
	var body []byte
	ctype := ""
	if form != nil {
		body = []byte(form.Encode())
		ctype = "application/x-www-form-urlencoded"
		desc["form"] = redactForm(form)
	}
	return p.exchange(step, method, pth, query, nil, body, ctype, desc)
}

type field struct{ k, v string }

// multipartBody builds a multipart form; file (if non-nil) goes last
// as field "file", filename "blob".
func multipartBody(fields []field, file []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := w.WriteField(f.k, f.v); err != nil {
			return nil, "", err
		}
	}
	if file != nil {
		fw, err := w.CreateFormFile("file", "blob")
		if err != nil {
			return nil, "", err
		}
		if _, err := fw.Write(file); err != nil {
			return nil, "", err
		}
	}
	if err := w.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), w.FormDataContentType(), nil
}

func (p *probe) callMultipart(step, pth string, query url.Values, fields []field, file []byte) (int, []byte, error) {
	body, ctype, err := multipartBody(fields, file)
	if err != nil {
		return 0, nil, err
	}
	desc := map[string]any{"multipart": fields2map(fields)}
	if file != nil {
		desc["fileBytes"] = len(file)
	}
	_, _, b, err := p.exchange(step, http.MethodPost, pth, query, nil, body, ctype, desc)
	return envelopeCode(b), b, err
}

func fields2map(fields []field) map[string]string {
	m := map[string]string{}
	for _, f := range fields {
		m[f.k] = f.v
	}
	return m
}

// --- API helpers -----------------------------------------------------------

func (p *probe) mkdir(step, dir string) (int, error) {
	code, _, err := p.callMultipart(step, "/api/create", url.Values{}, []field{{"path", dir}, {"isdir", "1"}, {"rtype", "0"}}, nil)
	return code, err
}

func (p *probe) list(step, dir string) ([]*api.Item, int, error) {
	code, b, err := p.call(step, http.MethodGet, "/api/list", url.Values{"dir": {dir}, "page": {"1"}, "num": {"1000"}}, nil)
	if err != nil || code != 0 {
		return nil, code, err
	}
	var l api.ResponseList
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, code, fmt.Errorf("%s: decode: %w", step, err)
	}
	return l.List, 0, nil
}

func (p *probe) stat(step, pth string, dlink bool) (*api.Item, int, error) {
	d := "0"
	if dlink {
		d = "1"
	}
	target, _ := json.Marshal([]string{pth})
	code, b, err := p.call(step, http.MethodGet, "/api/filemetas", url.Values{"target": {string(target)}, "dlink": {d}}, nil)
	if err != nil {
		return nil, code, err
	}
	var r api.ResponseItemInfo
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, code, fmt.Errorf("%s: decode: %w", step, err)
	}
	if len(r.List) > 0 {
		if r.List[0].Errno != 0 {
			return nil, r.List[0].Errno, nil
		}
		return &r.List[0].Item, 0, nil
	}
	if code == 0 {
		code = -9
	}
	return nil, code, nil
}

func (p *probe) fileManager(step, opera string, filelist any) (int, error) {
	fl, err := json.Marshal(filelist)
	if err != nil {
		return 0, err
	}
	async := "1"
	if opera == "copy" {
		async = "2"
	}
	code, b, err := p.call(step, http.MethodPost, "/api/filemanager",
		url.Values{"opera": {opera}, "async": {async}, "onnest": {"fail"}},
		url.Values{"filelist": {string(fl)}})
	if err != nil || code != 0 {
		return code, err
	}
	var r api.ResponseOperational
	_ = json.Unmarshal(b, &r)
	for _, it := range r.Info {
		if it.Errno != 0 {
			return it.Errno, nil
		}
	}
	if r.TaskID == 0 {
		return 0, nil
	}
	for i := range 20 {
		time.Sleep(time.Duration(200*(i+1)) * time.Millisecond)
		code, b, err := p.call(fmt.Sprintf("%s-task%d", step, i), http.MethodGet, "/share/taskquery", url.Values{"taskid": {strconv.FormatInt(r.TaskID, 10)}}, nil)
		if err != nil || code != 0 {
			return code, err
		}
		var t api.ResponseTask
		_ = json.Unmarshal(b, &t)
		if t.Status == "running" || t.Status == "pending" {
			continue
		}
		for _, it := range t.List {
			if it.ErrorCode != 0 {
				return it.ErrorCode, nil
			}
		}
		if t.Status != "success" {
			p.note("%s: task status %q", step, t.Status)
		}
		return 0, nil
	}
	return 0, fmt.Errorf("%s: task %d still running", step, r.TaskID)
}

func (p *probe) locateUpload() error {
	if p.uploadHost != "" {
		return nil
	}
	code, b, err := p.call("locateupload", http.MethodGet, "/rest/2.0/pcs/file?method=locateupload", nil, nil)
	if err != nil {
		return err
	}
	var r api.ResponseFileLocateUpload
	if err := json.Unmarshal(b, &r); err != nil || r.Host == "" {
		return fmt.Errorf("locateupload: errno %d, no host", code)
	}
	p.uploadHost = r.Host
	return nil
}

func md5hex(b []byte) string {
	s := md5.Sum(b)
	return hex.EncodeToString(s[:])
}

func blockMD5s(data []byte) []string {
	var out []string
	for off := 0; off < len(data); off += chunkSize {
		out = append(out, md5hex(data[off:min(off+chunkSize, len(data))]))
	}
	return out
}

// blockListMD5 is md5(json(block md5s)) for >1 block, else the one block md5.
func blockListMD5(blocks []string) string {
	if len(blocks) == 1 {
		return blocks[0]
	}
	j, _ := json.Marshal(blocks)
	return md5hex(j)
}

// content returns size deterministic bytes (math/rand seeded with 1).
func content(size int) []byte {
	b := make([]byte, size)
	_, _ = rand.New(rand.NewSource(1)).Read(b)
	return b
}

type uploadOpts struct {
	rtype         int
	realList      bool     // send the real block list at precreate
	precreateList []string // override the precreate block list
	createList    []string // override the create block list
	noChunks      bool
	emptyChunk    bool // upload one empty chunk
}

// upload runs precreate, chunks, create; returns create errno.
func (p *probe) upload(step, name string, data []byte, o uploadOpts) (uploadResult, error) {
	res := uploadResult{Name: name, Path: p.dir + "/" + name, Data: data, Blocks: blockMD5s(data)}
	if err := p.locateUpload(); err != nil {
		return res, err
	}
	blocks := res.Blocks
	if blocks == nil {
		blocks = []string{}
	}
	pre := []string{placeholderMD5}
	if len(data) > chunkSize {
		pre = []string{placeholderMD5, placeholder2}
	}
	if o.realList {
		pre = blocks
	}
	if o.precreateList != nil {
		pre = o.precreateList
	}
	preJSON, _ := json.Marshal(pre)
	mtime := strconv.Itoa(probeMtime)
	size := strconv.Itoa(len(data))
	code, b, err := p.callMultipart(step+"-precreate", "/api/precreate", url.Values{}, []field{
		{"path", res.Path}, {"autoinit", "1"}, {"local_mtime", mtime}, {"file_limit_switch_v34", "true"},
		{"size", size}, {"target_path", p.dir + "/"}, {"block_list", string(preJSON)},
	}, nil)
	if err != nil {
		return res, err
	}
	if code != 0 {
		res.Errno = code
		return res, nil
	}
	var pr api.ResponsePrecreate
	_ = json.Unmarshal(b, &pr)
	if pr.Type == 2 {
		p.note("%s: precreate return_type 2 (rapid upload / exists)", step)
	}
	upChunk := func(i int, chunk []byte) error {
		q := url.Values{"method": {"upload"}, "path": {res.Path}, "uploadid": {pr.UploadID}, "partseq": {strconv.Itoa(i)}, "uploadsign": {"0"}}
		code, b, err := p.callMultipart(fmt.Sprintf("%s-chunk%d", step, i), "https://"+p.uploadHost+"/rest/2.0/pcs/superfile2", q, nil, chunk)
		if err != nil {
			return err
		}
		var ch api.ResponseUploadedChunk
		_ = json.Unmarshal(b, &ch)
		if code != 0 || ch.MD5 != md5hex(chunk) {
			p.note("%s: chunk %d errno %d md5 %q (want %s)", step, i, code, ch.MD5, md5hex(chunk))
		}
		return nil
	}
	switch {
	case o.emptyChunk:
		if err := upChunk(0, []byte{}); err != nil {
			return res, err
		}
	case !o.noChunks:
		for i := 0; i*chunkSize < len(data); i++ {
			if err := upChunk(i, data[i*chunkSize:min((i+1)*chunkSize, len(data))]); err != nil {
				return res, err
			}
		}
	}
	cl := blocks
	if o.createList != nil {
		cl = o.createList
	}
	clJSON, _ := json.Marshal(cl)
	code, b, err = p.callMultipart(step+"-create", "/api/create", url.Values{"isdir": {"0"}, "rtype": {strconv.Itoa(o.rtype)}}, []field{
		{"path", res.Path}, {"local_mtime", mtime}, {"uploadid", pr.UploadID}, {"size", size},
		{"target_path", p.dir + "/"}, {"block_list", string(clJSON)},
	}, nil)
	if err != nil {
		return res, err
	}
	res.Errno = code
	var cr api.ResponseCreate
	_ = json.Unmarshal(b, &cr)
	res.FsID, res.CreateMD5 = cr.ID, cr.MD5
	if cr.Path != "" {
		res.Path = cr.Path
	}
	p.mu.Lock()
	p.uploaded[name] = res
	p.mu.Unlock()
	return res, nil
}

// get downloads url (absolute) with optional Range via the given client.
func (p *probe) get(step string, c *terabox.ProbeClient, u string, rng string) (int, http.Header, []byte, error) {
	h := map[string]string{}
	if rng != "" {
		h["Range"] = rng
	}
	old := p.c
	p.c = c
	defer func() { p.c = old }()
	return p.exchange(step, http.MethodGet, u, nil, h, nil, "", map[string]any{"range": rng})
}

// --- questions -------------------------------------------------------------

func (p *probe) q1() error {
	pth := p.dir + "/q1.bin"
	try := func(label string) {
		c1, _, _ := p.call("q1-"+label+"-checklogin", http.MethodGet, "/api/check/login", url.Values{}, nil)
		_, h, b, _ := p.callFull("q1-"+label+"-list", http.MethodGet, "/api/list", url.Values{"dir": {"/"}, "num": {"10"}}, nil)
		c2 := envelopeCode(b)
		c3, _, _ := p.callMultipart("q1-"+label+"-precreate", "/api/precreate", url.Values{}, []field{
			{"path", pth}, {"autoinit", "1"}, {"size", "1"}, {"target_path", p.dir + "/"}, {"block_list", `["` + placeholderMD5 + `"]`},
		}, nil)
		p.note("Q1 %s: check/login errno %d, list errno %d (Url-Domain-Prefix %q), precreate errno %d", label, c1, c2, h.Get("Url-Domain-Prefix"), c3)
	}
	p.noSwitch = true
	defer func() { p.noSwitch = false; p.c.SetCookie(p.goodCookie) }()
	try("valid")
	p.c.SetCookie("ndus=garbage; lang=en")
	try("garbage")
	p.c.SetCookie("")
	try("empty")
	p.c.SetCookie(p.goodCookie)
	if base := p.c.BaseURL(); base != defaultDomain {
		p.c.SetBaseURL(defaultDomain)
		try("valid-on-default-domain")
		p.c.SetBaseURL(base)
	} else {
		p.note("Q1: base URL is the default domain; no regional host to compare")
	}
	return nil
}

func (p *probe) q2() error {
	token := p.c.JsToken()
	defer p.c.SetJsToken(token)
	d := p.dir + "/q2dir"
	if _, err := p.mkdir("q2-mkdir", d); err != nil {
		return err
	}
	rename := func(label, newName string) int {
		code, _ := p.fileManager("q2-rename-"+label, "rename", []api.OperationalItem{{Path: d, NewName: newName}})
		return code
	}
	p.c.SetJsToken("")
	cNone := rename("notoken", "q2dir-a")
	_, cListNone, _ := p.list("q2-list-notoken", p.dir)
	cMk, _ := p.mkdir("q2-mkdir-notoken", p.dir+"/q2-notoken")
	cPre, _, _ := p.callMultipart("q2-precreate-notoken", "/api/precreate", url.Values{}, []field{
		{"path", p.dir + "/q2.bin"}, {"autoinit", "1"}, {"size", "1"}, {"target_path", p.dir + "/"}, {"block_list", `["` + placeholderMD5 + `"]`},
	}, nil)
	mangled := "X"
	if len(token) > 1 {
		mangled = strings.Repeat("A", len(token)-1) + "Z"
	}
	p.c.SetJsToken(mangled)
	cBad := rename("mangled", "q2dir-b")
	_, cListBad, _ := p.list("q2-list-mangled", p.dir)
	p.c.SetJsToken(token)
	cGood := rename("good", "q2dir-c")
	p.note("Q2: filemanager rename errno: no token %d, mangled %d, good %d; without token: list %d, mkdir %d, precreate %d; list with mangled %d",
		cNone, cBad, cGood, cListNone, cMk, cPre, cListBad)
	return nil
}

func decodedPair(s string) string {
	return fmt.Sprintf("%s (decoded %s)", s, api.DecodeMD5(s))
}

type hashRow struct {
	Name         string   `json:"name"`
	Size         int      `json:"size"`
	ContentMD5   string   `json:"contentMD5"`
	Blocks       []string `json:"blocks"`
	BlockListMD5 string   `json:"blockListMD5"`
	JSONMD5      string   `json:"jsonMD5"`
	CreateRaw    string   `json:"createRaw"`
	ListRaw      string   `json:"listRaw"`
	MetasRaw     string   `json:"metasRaw"`
	LocalMtime   int64    `json:"localMtime"`
}

func (p *probe) q3() error {
	sizes := []struct {
		name string
		size int
	}{{"s1.bin", 1}, {"s4m-1.bin", chunkSize - 1}, {"s4m.bin", chunkSize}, {"s4m+1.bin", chunkSize + 1}, {"s20m.bin", 20 * 1024 * 1024}}
	for _, s := range sizes {
		r, err := p.upload("q3-"+s.name, s.name, content(s.size), uploadOpts{})
		if err != nil {
			return err
		}
		if r.Errno != 0 {
			p.note("Q3 %s: create errno %d", s.name, r.Errno)
		}
	}
	items, code, err := p.list("q3-list", p.dir)
	if err != nil || code != 0 {
		return fmt.Errorf("list errno %d: %v", code, err)
	}
	byName := map[string]*api.Item{}
	for _, it := range items {
		byName[it.Name] = it
	}
	var rows []hashRow
	for _, s := range sizes {
		r := p.uploaded[s.name]
		it := byName[s.name]
		meta, _, _ := p.stat("q3-metas-"+s.name, r.Path, false)
		row := hashRow{Name: s.name, Size: s.size, ContentMD5: md5hex(r.Data), Blocks: r.Blocks, BlockListMD5: blockListMD5(r.Blocks), CreateRaw: r.CreateMD5}
		j, _ := json.Marshal(r.Blocks)
		row.JSONMD5 = md5hex(j)
		if it != nil {
			row.ListRaw, row.LocalMtime = it.MD5, it.LocalMtime
		}
		if meta != nil {
			row.MetasRaw = meta.MD5
		}
		rows = append(rows, row)
		match := func(raw string) string {
			d := api.DecodeMD5(raw)
			switch {
			case raw == "":
				return "empty"
			case raw == row.ContentMD5:
				return "raw=content"
			case d == row.ContentMD5:
				return "decoded=content"
			case raw == row.JSONMD5:
				return "raw=json(blocks)"
			case d == row.JSONMD5:
				return "decoded=json(blocks)"
			}
			return "no match"
		}
		p.note("Q3 %s (%d B, %d blocks): create %s; list %s; filemetas %s", s.name, s.size, len(r.Blocks), match(row.CreateRaw), match(row.ListRaw), match(row.MetasRaw))
		p.note("Q4 %s: list local_mtime %d (sent %d), server_mtime %d", s.name, row.LocalMtime, probeMtime, func() int64 {
			if it != nil {
				return it.ServerModifiedTime
			}
			return 0
		}())
	}
	b, _ := json.MarshalIndent(rows, "", "  ")
	_ = os.WriteFile(filepath.Join(p.out, "hashes.json"), b, 0o600)
	if p.webFile != "" {
		if err := p.q3web(); err != nil {
			p.note("Q3 web file: %v", err)
		}
	}
	return nil
}

func (p *probe) q3web() error {
	meta, code, err := p.stat("q3-web-metas", p.webFile, true)
	if err != nil || meta == nil {
		return fmt.Errorf("filemetas errno %d: %v", code, err)
	}
	if meta.Size > 300*1024*1024 {
		return fmt.Errorf("web file too big to download (%d bytes)", meta.Size)
	}
	items, _, _ := p.list("q3-web-list", path.Dir(p.webFile))
	var listMD5 string
	for _, it := range items {
		if it.Path == p.webFile || it.Name == path.Base(p.webFile) {
			listMD5 = it.MD5
		}
	}
	if meta.DownloadLink == "" {
		return errors.New("no dlink")
	}
	status, _, data, err := p.get("q3-web-download", p.c, meta.DownloadLink, "")
	if err != nil || status/100 != 2 {
		return fmt.Errorf("download HTTP %d: %v", status, err)
	}
	blocks := blockMD5s(data)
	j, _ := json.Marshal(blocks)
	p.note("Q3 web file (%d B, %d blocks of 4 MiB): content %s, json(4MiB blocks) %s; list md5 %s; filemetas md5 %s",
		len(data), len(blocks), md5hex(data), md5hex(j), decodedPair(listMD5), decodedPair(meta.MD5))
	return nil
}

func (p *probe) q5() error {
	try := func(label string, o uploadOpts) {
		r, err := p.upload("q5-"+label, "zero-"+label+".bin", []byte{}, o)
		if err != nil {
			p.note("Q5 %s: %v", label, err)
			return
		}
		meta, code, _ := p.stat("q5-metas-"+label, r.Path, false)
		size := int64(-1)
		if meta != nil {
			size = meta.Size
		}
		p.note("Q5 %s: create errno %d, filemetas errno %d size %d", label, r.Errno, code, size)
	}
	try("emptylist", uploadOpts{noChunks: true, precreateList: []string{}, createList: []string{}})
	try("emptymd5", uploadOpts{noChunks: true, precreateList: []string{emptyMD5}, createList: []string{emptyMD5}})
	try("emptychunk", uploadOpts{emptyChunk: true, precreateList: []string{emptyMD5}, createList: []string{emptyMD5}})
	return nil
}

func (p *probe) download(step, pth string) ([]byte, error) {
	meta, code, err := p.stat(step+"-metas", pth, true)
	if err != nil || meta == nil || meta.DownloadLink == "" {
		return nil, fmt.Errorf("no dlink (errno %d): %v", code, err)
	}
	status, _, b, err := p.get(step+"-get", p.c, meta.DownloadLink, "")
	if err != nil || status/100 != 2 {
		return nil, fmt.Errorf("HTTP %d: %v", status, err)
	}
	return b, nil
}

func (p *probe) q6() error {
	a, err := p.upload("q6-first", "over.bin", []byte("first content"), uploadOpts{rtype: 3})
	if err != nil {
		return err
	}
	b, err := p.upload("q6-second", "over.bin", []byte("second content, longer"), uploadOpts{rtype: 3})
	if err != nil {
		return err
	}
	items, _, _ := p.list("q6-list", p.dir)
	var names []string
	for _, it := range items {
		if strings.HasPrefix(it.Name, "over") {
			names = append(names, fmt.Sprintf("%s(%d B, id %d)", it.Name, it.Size, it.ID))
		}
	}
	got, derr := p.download("q6-download", p.dir+"/over.bin")
	p.note("Q6 rtype=3: create errno %d then %d; fs_id %d -> %d (same: %v); dir has %v; content now %q (err %v)",
		a.Errno, b.Errno, a.FsID, b.FsID, a.FsID == b.FsID, names, string(got), derr)
	return nil
}

func (p *probe) q7() error {
	r, ok := p.uploaded["s20m.bin"]
	if !ok {
		return errors.New("needs Q3's s20m.bin")
	}
	meta, code, err := p.stat("q7-metas-dlink", r.Path, true)
	if err != nil || meta == nil {
		return fmt.Errorf("filemetas errno %d: %v", code, err)
	}
	dl := meta.DownloadLink
	p.note("Q7: filemetas dlink=1 gives a dlink: %v", dl != "")
	noCookie := terabox.NewProbeClient(p.ctx, "", p.c.BaseURL(), p.ua)
	check := func(label string, c *terabox.ProbeClient, u string, start, end int) {
		status, h, b, err := p.get("q7-"+label, c, u, fmt.Sprintf("bytes=%d-%d", start, end))
		same := err == nil && bytes.Equal(b, r.Data[start:end+1])
		p.note("Q7 %s: HTTP %d, Content-Range %q, %d bytes, bytes match range: %v (err %v)", label, status, h.Get("Content-Range"), len(b), same, err)
	}
	if dl != "" {
		check("filemetas-cookie", p.c, dl, 0, 9)
		check("filemetas-nocookie", noCookie, dl, 0, 9)
		check("filemetas-mid", p.c, dl, 5_000_000, 5_000_099)
		if u, err := url.Parse(dl); err == nil {
			q := u.Query()
			if q.Has("sign") {
				q.Set("sign", "AAAA"+q.Get("sign"))
				u.RawQuery = q.Encode()
				status, _, b, _ := p.get("q7-badsign", p.c, u.String(), "bytes=0-9")
				p.note("Q7 tampered sign: HTTP %d, body %q", status, truncate(string(b), 200))
			}
		}
	}
	code, b, err := p.call("q7-homeinfo", http.MethodGet, "/api/home/info", url.Values{}, nil)
	if err != nil {
		return err
	}
	var hi api.ResponseHomeInfo
	_ = json.Unmarshal(b, &hi)
	sign := api.Sign(hi.Data.Sign3, hi.Data.Sign1)
	if hi.Data.Sign3 == "" {
		p.note("Q7: home/info errno %d gave no sign3", code)
		return nil
	}
	code, b, err = p.call("q7-download", http.MethodGet, "/api/download", url.Values{
		"type": {"dlink"}, "vip": {"2"}, "sign": {sign}, "timestamp": {strconv.FormatInt(hi.Data.Timestamp, 10)},
		"need_speed": {"1"}, "fidlist": {fmt.Sprintf("[%d]", r.FsID)},
	}, nil)
	if err != nil {
		return err
	}
	var d api.ResponseDownload
	_ = json.Unmarshal(b, &d)
	p.note("Q7 /api/download: errno %d, %d dlinks", code, len(d.DownloadLink))
	if len(d.DownloadLink) > 0 {
		check("apidownload-cookie", p.c, d.DownloadLink[0].URL, 0, 9)
		check("apidownload-nocookie", noCookie, d.DownloadLink[0].URL, 0, 9)
	}
	if p.slow && dl != "" {
		fmt.Println("Q7: waiting 20 minutes to re-use the dlink ...")
		select {
		case <-time.After(20 * time.Minute):
		case <-p.ctx.Done():
			return p.ctx.Err()
		}
		check("filemetas-after20m", p.c, dl, 0, 9)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (p *probe) q8() error {
	if _, err := p.upload("q8-case", "Case.txt", []byte("c"), uploadOpts{}); err != nil {
		return err
	}
	meta, code, _ := p.stat("q8-stat-lower", p.dir+"/case.txt", false)
	p.note("Q8: stat case.txt after creating Case.txt: errno %d, found %v", code, meta != nil)
	lower, _ := p.upload("q8-case-lower", "case.txt", []byte("l"), uploadOpts{})
	p.note("Q8: creating case.txt next to Case.txt (rtype 0): create errno %d, stored as %q", lower.Errno, path.Base(lower.Path))
	names := []string{"a+b.txt", "a&b.txt", "a%20b.txt", "a#b.txt", "a?b.txt", `a\b.txt`, "a:b.txt", "a*b.txt", `a"b.txt`, "a<b.txt", "a>b.txt", "a|b.txt", " lead.txt", "trail.txt ", "trail.", "…ünï.txt"}
	created := map[string]int{}
	for i, n := range names {
		r, err := p.upload(fmt.Sprintf("q8-name%02d", i), n, []byte("n"), uploadOpts{})
		if err != nil {
			return err
		}
		created[n] = r.Errno
	}
	items, _, _ := p.list("q8-list", p.dir)
	stored := map[string]bool{}
	for _, it := range items {
		stored[it.Name] = true
	}
	for _, n := range names {
		p.note("Q8 name %q: create errno %d, listed under the same name: %v", n, created[n], stored[n])
	}
	var all []string
	for _, it := range items {
		all = append(all, fmt.Sprintf("%q", it.Name))
	}
	sort.Strings(all)
	p.note("Q8 stored names: %s", strings.Join(all, " "))
	return nil
}

func (p *probe) recycleList(step string) ([]map[string]any, int, error) {
	code, b, err := p.call(step, http.MethodGet, "/api/recycle/list", url.Values{"page": {"1"}, "num": {"100"}, "order": {"time"}, "desc": {"1"}}, nil)
	if err != nil {
		return nil, code, err
	}
	var r struct {
		List []map[string]any `json:"list"`
	}
	_ = json.Unmarshal(b, &r)
	return r.List, code, nil
}

func inRecycle(list []map[string]any, id uint64) bool {
	for _, it := range list {
		if v, ok := it["fs_id"].(float64); ok && uint64(v) == id {
			return true
		}
	}
	return false
}

func (p *probe) q9() error {
	r, err := p.upload("q9-up", "del.bin", []byte("delete me"), uploadOpts{})
	if err != nil {
		return err
	}
	code, err := p.fileManager("q9-delete", "delete", []string{r.Path})
	if err != nil {
		return err
	}
	l, lc, _ := p.recycleList("q9-recycle-list")
	in := inRecycle(l, r.FsID)
	p.note("Q9: filemanager delete errno %d; recycle/list errno %d, %d entries, deleted fs_id in trash: %v", code, lc, len(l), in)
	dc, b, err := p.call("q9-recycle-delete", http.MethodPost, "/api/recycle/delete", url.Values{}, url.Values{"fidlist": {fmt.Sprintf("[%d]", r.FsID)}})
	if err != nil {
		return err
	}
	l2, _, _ := p.recycleList("q9-recycle-list2")
	p.note("Q9: recycle/delete fidlist=[id]: errno %d (body %s); still in trash afterwards: %v; trash entries %d -> %d",
		dc, truncate(string(b), 200), inRecycle(l2, r.FsID), len(l), len(l2))
	return nil
}

func (p *probe) q10() error {
	r, err := p.upload("q10-reallist", "reallist.bin", content(chunkSize+1), uploadOpts{realList: true})
	if err != nil {
		return err
	}
	ph := p.uploaded["s4m+1.bin"]
	p.note("Q10: 4 MiB+1 with the real block list at precreate: create errno %d; with the placeholder (Q3): errno %d (uploaded in Q3: %v)",
		r.Errno, ph.Errno, ph.Name != "")
	return nil
}

func (p *probe) q11() error {
	a, err := p.upload("q11-a", "a.bin", []byte("AAAA"), uploadOpts{})
	if err != nil {
		return err
	}
	if _, err := p.upload("q11-b", "b.bin", []byte("BBBBBB"), uploadOpts{}); err != nil {
		return err
	}
	code, err := p.fileManager("q11-move", "move", []api.OperationalItem{{Path: a.Path, Destination: p.dir, NewName: "b.bin", OnDuplicate: "overwrite"}})
	if err != nil {
		return err
	}
	items, _, _ := p.list("q11-list", p.dir)
	var names []string
	for _, it := range items {
		if strings.HasPrefix(it.Name, "a") && strings.HasSuffix(it.Name, ".bin") || strings.HasPrefix(it.Name, "b") {
			names = append(names, it.Name)
		}
	}
	got, derr := p.download("q11-download", p.dir+"/b.bin")
	p.note("Q11: move a.bin onto b.bin ondup=overwrite: errno %d; names now %v; b.bin content %q (err %v)", code, names, string(got), derr)
	return nil
}

func (p *probe) q12() error {
	const n = 1100
	list := make([]string, n)
	for i := range list {
		list[i] = md5hex([]byte(strconv.Itoa(i)))
	}
	lj, _ := json.Marshal(list)
	size := strconv.FormatInt(int64(n)*chunkSize, 10)
	code, b, err := p.callMultipart("q12-precreate", "/api/precreate", url.Values{}, []field{
		{"path", p.dir + "/big.bin"}, {"autoinit", "1"}, {"local_mtime", strconv.Itoa(probeMtime)}, {"file_limit_switch_v34", "true"},
		{"size", size}, {"target_path", p.dir + "/"}, {"block_list", string(lj)},
	}, nil)
	if err != nil {
		return err
	}
	var pr api.ResponsePrecreate
	_ = json.Unmarshal(b, &pr)
	p.note("Q12: precreate of %d blocks (%s B) on this account: errno %d, return_type %d, %d blocks requested", n, size, code, pr.Type, len(pr.BlockList))
	return nil
}

func (p *probe) q13() error {
	var mu sync.Mutex
	counts := map[string]int{}
	saved := 0
	g := errgroup.Group{}
	g.SetLimit(16)
	start := time.Now()
	for i := range 200 {
		g.Go(func() error {
			q := url.Values{"dir": {p.dir}, "num": {"10"}, "app_id": {"250528"}, "channel": {"dubox"}, "clienttype": {"0"}}
			if t := p.c.JsToken(); t != "" {
				q.Set("jsToken", t)
			}
			status, h, b, err := p.c.Do(p.ctx, http.MethodGet, "/api/list", q, nil, "")
			key := ""
			if err != nil {
				key = "neterr"
			} else {
				key = fmt.Sprintf("HTTP %d errno %d", status, envelopeCode(b))
			}
			mu.Lock()
			counts[key]++
			doSave := (err == nil && (status != 200 || envelopeCode(b) != 0)) && saved < 5
			if doSave {
				saved++
			}
			mu.Unlock()
			if doSave {
				p.save(fmt.Sprintf("q13-burst-%03d", i), map[string]any{"path": "/api/list"}, status, h, b, "")
			}
			return nil
		})
	}
	_ = g.Wait()
	p.note("Q13: 200 list calls, 16 in flight, %v: %v", time.Since(start).Round(time.Millisecond), counts)
	return nil
}

func (p *probe) q14() error {
	p.mu.Lock()
	names := map[string]int{}
	for _, c := range p.cookies {
		if !strings.HasPrefix(c.Step, "q15") {
			names[c.Name]++
		}
	}
	fresh := maps2(p.fresh)
	p.mu.Unlock()
	p.note("Q14: Set-Cookie names seen on API answers (count): %v (details in set-cookies.json)", names)
	if len(fresh) == 0 {
		p.note("Q14: no Set-Cookie on API answers: nothing to extend")
		return nil
	}
	merged := mergeCookie(p.goodCookie, fresh)
	p.c.SetCookie(merged)
	defer p.c.SetCookie(p.goodCookie)
	code, _, err := p.call("q14-checklogin-merged", http.MethodGet, "/api/check/login", url.Values{}, nil)
	p.note("Q14: check/login with the newest Set-Cookie values merged in: errno %d (err %v); ndus replaced: %v", code, err, fresh["ndus"] != "")
	return nil
}

func maps2(m map[string]string) map[string]string {
	r := map[string]string{}
	for k, v := range m {
		r[k] = v
	}
	return r
}

// mergeCookie replaces/adds name=value pairs in a cookie header value.
func mergeCookie(cookie string, set map[string]string) string {
	var order []string
	vals := map[string]string{}
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		if _, ok := vals[k]; !ok {
			order = append(order, k)
		}
		vals[k] = v
	}
	for k, v := range set {
		if _, ok := vals[k]; !ok {
			order = append(order, k)
		}
		vals[k] = v
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, k+"="+vals[k])
	}
	return strings.Join(parts, "; ")
}

var templateDataRe = regexp.MustCompile(`<script>var templateData = (.*?);</script>`)

// loginSession runs the wap login page, prelogin and getpubkey with a
// fresh cookie jar. It returns the client (cookie jar in its Cookie).
func (p *probe) loginSession(label string) (*terabox.ProbeClient, map[string]any, string, string, error) {
	lc := terabox.NewProbeClient(p.ctx, "", defaultDomain, p.ua)
	lc.NoRedirect = true
	old := p.c
	p.c = lc
	defer func() { p.c = old }()
	jar := map[string]string{}
	absorb := func(h http.Header) {
		for _, c := range (&http.Response{Header: h}).Cookies() {
			jar[c.Name] = c.Value
		}
		lc.SetCookie(mergeCookie("", jar))
	}
	pagePath := "/wap/outlogin/login"
	var page []byte
	for i := range 6 {
		status, h, b, err := p.exchange(fmt.Sprintf("q15-%s-page%d", label, i), http.MethodGet, pagePath, nil, nil, nil, "", nil)
		if err != nil {
			return nil, nil, "", "", err
		}
		absorb(h)
		if status/100 != 3 {
			page = b
			break
		}
		loc, err := url.Parse(h.Get("Location"))
		if err != nil {
			return nil, nil, "", "", err
		}
		if loc.IsAbs() {
			origin := loc.Scheme + "://" + loc.Host
			if origin != lc.BaseURL() {
				p.note("Q15: login page redirects to host %s", origin)
				lc.SetBaseURL(origin)
			}
		}
		pagePath = loc.EscapedPath()
		if loc.RawQuery != "" {
			pagePath += "?" + loc.RawQuery
		}
	}
	pcftoken := ""
	if m := templateDataRe.FindSubmatch(page); m != nil {
		var td map[string]any
		if json.Unmarshal(m[1], &td) == nil {
			pcftoken, _ = td["pcftoken"].(string)
		}
	}
	if pcftoken == "" {
		if m := regexp.MustCompile(`"pcftoken"\s*:\s*"([^"]+)"`).FindSubmatch(page); m != nil {
			pcftoken = string(m[1])
		}
	}
	p.note("Q15 %s: login page: pcftoken found %v, cookies %v", label, pcftoken != "", keys(jar))
	form := url.Values{"client": {"web"}, "pass_version": {"2.8"}, "clientfrom": {"h5"}, "pcftoken": {pcftoken}, "email": {p.email}}
	_, h, b, err := p.callFull("q15-"+label+"-prelogin", http.MethodPost, "/passport/prelogin", nil, form)
	if err != nil {
		return nil, nil, "", "", err
	}
	absorb(h)
	var pre struct {
		Code int            `json:"code"`
		Data map[string]any `json:"data"`
	}
	_ = json.Unmarshal(b, &pre)
	if pre.Code != 0 || pre.Data == nil {
		return nil, nil, "", "", fmt.Errorf("prelogin code %d: %s", pre.Code, truncate(string(b), 300))
	}
	_, h, b, err = p.callFull("q15-"+label+"-getpubkey", http.MethodGet, "/passport/getpubkey", nil, nil)
	if err != nil {
		return nil, nil, "", "", err
	}
	absorb(h)
	var pk struct {
		Code int `json:"code"`
		Data struct {
			PP1 string `json:"pp1"`
			PP2 string `json:"pp2"`
		} `json:"data"`
	}
	_ = json.Unmarshal(b, &pk)
	pem, err := api.DecryptPubKey(pk.Data.PP1, pk.Data.PP2)
	if err != nil {
		return nil, nil, "", "", fmt.Errorf("getpubkey code %d: %w", pk.Code, err)
	}
	lc.SetCookie(mergeCookie("", jar))
	return lc, pre.Data, pcftoken, pem, nil
}

func keys(m map[string]string) []string {
	var k []string
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}

func anyString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case nil:
		return ""
	}
	return fmt.Sprint(v)
}

// login does one /passport/login; returns the ndus value (memory only).
func (p *probe) login(label, password string) (string, error) {
	if p.logins >= maxLogins {
		return "", errors.New("login budget used up")
	}
	lc, pre, pcftoken, pem, err := p.loginSession(label)
	if err != nil {
		return "", err
	}
	enc, err := api.EncryptPassword(password, pem)
	if err != nil {
		return "", err
	}
	jar := map[string]string{}
	for _, part := range strings.Split(lc.Cookie(), ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		jar[k] = v
	}
	seval, random := anyString(pre["seval"]), anyString(pre["random"])
	form := url.Values{
		"client": {"web"}, "pass_version": {"2.8"}, "clientfrom": {"h5"}, "pcftoken": {pcftoken},
		"prand": {api.PRand(seval, enc, p.email, jar["browserid"], random)}, "email": {p.email}, "pwd": {enc},
		"seval": {seval}, "random": {random}, "timestamp": {anyString(pre["timestamp"])},
	}
	old := p.c
	p.c = lc
	p.logins++
	_, h, b, err := p.callFull("q15-"+label+"-login", http.MethodPost, "/passport/login", nil, form)
	p.c = old
	if err != nil {
		return "", err
	}
	var lr struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	_ = json.Unmarshal(b, &lr)
	ndus := ""
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == "ndus" {
			ndus = c.Value
		}
	}
	var top map[string]any
	_ = json.Unmarshal(b, &top)
	p.note("Q15 %s: login code %d msg %q, keys %v, ndus set: %v, host %s", label, lr.Code, lr.Msg, mapKeys(top), ndus != "", lc.BaseURL())
	return ndus, nil
}

func mapKeys(m map[string]any) []string {
	var k []string
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}

func (p *probe) q15() error {
	if p.email == "" || p.pass == "" {
		return errors.New("no email/password in the config")
	}
	ndus, err := p.login("right", p.pass)
	if err != nil {
		return err
	}
	if ndus != "" {
		newCookie := "ndus=" + ndus + "; lang=en"
		p.c.SetCookie(newCookie)
		_, code, _ := p.list("q15-list-newcookie", p.dir)
		p.c.SetCookie(p.goodCookie)
		_, codeOld, _ := p.list("q15-list-oldcookie", p.dir)
		p.note("Q15: /api/list with the new ndus: errno %d; with the old (config) cookie after login: errno %d", code, codeOld)
		if codeOld != 0 && code == 0 {
			p.goodCookie = newCookie // keep working with the new session (memory only)
		}
	}
	if rightOnly {
		return nil
	}
	if _, err := p.login("wrong", p.pass+"-wrong"); err != nil {
		p.note("Q15 wrong password: %v", err)
	}
	return nil
}

// q16 records answers later tasks need as fixtures: quota, membership
// and an async copy polled through /share/taskquery.
func (p *probe) q16() error {
	code, b, err := p.call("q16-quota", http.MethodGet, "/api/quota", url.Values{"checkexpire": {"1"}, "checkfree": {"1"}}, nil)
	if err != nil {
		return err
	}
	var q api.ResponseQuota
	_ = json.Unmarshal(b, &q)
	p.note("Q16 quota: errno %d, total %d, used %d, free %d (total-used %d)", code, q.Total, q.Used, q.Free, q.Total-q.Used)
	code, b, err = p.call("q16-membership", http.MethodGet, "/rest/2.0/membership/proxy/user", url.Values{"method": {"query"}, "membership_version": {"1.0"}}, nil)
	if err != nil {
		return err
	}
	var u api.ResponseUser
	_ = json.Unmarshal(b, &u)
	p.note("Q16 membership: errno %d, is_vip %d", code, u.Data.MemberInfo.IsVIP)
	r, err := p.upload("q16-up", "copysrc.bin", []byte("copy me"), uploadOpts{})
	if err != nil {
		return err
	}
	code, err = p.fileManager("q16-copy", "copy", []api.OperationalItem{{Path: r.Path, Destination: p.dir, NewName: "copydst.bin", OnDuplicate: "overwrite"}})
	p.note("Q16 copy (async=2): errno %d (err %v)", code, err)
	code, err = p.fileManager("q16-copy-exists", "copy", []api.OperationalItem{{Path: r.Path, Destination: p.dir, NewName: "copydst.bin", OnDuplicate: "fail"}})
	p.note("Q16 copy onto existing with ondup=fail: errno %d (err %v)", code, err)
	return nil
}

func (p *probe) cleanup() error {
	fmt.Println("\n=== cleanup ===")
	p.c.SetCookie(p.goodCookie)
	code, err := p.fileManager("cleanup-delete", "delete", []string{p.dir})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("delete errno %d", code)
	}
	return nil
}
