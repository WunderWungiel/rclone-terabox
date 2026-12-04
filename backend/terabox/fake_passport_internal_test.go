package terabox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/WunderWungiel/rclone-terabox/backend/terabox/api"
)

// Credentials the fake accepts.
const (
	fakeEmail    = "user@example.test"
	fakePassword = "secret-pw-123"
)

// The fake's RSA key, generated once for the whole test binary.
var (
	fakeKeyOnce sync.Once
	fakeKey     *rsa.PrivateKey
	fakePP1     string
	fakePP2     = "k3yX0123456789ab"
)

func fakePassportKey() *rsa.PrivateKey {
	fakeKeyOnce.Do(func() {
		var err error
		fakeKey, err = rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			panic(err)
		}
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&fakeKey.PublicKey)})
		// Encrypt like the server: AES-128-CBC, key = pp2, IV = the
		// first 16 characters of pp1, URL-safe base64 ciphertext after.
		iv := "ivXabcdefghijklm"
		block, _ := aes.NewCipher([]byte(fakePP2))
		pad := aes.BlockSize - len(pemKey)%aes.BlockSize
		plain := append(pemKey, []byte(strings.Repeat(string(rune(pad)), pad))...)
		ct := make([]byte, len(plain))
		cipher.NewCBCEncrypter(block, []byte(iv)).CryptBlocks(ct, plain)
		fakePP1 = strings.NewReplacer("+", "-", "/", "_").Replace(iv + base64.StdEncoding.EncodeToString(ct))
	})
	return fakeKey
}

// servePassport answers the login endpoints. It returns false for other
// paths. Call without ft.mu held.
func (ft *fakeTerabox) servePassport(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/wap/outlogin/login":
		http.SetCookie(w, &http.Cookie{Name: "browserid", Value: "bid-1", Path: "/"})
		_, _ = fmt.Fprint(w, `<html><script>var templateData = {"pcftoken":"pcf-1","uk":0};</script></html>`)
	case "/passport/prelogin":
		if r.PostForm.Get("pcftoken") != "pcf-1" || r.PostForm.Get("email") == "" {
			ft.reply(w, map[string]any{"code": 3, "msg": "bad prelogin"})
			return true
		}
		ft.reply(w, map[string]any{"code": 0, "data": map[string]any{"seval": "seval-1", "random": "7", "timestamp": 1700000000}})
	case "/passport/getpubkey":
		fakePassportKey()
		ft.reply(w, map[string]any{"code": 0, "data": map[string]any{"pp1": fakePP1, "pp2": fakePP2}})
	case "/passport/login":
		ft.mu.Lock()
		ft.loginCalls++
		captcha, wrong := ft.captchaNext, ft.wrongPassword
		ft.captchaNext = false
		ft.mu.Unlock()
		if captcha {
			ft.reply(w, map[string]any{"errno": 424629, "errmsg": "need verify"})
			return true
		}
		f := r.PostForm
		ok := !wrong && f.Get("email") == fakeEmail && ft.passwordOK(f.Get("pwd"))
		bid := ""
		if c, err := r.Cookie("browserid"); err == nil {
			bid = c.Value
		}
		ok = ok && f.Get("prand") == api.PRand(f.Get("seval"), f.Get("pwd"), f.Get("email"), bid, f.Get("random"))
		if !ok {
			ft.reply(w, map[string]any{"errno": 460030, "errmsg": "dragdrop"})
			return true
		}
		ft.mu.Lock()
		ft.cookie = fmt.Sprintf("fresh%d", ft.loginCalls)
		ft.badCookieAfter = 0
		v := ft.cookie
		ft.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "ndus", Value: v, MaxAge: 31536000, Domain: ".terabox.test", Path: "/"})
		ft.reply(w, map[string]any{"code": 0, "data": map[string]any{"url_domain_prefix": "www"}, "msg": ""})
	default:
		return false
	}
	return true
}

func (ft *fakeTerabox) passwordOK(pwd string) bool {
	raw, err := base64.URLEncoding.DecodeString(pwd)
	if err != nil {
		return false
	}
	plain, err := rsa.DecryptPKCS1v15(nil, fakePassportKey(), raw) //nolint:staticcheck // the login protocol uses PKCS#1 v1.5
	if err != nil {
		return false
	}
	sum := md5.Sum([]byte(fakePassword))
	return string(plain) == hex.EncodeToString(sum[:])+"32"
}
