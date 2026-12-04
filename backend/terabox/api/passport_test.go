package api

import (
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Golden vector from the JavaScript reference (seiya-npm/terabox-api decryptAES).
func TestDecryptPubKey(t *testing.T) {
	pp1 := "ivXabcdefghijklmc6inkR99_eLaLcauwExYXYbLMm0HOqoqZD0Azy55f-waV8IS3Q4jV-4dDO8RTs6TCVuVBeNo2crDOxkx-sHU9OmRx23iSgZ-AdveXdKrL5MsJSktlQhrK6wLYnVklvBI"
	got, err := DecryptPubKey(pp1, "k3yX0123456789ab")
	require.NoError(t, err)
	assert.Equal(t, "-----BEGIN PUBLIC KEY-----\nMFwwDQYJKoZIhvcNAQEBBQADSwAwSAJBAK+/test\n-----END PUBLIC KEY-----", got)

	_, err = DecryptPubKey("short", "k3yX0123456789ab")
	assert.Error(t, err)
	_, err = DecryptPubKey(pp1, "badkey")
	assert.Error(t, err)
}

func TestEncryptPassword(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	enc, err := EncryptPassword("hunter2", pemKey)
	require.NoError(t, err)
	assert.False(t, strings.ContainsAny(enc, "+/"), "must be URL-safe base64")

	raw, err := base64.URLEncoding.DecodeString(enc)
	require.NoError(t, err)
	plain, err := rsa.DecryptPKCS1v15(nil, key, raw) //nolint:staticcheck // checks the protocol's PKCS#1 v1.5 output
	require.NoError(t, err)
	sum := md5.Sum([]byte("hunter2"))
	assert.Equal(t, hex.EncodeToString(sum[:])+"32", string(plain))

	// The server sends a PKCS#1 "RSA PUBLIC KEY" block.
	pkcs1 := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PUBLIC KEY", Bytes: x509.MarshalPKCS1PublicKey(&key.PublicKey)}))
	enc, err = EncryptPassword("hunter2", pkcs1)
	require.NoError(t, err)
	raw, err = base64.URLEncoding.DecodeString(enc)
	require.NoError(t, err)
	plain, err = rsa.DecryptPKCS1v15(nil, key, raw) //nolint:staticcheck // checks the protocol's PKCS#1 v1.5 output
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(sum[:])+"32", string(plain))

	_, err = EncryptPassword("x", "not a pem")
	assert.Error(t, err)
}

// Golden vector from the JavaScript reference (prandGen).
func TestPRand(t *testing.T) {
	assert.Equal(t, "cf1a8b85dcb0b0b87abfd4e9ce5b3e778a187814", PRand("SEVAL", "ENCPWD", "a@b.c", "BID", "RAND"))
}
