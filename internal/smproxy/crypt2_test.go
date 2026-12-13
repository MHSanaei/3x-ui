package smproxy

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func TestSMProxyCrypt2RoundTrip(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{"https://vpn.example/sub/abc", "https://пример.рф:2096/sub/ABC?a=b+c&d=%2F#фрагмент"} {
		first, err := smproxyCrypt(source, &key.PublicKey)
		if err != nil {
			t.Fatal(err)
		}
		second, err := smproxyCrypt(source, &key.PublicKey)
		if err != nil || first == second {
			t.Fatal("fresh randomness required")
		}
		frame, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(first, "smproxy://crypt2/"))
		if err != nil || len(frame) != 8+384+12+len([]byte(source))+16 {
			t.Fatal("invalid frame")
		}
		der, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
		kid := sha256.Sum256(der)
		if !bytes.Equal(frame[:8], kid[:8]) {
			t.Fatal("key id")
		}
		session, err := rsa.DecryptOAEP(sha256.New(), rand.Reader, key, frame[8:392], nil)
		if err != nil {
			t.Fatal(err)
		}
		block, err := aes.NewCipher(session)
		if err != nil {
			t.Fatal(err)
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := gcm.Open(nil, frame[392:404], frame[404:], []byte("SMProxy crypt2"))
		if err != nil || string(plain) != source {
			t.Fatalf("round trip: %v", err)
		}
		frame[len(frame)-1] ^= 1
		if _, err = gcm.Open(nil, frame[392:404], frame[404:], []byte("SMProxy crypt2")); err == nil {
			t.Fatal("tampering accepted")
		}
	}
}

func TestSMProxyCrypt2BoundsAndPublicKey(t *testing.T) {
	key, err := smproxyKey()
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	if hex.EncodeToString(sum[:8]) != "b9e3c20a4eaedb4d" {
		t.Fatal("published key id changed")
	}
	for _, source := range []string{"", "javascript:alert(1)", "https://u:p@example.com/x", "https:///x", "https://example.com/a b", "https://example.com/a\nb", "https://example.com/" + strings.Repeat("a", 8192)} {
		if _, err := smproxyCrypt(source, key); err == nil {
			t.Errorf("invalid source accepted: %.40q", source)
		}
	}
}
