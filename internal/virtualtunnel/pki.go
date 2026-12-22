package virtualtunnel

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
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

// ensureIKEv2PKI reuses the CA but re-signs the server certificate whenever its
// CN/SAN does not cover the identity clients are told to validate.
func ensureIKEv2PKI(dir, identity string) error {
	caCertPath, caKeyPath, serverCertPath, serverKeyPath := pkiPaths(dir)
	dnsNames, ipAddresses := identitySANs(identity)
	dnsNames = append([]string{"localhost"}, dnsNames...)
	ipAddresses = append([]net.IP{net.IPv4(127, 0, 0, 1)}, ipAddresses...)
	if fileExists(caCertPath) && fileExists(caKeyPath) && fileExists(serverCertPath) && fileExists(serverKeyPath) && certificateCoversIdentity(serverCertPath, identity) {
		return nil
	}
	if !fileExists(caCertPath) || !fileExists(caKeyPath) {
		return generatePKI(dir, identity, dnsNames, ipAddresses)
	}
	return regenerateServerCertificate(dir, identity, dnsNames, ipAddresses)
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

func regenerateServerCertificate(dir, identity string, dnsNames []string, ipAddresses []net.IP) error {
	caCertPath, caKeyPath, serverCertPath, serverKeyPath := pkiPaths(dir)
	caCert, err := readCertificate(caCertPath)
	if err != nil {
		return err
	}
	caKeyPEM, err := os.ReadFile(caKeyPath)
	if err != nil {
		return err
	}
	block, _ := pem.Decode(caKeyPEM)
	if block == nil {
		return fmt.Errorf("no PEM private key in %s", caKeyPath)
	}
	caKey, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return err
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	now := time.Now()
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
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return err
	}
	if err := writePEM(serverCertPath, "CERTIFICATE", serverDER, 0o644); err != nil {
		return err
	}
	return writePEM(serverKeyPath, "EC PRIVATE KEY", serverKeyDER, 0o600)
}

func identitySANs(identity string) ([]string, []net.IP) {
	if ip := net.ParseIP(identity); ip != nil {
		return nil, []net.IP{ip}
	}
	return []string{identity}, nil
}

func readCertificate(path string) (*x509.Certificate, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("no PEM certificate in %s", path)
	}
	return x509.ParseCertificate(block.Bytes)
}

func certificateCoversIdentity(path, identity string) bool {
	identity = strings.TrimSpace(identity)
	if identity == "" {
		return false
	}
	cert, err := readCertificate(path)
	if err != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(cert.Subject.CommonName), identity) {
		return true
	}
	if ip := net.ParseIP(identity); ip != nil {
		for _, candidate := range cert.IPAddresses {
			if candidate.Equal(ip) {
				return true
			}
		}
		return false
	}
	for _, name := range cert.DNSNames {
		if strings.EqualFold(name, identity) {
			return true
		}
	}
	return false
}

func serverCertificateIdentity(dir string) string {
	cert, err := readCertificate(filepath.Join(dir, "server.crt"))
	if err != nil {
		return ""
	}
	if cn := strings.TrimSpace(cert.Subject.CommonName); cn != "" {
		return cn
	}
	if len(cert.DNSNames) > 0 {
		return cert.DNSNames[0]
	}
	if len(cert.IPAddresses) > 0 {
		return cert.IPAddresses[0].String()
	}
	return ""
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
