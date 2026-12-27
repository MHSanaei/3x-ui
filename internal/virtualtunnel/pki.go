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

	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

func readExistingFile(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return string(data), true, nil
}

// ensurePKI writes a CA and server certificate, reconciling files with the stored copy.
func ensurePKI(dir string, inboundID int) error {
	caCertPath, caKeyPath, serverCertPath, serverKeyPath := pkiPaths(dir)
	staticKeyPath := filepath.Join(dir, "ta.key")
	allExist := true
	for _, path := range []string{caCertPath, caKeyPath, serverCertPath, serverKeyPath} {
		_, exists, err := readExistingFile(path)
		if err != nil {
			return err
		}
		if !exists {
			allExist = false
		}
	}
	if allExist {
		return storePKIFromFiles(inboundID, caCertPath, caKeyPath, serverCertPath, serverKeyPath, staticKeyPath)
	}
	stored, err := loadStoredPKI(inboundID)
	if err != nil {
		return err
	}
	if stored != nil && stored.CACert != "" && stored.CAKey != "" && stored.ServerCert != "" && stored.ServerKey != "" {
		if err := writeFile(caCertPath, stored.CACert, 0o644); err != nil {
			return err
		}
		if err := writeFile(caKeyPath, stored.CAKey, 0o600); err != nil {
			return err
		}
		if err := writeFile(serverCertPath, stored.ServerCert, 0o644); err != nil {
			return err
		}
		if err := writeFile(serverKeyPath, stored.ServerKey, 0o600); err != nil {
			return err
		}
		if stored.TLSCryptKey != "" {
			if _, exists, err := readExistingFile(staticKeyPath); err != nil {
				return err
			} else if !exists {
				if err := writeFile(staticKeyPath, stored.TLSCryptKey, 0o600); err != nil {
					return err
				}
			}
		}
		return storePKIFromFiles(inboundID, caCertPath, caKeyPath, serverCertPath, serverKeyPath, staticKeyPath)
	}
	if err := generatePKI(dir, defaultPKIIdentity, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)}); err != nil {
		return err
	}
	return storePKIFromFiles(inboundID, caCertPath, caKeyPath, serverCertPath, serverKeyPath, staticKeyPath)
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

func generateStaticKeyContent() (string, error) {
	buf := make([]byte, 256)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	hexKey := hex.EncodeToString(buf)
	lines := make([]string, 0, len(hexKey)/32)
	for i := 0; i < len(hexKey); i += 32 {
		lines = append(lines, hexKey[i:i+32])
	}
	return "#\n# 2048 bit OpenVPN static key\n#\n-----BEGIN OpenVPN Static key V1-----\n" +
		strings.Join(lines, "\n") + "\n-----END OpenVPN Static key V1-----\n", nil
}

// ensureStaticKey writes OpenVPN's 2048-bit tls-crypt key, reconciling it with the stored copy.
func ensureStaticKey(path string, inboundID int) error {
	content, exists, err := readExistingFile(path)
	if err != nil {
		return err
	}
	if exists {
		return storeStaticKey(inboundID, content)
	}
	stored, err := loadStoredPKI(inboundID)
	if err != nil {
		return err
	}
	if stored != nil && stored.TLSCryptKey != "" {
		return writeFile(path, stored.TLSCryptKey, 0o600)
	}
	content, err = generateStaticKeyContent()
	if err != nil {
		return err
	}
	if err := writeFile(path, content, 0o600); err != nil {
		return err
	}
	return storeStaticKey(inboundID, content)
}

func loadStoredPKI(inboundID int) (*model.VirtualTunnelPKI, error) {
	if inboundID <= 0 || database.GetDB() == nil {
		return nil, nil
	}
	var row model.VirtualTunnelPKI
	err := database.GetDB().Where("inbound_id = ?", inboundID).First(&row).Error
	if err != nil {
		if database.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func upsertStoredPKI(row *model.VirtualTunnelPKI) error {
	if row == nil || row.InboundId <= 0 || database.GetDB() == nil {
		return nil
	}
	return database.GetDB().Clauses(clause.OnConflict{UpdateAll: true}).Create(row).Error
}

func storePKIFromFiles(inboundID int, caCertPath, caKeyPath, serverCertPath, serverKeyPath, staticKeyPath string) error {
	if inboundID <= 0 || database.GetDB() == nil {
		return nil
	}
	row := &model.VirtualTunnelPKI{InboundId: inboundID}
	for path, dst := range map[string]*string{
		caCertPath:     &row.CACert,
		caKeyPath:      &row.CAKey,
		serverCertPath: &row.ServerCert,
		serverKeyPath:  &row.ServerKey,
	} {
		content, exists, err := readExistingFile(path)
		if err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("PKI file %s is missing", path)
		}
		*dst = content
	}
	existing, err := loadStoredPKI(inboundID)
	if err != nil {
		return err
	}
	if staticKey, exists, err := readExistingFile(staticKeyPath); err != nil {
		return err
	} else if exists {
		row.TLSCryptKey = staticKey
	} else if existing != nil {
		row.TLSCryptKey = existing.TLSCryptKey
	}
	return upsertStoredPKI(row)
}

func storeStaticKey(inboundID int, content string) error {
	if inboundID <= 0 || database.GetDB() == nil {
		return nil
	}
	stored, err := loadStoredPKI(inboundID)
	if err != nil {
		return err
	}
	if stored == nil {
		stored = &model.VirtualTunnelPKI{InboundId: inboundID}
	}
	stored.TLSCryptKey = content
	return upsertStoredPKI(stored)
}

// DeleteStoredPKI removes the persisted PKI for an inbound that is being deleted.
func DeleteStoredPKI(inboundID int) error {
	if inboundID <= 0 || database.GetDB() == nil {
		return nil
	}
	return database.GetDB().Where("inbound_id = ?", inboundID).Delete(&model.VirtualTunnelPKI{}).Error
}
