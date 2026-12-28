package xray

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"strings"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

type inboundTLSFilePaths struct {
	cert, key string
	oneTime   bool
}

// snapshotInboundTLSFiles replaces file inputs on the temporary builder with the
// exact verified bytes. The published request restores paths for core-side renewal.
func snapshotInboundTLSFiles(stream *conf.StreamConfig) ([]inboundTLSFilePaths, error) {
	if stream == nil || !strings.EqualFold(stream.Security, "tls") || stream.TLSSettings == nil {
		return nil, nil
	}
	var paths []inboundTLSFilePaths
	for i, cert := range stream.TLSSettings.Certs {
		if cert == nil {
			return nil, fmt.Errorf("inbound TLS certificate %d is empty", i+1)
		}
		certPath, certificate, err := snapshotInboundTLSCredential(cert.CertFile, cert.CertStr)
		if err != nil {
			return nil, fmt.Errorf("inbound TLS certificate %d: %w", i+1, err)
		}
		keyPath, key, err := snapshotInboundTLSCredential(cert.KeyFile, cert.KeyStr)
		if err != nil {
			return nil, fmt.Errorf("inbound TLS private key %d: %w", i+1, err)
		}
		if !x509.NewCertPool().AppendCertsFromPEM(certificate) {
			return nil, fmt.Errorf("inbound TLS certificate %d has invalid PEM", i+1)
		}
		if !strings.EqualFold(cert.Usage, "verify") {
			if _, err := tls.X509KeyPair(certificate, key); err != nil {
				return nil, fmt.Errorf("inbound TLS private key %d is invalid or does not match", i+1)
			}
		}
		paths = append(paths, inboundTLSFilePaths{cert: certPath, key: keyPath, oneTime: cert.OneTimeLoading})
		if certPath != "" {
			cert.CertFile, cert.CertStr = "", []string{string(certificate)}
		}
		if keyPath != "" {
			cert.KeyFile, cert.KeyStr = "", []string{string(key)}
		}
	}
	return paths, nil
}

func snapshotInboundTLSCredential(path string, inline []string) (string, []byte, error) {
	if path == "" {
		content, err := BoundedInboundTLSContent(strings.Join(inline, "\n"))
		return "", content, err
	}
	resolved, err := inboundTLSFilePath(path)
	if err != nil {
		return "", nil, errors.New("file path cannot be resolved on this host")
	}
	content, err := readInboundTLSFile(resolved)
	return resolved, content, err
}

func restoreInboundTLSPaths(inbound *core.InboundHandlerConfig, paths []inboundTLSFilePaths) error {
	if len(paths) == 0 {
		return nil
	}
	message, err := inbound.ReceiverSettings.GetInstance()
	if err != nil {
		return err
	}
	receiver, ok := message.(*proxyman.ReceiverConfig)
	if !ok || receiver.StreamSettings == nil {
		return errors.New("could not find the built inbound TLS receiver")
	}
	for i, settings := range receiver.StreamSettings.SecuritySettings {
		message, err := settings.GetInstance()
		if err != nil {
			return err
		}
		config, ok := message.(*xtls.Config)
		if !ok || len(config.Certificate) != len(paths) {
			continue
		}
		for j, path := range paths {
			if path.cert != "" || path.key != "" {
				cert := config.Certificate[j]
				cert.CertificatePath, cert.KeyPath, cert.OneTimeLoading = path.cert, path.key, path.oneTime
			}
		}
		receiver.StreamSettings.SecuritySettings[i] = serial.ToTypedMessage(config)
		inbound.ReceiverSettings = serial.ToTypedMessage(receiver)
		return nil
	}
	return errors.New("could not restore the built inbound TLS paths")
}
