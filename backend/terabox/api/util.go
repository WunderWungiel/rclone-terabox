package api

import (
	"encoding/base64"
	"fmt"
	"net/textproto"
	"strconv"
	"strings"
)

// ParseCookie normalises a cookie option value.
//
// It trims spaces and surrounding double quotes. A bare value (a single
// part without "=") is taken as the ndus cookie and becomes
// "ndus=<value>; lang=en". Anything else is returned unchanged.
func ParseCookie(s string) string {
	s = textproto.TrimString(s)
	if len(s) > 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s != "" && !strings.Contains(s, ";") && !strings.Contains(s, "=") {
		return "ndus=" + s + "; lang=en"
	}
	return s
}

// Sign computes the download signature used by /api/download.
//
// It is an RC4-style keystream over s1 applied to s2, base64 encoded
// (standard alphabet).
func Sign(s1, s2 string) string {
	var key, perm [256]int
	n := len(s1)
	for q := range 256 {
		key[q] = int(s1[q%n])
		perm[q] = q
	}
	u := 0
	for q := range 256 {
		u = (u + perm[q] + key[q]) % 256
		perm[q], perm[u] = perm[u], perm[q]
	}
	out := make([]byte, len(s2))
	i, u := 0, 0
	for q := range len(s2) {
		i = (i + 1) % 256
		u = (u + perm[i]) % 256
		perm[i], perm[u] = perm[u], perm[i]
		k := perm[(perm[i]+perm[u])%256]
		out[q] = s2[q] ^ byte(k)
	}
	return base64.StdEncoding.EncodeToString(out)
}

// DecodeMD5 undoes the obfuscation Terabox applies to some md5 fields.
//
// Input that isn't 32 characters long is returned unchanged.
func DecodeMD5(s string) string {
	if len(s) != 32 {
		return s
	}
	o := s[:9] + fmt.Sprintf("%x", s[9]-'g') + s[10:]
	n := make([]byte, 0, len(o))
	for i := range len(o) {
		v, _ := strconv.ParseInt(o[i:i+1], 16, 8)
		n = append(n, fmt.Sprintf("%x", int(v)^(i&15))[0])
	}
	return string(n[8:16]) + string(n[0:8]) + string(n[24:32]) + string(n[16:24])
}

// Path returns p as an absolute Terabox path (leading "/").
func Path(p string) string {
	if !strings.HasPrefix(p, "/") {
		return "/" + p
	}
	return p
}
