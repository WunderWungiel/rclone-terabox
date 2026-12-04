package api

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// Helpers for the web passport login (pre-login, then login with an
// RSA-encrypted password), as used by terabox.com.

func toStdBase64(s string) string {
	return strings.NewReplacer("-", "+", "_", "/").Replace(s)
}

// DecryptPubKey decrypts the PEM public key from /passport/getpubkey.
//
// pp1 is a 16 character IV followed by base64 ciphertext, pp2 is the 16
// character AES-128 key; both use URL-safe base64 characters.
func DecryptPubKey(pp1, pp2 string) (string, error) {
	pp1, pp2 = toStdBase64(pp1), toStdBase64(pp2)
	if len(pp1) <= aes.BlockSize {
		return "", errors.New("terabox: public key answer too short")
	}
	block, err := aes.NewCipher([]byte(pp2))
	if err != nil {
		return "", fmt.Errorf("terabox: public key: %w", err)
	}
	ct, err := base64.StdEncoding.DecodeString(pp1[aes.BlockSize:])
	if err != nil {
		return "", fmt.Errorf("terabox: public key: %w", err)
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return "", errors.New("terabox: public key: bad ciphertext length")
	}
	cipher.NewCBCDecrypter(block, []byte(pp1[:aes.BlockSize])).CryptBlocks(ct, ct)
	pad := int(ct[len(ct)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(ct) {
		return "", errors.New("terabox: public key: bad padding")
	}
	return string(ct[:len(ct)-pad]), nil
}

// EncryptPassword encrypts a password for /passport/login: the hex MD5
// of the password plus its length ("32"), RSA PKCS#1 v1.5 encrypted with
// the PEM public key and encoded as URL-safe base64.
func EncryptPassword(password, pemKey string) (string, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return "", errors.New("terabox: invalid public key")
	}
	rsaPub, err := parseRSAPublicKey(block)
	if err != nil {
		return "", err
	}
	sum := md5.Sum([]byte(password))
	msg := hex.EncodeToString(sum[:])
	msg += fmt.Sprintf("%d", len(msg))
	enc, err := rsa.EncryptPKCS1v15(rand.Reader, rsaPub, []byte(msg)) //nolint:staticcheck // the login protocol requires PKCS#1 v1.5
	if err != nil {
		return "", fmt.Errorf("terabox: encrypt password: %w", err)
	}
	return base64.URLEncoding.EncodeToString(enc), nil
}

// parseRSAPublicKey accepts a PKCS#1 ("RSA PUBLIC KEY", what the server
// sends) or a PKIX ("PUBLIC KEY") block.
func parseRSAPublicKey(block *pem.Block) (*rsa.PublicKey, error) {
	if pub, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		return pub, nil
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("terabox: invalid public key: %w", err)
	}
	rsaPub, ok := pub.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("terabox: public key is not RSA")
	}
	return rsaPub, nil
}

// PRand computes the prand login field.
func PRand(seval, encPwd, email, browserID, random string) string {
	sum := sha1.Sum([]byte("web-" + seval + "-" + encPwd + "-" + email + "-" + browserID + "-" + random))
	return hex.EncodeToString(sum[:])
}
