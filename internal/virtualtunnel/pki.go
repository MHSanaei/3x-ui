package virtualtunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultPKIIdentity = "3x-ui VPN"

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writePEM(path, blockType string, der []byte, mode os.FileMode) error {
	block := pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
	return os.WriteFile(path, block, mode)
}

func randomSerial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return big.NewInt(time.Now().UnixNano())
	}
	return n
}

func pkiPaths(dir string) (caCert, caKey, serverCert, serverKey string) {
	return filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key"),
		filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
}

// ensurePKI writes a CA and a server certificate once per tunnel directory.
func ensurePKI(dir string) error {
	caCertPath, caKeyPath, serverCertPath, serverKeyPath := pkiPaths(dir)
	if fileExists(caCertPath) && fileExists(caKeyPath) && fileExists(serverCertPath) && fileExists(serverKeyPath) {
		return nil
	}
	return generatePKI(dir, defaultPKIIdentity, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)})
}

func generatePKI(dir, identity string, dnsNames []string, ipAddresses []net.IP) error {
	caCertPath, caKeyPath, serverCertPath, serverKeyPath := pkiPaths(dir)
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	caTpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "3x-ui VPN CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serverTpl := &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: identity},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ipAddresses,
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTpl, caCert, &serverKey.PublicKey, caKey)
	if err != nil {
		return err
	}
	caKeyDER, err := x509.MarshalECPrivateKey(caKey)
	if err != nil {
		return err
	}
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return err
	}
	if err := writePEM(caCertPath, "CERTIFICATE", caDER, 0o644); err != nil {
		return err
	}
	if err := writePEM(caKeyPath, "EC PRIVATE KEY", caKeyDER, 0o600); err != nil {
		return err
	}
	if err := writePEM(serverCertPath, "CERTIFICATE", serverDER, 0o644); err != nil {
		return err
	}
	return writePEM(serverKeyPath, "EC PRIVATE KEY", serverKeyDER, 0o600)
}

// ensureStaticKey writes OpenVPN's 2048-bit tls-crypt key once.
func ensureStaticKey(path string) error {
	if fileExists(path) {
		return nil
	}
	buf := make([]byte, 256)
	if _, err := rand.Read(buf); err != nil {
		return err
	}
	hexKey := hex.EncodeToString(buf)
	lines := make([]string, 0, len(hexKey)/32)
	for i := 0; i < len(hexKey); i += 32 {
		lines = append(lines, hexKey[i:i+32])
	}
	content := "#\n# 2048 bit OpenVPN static key\n#\n-----BEGIN OpenVPN Static key V1-----\n" +
		strings.Join(lines, "\n") + "\n-----END OpenVPN Static key V1-----\n"
	return os.WriteFile(path, []byte(content), 0o600)
}
