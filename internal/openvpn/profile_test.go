package openvpn

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func testProfile(t *testing.T, passwordAuth bool) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	text := "\nclient\ndev tun\nremote 127.0.0.1 1194\nremote-cert-tls server\n<ca>\n" + cert + "</ca>\n"
	if passwordAuth {
		return text + "auth-user-pass\n"
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return text + "<cert>\n" + cert + "</cert>\n<key>\n" +
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})) + "</key>\n"
}

func TestManagedProfileValidationAndRoundTrip(t *testing.T) {
	certificate := testProfile(t, false)
	password := testProfile(t, true)
	for _, tc := range []struct {
		name, profile, user, password, rejected string
	}{
		{name: "certificate", profile: certificate},
		{name: "password", profile: strings.ReplaceAll(password, "\n", "\r\n"), user: "fixture", password: " secret "},
		{name: "password ignores client cert file paths", profile: password + "cert /private/client.crt\nkey /private/client.key\n", user: "fixture", password: "secret"},
		{name: "missing credentials", profile: password, rejected: "missing_required"},
		{name: "incomplete credentials", profile: password, user: "fixture", rejected: "both username and password"},
		{name: "unused credentials", profile: certificate, user: "fixture", password: "never-log-this", rejected: "auth-user-pass"},
		{name: "oversized", profile: strings.Repeat("x", MaxProfileBytes+1), rejected: "size"},
		{name: "external key", profile: certificate + "key /private/never-log-this\n", rejected: "file_unavailable"},
		{name: "unsupported script", profile: certificate + "up /private/never-log-this\n", rejected: "invalid_value"},
		{name: "unsupported plugin", profile: certificate + "plugin /private/never-log-this\n", rejected: "unsupported_directive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := Settings{Profile: tc.profile, Username: tc.user, Password: tc.password}
			data, err := json.Marshal(settings)
			if err != nil {
				t.Fatal(err)
			}
			var decoded Settings
			if err := json.Unmarshal(data, &decoded); err != nil || decoded != settings {
				t.Fatal("settings failed to round-trip exactly", err)
			}
			_, err = decoded.clientConfig()
			if tc.rejected != "" {
				if err == nil || !strings.Contains(err.Error(), tc.rejected) || strings.Contains(err.Error(), "never-log-this") {
					t.Fatalf("unexpected diagnostic: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}
