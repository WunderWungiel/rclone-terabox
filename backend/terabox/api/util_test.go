package api

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseCookie(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"abc", "ndus=abc; lang=en"},
		{"\"ndus=x; a=b\"", "ndus=x; a=b"},
		{"  ndus=x  ", "ndus=x"},
	} {
		assert.Equal(t, tc.want, ParseCookie(tc.in), "input %q", tc.in)
	}
}

// Golden vectors produced by the reference implementation's sign().
func TestSignGolden(t *testing.T) {
	long := strings.Repeat("0123456789abcdef", 20) + "xyz" // 323 bytes, > 256
	for _, tc := range []struct{ s1, s2, want string }{
		{"abc", "hello", "pfi1RTc="},
		{"d76e889b6aafd3087ac3bd56f4d4053a", "1700000000", "c1d+EHqNuaZX6g=="},
		{"k", long, "X9OSYvP6kLmjX4XclaQkJR5rAIuBUHbvpkn9+wOxWwpkaQe+3jlKjPGwjwrQdi3ESJsDtxu5l5xk0L9yhDeeBUFY5M4yw87nxcG3+h1khW2S11/vON6jxegIkkpQQE5Zet7HaiSjY/YFdGp3UynxGDyXMsTQmDrvqnTI08Wo83aqf3BC+ip2l3YRln5pF7kwXZlcFyRdOLfOrYG5v4zxzMXAvHKj8WbNAv907RSwCZz2xcymEy8KDgcc+FGv/WMRCUMx3bFFUAaGgCVckOhYBkMqCtTz05Akv6mHGWrVVeHvOmIXdHWQrt95wFEUSi9mh4CbnBmiVXtfPsiTJqOjKnbsiDfDwQXSxtTMjriir+l90nodUsW8Pm4+clYlFSYT9ka6RMp0qb/XWQO+ucEZhjPf2evfwSZxJyZta7oIFmasy40="},
	} {
		assert.Equal(t, tc.want, Sign(tc.s1, tc.s2), "sign(%q, ...)", tc.s1)
	}
}

// Golden vectors produced by the reference implementation's decodeMD5().
func TestDecodeMD5(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"1b2c3d4e5h6a7b8c9d0e1f2a3b4c5d6e", "d8c1b6631a0f7829b2e790819c2d5a4d"},
		{"ffffffffgfffffffffffffffffffffff", "86543210fedcba9876543210fedcba98"},
		{"a9b1c5d3ej2f4a6b8c0d1e3f5a7b9c1d", "6a848784a89280b4d3d051f28d2e5b58"},
	} {
		assert.Equal(t, tc.want, DecodeMD5(tc.in), "input %q", tc.in)
	}
	short := "0123456789abcdef0123456789abcde" // 31 chars
	assert.Equal(t, short, DecodeMD5(short))
}

func TestPath(t *testing.T) {
	assert.Equal(t, "/", Path(""))
	assert.Equal(t, "/a/b", Path("a/b"))
	assert.Equal(t, "/a", Path("/a"))
}
