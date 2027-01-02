// Package rifttest provides test-only decoders for RIFT1 envelopes and RSK1 keys.
package rifttest

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"

	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
)

const (
	maxDecompressedBytes = 8 * 1024 * 1024
	rskEnvelopeKeySeed   = "rift-sub-key-envelope-v1-public-key"
)

var envelopeMagic = [5]byte{'R', 'I', 'F', 'T', '1'}

// OpenEnvelope decrypts and optionally verifies a RIFT1 sealed binary envelope.
func OpenEnvelope(env []byte, clientPriv *ecdh.PrivateKey, clientNonce []byte, clientTS string, verifyPub ed25519.PublicKey) ([]byte, byte, bool, error) {
	if len(env) < rift.HeaderSize+chacha20poly1305.Overhead {
		return nil, 0, false, errors.New("rift: envelope too short")
	}
	if !bytes.Equal(env[0:5], envelopeMagic[:]) {
		return nil, 0, false, errors.New("rift: invalid magic")
	}
	if env[5] != rift.EnvelopeVersion {
		return nil, 0, false, fmt.Errorf("rift: unsupported version %d", env[5])
	}
	header := env[:rift.HeaderSize]
	flags := env[6]
	serverPubBytes := env[7:39]
	nonce := env[39:63]
	ciphertext := env[rift.HeaderSize:]

	verified := false
	if flags&rift.FlagHasEd25519Sig != 0 {
		if len(ciphertext) < chacha20poly1305.Overhead+rift.Ed25519SigLen {
			return nil, 0, false, errors.New("rift: signed envelope truncated")
		}
		sigOffset := len(env) - rift.Ed25519SigLen
		sig := env[sigOffset:]
		signedMsg := env[:sigOffset]
		ciphertext = env[rift.HeaderSize:sigOffset]
		if len(verifyPub) == ed25519.PublicKeySize {
			if !ed25519.Verify(verifyPub, signedMsg, sig) {
				return nil, 0, false, errors.New("rift: ed25519 signature verification failed")
			}
			verified = true
		}
	} else if len(verifyPub) == ed25519.PublicKeySize {
		return nil, 0, false, errors.New("rift: signature required but missing")
	}

	serverPub, err := ecdh.X25519().NewPublicKey(serverPubBytes)
	if err != nil {
		return nil, 0, false, err
	}
	shared, err := clientPriv.ECDH(serverPub)
	if err != nil {
		return nil, 0, false, err
	}

	salt := make([]byte, 0, 8+len(clientNonce)+len(clientTS))
	salt = binary.BigEndian.AppendUint32(salt, uint32(len(clientNonce)))
	salt = append(salt, clientNonce...)
	salt = binary.BigEndian.AppendUint32(salt, uint32(len(clientTS)))
	salt = append(salt, []byte(clientTS)...)
	aeadKey := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(hkdf.New(sha256.New, shared, salt, []byte(rift.HKDFInfo)), aeadKey); err != nil {
		return nil, 0, false, err
	}

	aead, err := chacha20poly1305.NewX(aeadKey)
	if err != nil {
		return nil, 0, false, err
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext, header)
	if err != nil {
		return nil, 0, false, err
	}
	if flags&rift.FlagZstd != 0 {
		dec, err := zstd.NewReader(bytes.NewReader(plaintext), zstd.WithDecoderMaxMemory(maxDecompressedBytes))
		if err != nil {
			return nil, 0, false, err
		}
		decompressed, derr := io.ReadAll(io.LimitReader(dec, maxDecompressedBytes+1))
		dec.Close()
		if derr != nil {
			return nil, 0, false, derr
		}
		plaintext = decompressed
	}
	return plaintext, flags, verified, nil
}

// OpenSealedPayload decrypts a RIFT1 envelope and unmarshals its SealedPayload, failing t on error.
func OpenSealedPayload(t *testing.T, env []byte, clientPriv *ecdh.PrivateKey, clientNonce []byte, clientTS string, verifyPub ed25519.PublicKey) rift.SealedPayload {
	t.Helper()
	plain, _, _, err := OpenEnvelope(env, clientPriv, clientNonce, clientTS, verifyPub)
	if err != nil {
		t.Fatalf("OpenEnvelope failed: %v", err)
	}
	var out rift.SealedPayload
	if err := json.Unmarshal(plain, &out); err != nil {
		t.Fatalf("unmarshal SealedPayload: %v", err)
	}
	return out
}

// DecodeRSK1 decrypts and parses an RSK1-... key or rift://key/RSK1-... deeplink.
func DecodeRSK1(raw string) (*rift.RSKPayload, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), rift.RSKDeepLinkPrefix) {
		s = s[len(rift.RSKDeepLinkPrefix):]
	}
	if !strings.HasPrefix(s, rift.RSKPrefix) {
		return nil, errors.New("rift: missing RSK1- prefix")
	}
	b, err := base64.RawURLEncoding.DecodeString(s[len(rift.RSKPrefix):])
	if err != nil {
		return nil, fmt.Errorf("rift: invalid RSK1 base64: %w", err)
	}
	if len(b) < 2+rift.RSKNonceLen+chacha20poly1305.Overhead {
		return nil, errors.New("rift: RSK1 payload too short")
	}
	if b[0] != rift.RSKEnvelopeVer || b[1] != rift.RSKEnvelopeSuite {
		return nil, errors.New("rift: unsupported RSK1 version/suite")
	}
	aad := b[:2]
	nonce := b[2 : 2+rift.RSKNonceLen]
	ct := b[2+rift.RSKNonceLen:]

	key := sha256.Sum256([]byte(rskEnvelopeKeySeed))
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return nil, err
	}
	pt, err := aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, errors.New("rift: RSK1 decryption failed")
	}

	r := bytes.NewReader(pt)
	ver, err := r.ReadByte()
	if err != nil || ver != rift.RSKPayloadVer {
		return nil, errors.New("rift: invalid RSK1 payload version")
	}
	flags, err := r.ReadByte()
	if err != nil {
		return nil, errors.New("rift: truncated RSK1 flags")
	}
	nEp, err := binary.ReadUvarint(r)
	if err != nil || nEp == 0 || nEp > rift.MaxRSKEndpoints {
		return nil, errors.New("rift: invalid RSK1 endpoint count")
	}
	out := &rift.RSKPayload{
		HideConfig:  flags&rift.RSKFlagHideConfig != 0,
		HideOrigin:  flags&rift.RSKFlagHideOrigin != 0,
		RequireSeal: flags&rift.RSKFlagRequireSealed != 0,
		Endpoints:   make([]string, 0, nEp),
	}
	for i := uint64(0); i < nEp; i++ {
		ln, err := binary.ReadUvarint(r)
		if err != nil || ln == 0 || ln > 2048 {
			return nil, errors.New("rift: invalid RSK1 endpoint length")
		}
		epBuf := make([]byte, ln)
		if _, err := io.ReadFull(r, epBuf); err != nil {
			return nil, errors.New("rift: truncated RSK1 endpoint")
		}
		ep := string(epBuf)
		if !strings.Contains(ep, "://") {
			ep = "https://" + ep
		}
		out.Endpoints = append(out.Endpoints, ep)
	}
	if flags&rift.RSKFlagHasAuthSecret != 0 {
		out.AuthSecret = make([]byte, rift.RSKAuthSecretLen)
		if _, err := io.ReadFull(r, out.AuthSecret); err != nil {
			return nil, errors.New("rift: truncated RSK1 authSecret")
		}
	}
	if flags&rift.RSKFlagHasServerPubKey != 0 {
		out.ServerPubKey = make([]byte, ed25519.PublicKeySize)
		if _, err := io.ReadFull(r, out.ServerPubKey); err != nil {
			return nil, errors.New("rift: truncated RSK1 serverPubKey")
		}
	}
	hintLen, err := binary.ReadUvarint(r)
	if err != nil || hintLen > rift.MaxRSKHintBytes {
		return nil, errors.New("rift: invalid RSK1 hint length")
	}
	if hintLen > 0 {
		hBuf := make([]byte, hintLen)
		if _, err := io.ReadFull(r, hBuf); err != nil {
			return nil, errors.New("rift: truncated RSK1 hint")
		}
		out.Hint = string(hBuf)
	}
	return out, nil
}
