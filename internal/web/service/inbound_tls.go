package service

import (
	"cmp"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func validateEnabledInboundTLS(inbound *model.Inbound) error {
	if !inbound.Enable {
		return nil
	}
	if err := validateInboundTLSCertificates(inbound.StreamSettings, inbound.NodeID == nil); err != nil {
		return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundTLSInvalid)
	}
	return nil
}

// validateInboundTLSCertificates checks effective TLS credentials. Only the host
// can resolve file paths and validate the resulting pair.
func validateInboundTLSCertificates(streamSettings string, hosting bool) error {
	if strings.TrimSpace(streamSettings) == "" {
		return nil
	}
	var stream struct {
		Security    string          `json:"security"`
		TLSSettings json.RawMessage `json:"tlsSettings"`
	}
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return common.NewError("Invalid inbound stream settings")
	}
	if !strings.EqualFold(stream.Security, "tls") {
		return nil
	}
	var settings struct {
		Certificates []struct {
			CertificateFile string   `json:"certificateFile"`
			KeyFile         string   `json:"keyFile"`
			Certificate     []string `json:"certificate"`
			Key             []string `json:"key"`
			Usage           string   `json:"usage"`
			// Only decoded, so that a value the core cannot read is refused here.
			OcspStapling   uint64 `json:"ocspStapling"`
			OneTimeLoading bool   `json:"oneTimeLoading"`
			BuildChain     bool   `json:"buildChain"`
		} `json:"certificates"`
	}
	if len(stream.TLSSettings) > 0 {
		if err := json.Unmarshal(stream.TLSSettings, &settings); err != nil {
			return common.NewError("Invalid inbound TLS settings")
		}
	}
	hasServerCertificate := false
	for i, cert := range settings.Certificates {
		// Match Xray's file-over-inline precedence for each credential.
		certificate := strings.Join(cert.Certificate, "\n")
		if strings.TrimSpace(cmp.Or(cert.CertificateFile, certificate)) == "" {
			return common.NewErrorf("TLS certificate %d is missing. Configure a certificate file path or certificate content before saving the inbound.", i+1)
		}
		verify := strings.EqualFold(cert.Usage, "verify")
		key := strings.Join(cert.Key, "\n")
		if !verify && strings.TrimSpace(cmp.Or(cert.KeyFile, key)) == "" {
			return common.NewErrorf("TLS certificate %d is missing its private key. Configure a private key file path or private key content before saving the inbound.", i+1)
		}
		hasServerCertificate = hasServerCertificate || !verify

		certPEM, err := readInboundTLSCredential(i+1, "certificate", cert.CertificateFile, certificate, hosting)
		if err != nil {
			return err
		}
		if hosting && !x509.NewCertPool().AppendCertsFromPEM(certPEM) {
			return fmt.Errorf("TLS certificate %d certificate has invalid PEM", i+1)
		}
		keyPEM, err := readInboundTLSCredential(i+1, "key", cert.KeyFile, key, hosting)
		if err != nil {
			return err
		}
		if hosting && !verify {
			if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
				return fmt.Errorf("TLS certificate %d private key is invalid or does not match the certificate", i+1)
			}
		}
	}
	if !hasServerCertificate {
		return common.NewError("TLS requires a server certificate and private key. Configure an encipherment or issue certificate before saving the inbound.")
	}
	return nil
}

func readInboundTLSCredential(index int, field, path, inline string, hosting bool) ([]byte, error) {
	content, err := xray.BoundedInboundTLSContent(inline)
	if err != nil {
		return nil, fmt.Errorf("TLS certificate %d %s: %w", index, field, err)
	}
	if path == "" || !hosting {
		return content, nil
	}
	content, err = xray.ReadInboundTLSFile(path)
	if err != nil {
		return nil, fmt.Errorf("TLS certificate %d %sFile: %w", index, field, err)
	}
	return content, nil
}
