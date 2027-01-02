package rift

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

// RIFT1 sealed subscription constants — must match Rift core/sealed/sealed.go byte-for-byte.
const (
	ContentTypeSealed = "application/vnd.rift.sealed"

	EnvelopeVersion       byte = 1
	FlagZstd              byte = 1 << 0
	FlagHideConfig        byte = 1 << 1
	FlagHasEd25519Sig     byte = 1 << 2
	ServerPubLen               = 32
	NonceLen                   = 24
	ExpiresLen                 = 8
	Ed25519SigLen              = ed25519.SignatureSize
	HeaderSize                 = 5 + 1 + 1 + ServerPubLen + NonceLen + ExpiresLen // 71 bytes
	MaxSealedPayloadBytes      = 8 * 1024 * 1024
	MaxSessionSkew             = 5 * time.Minute

	HKDFInfo           = "rift-sealed-sub-v1"
	ClientProofContext = "rift-client-proof-v1-public-domain-sep"

	HeaderProtocol  = "X-Rift-Protocol"
	HeaderPub       = "X-Rift-Pub"
	HeaderTS        = "X-Rift-TS"
	HeaderNonce     = "X-Rift-Nonce"
	HeaderClientSig = "X-Rift-Client-Sig"
	HeaderKeyAuth   = "X-Rift-Key-Auth"
)

var (
	envelopeMagic = [5]byte{'R', 'I', 'F', 'T', '1'}
	// Fixed non-zero Curve25519 scalar used to reject low-order client public keys early.
	x25519ProbePrivKey = mustInitX25519ProbeKey()
)

func mustInitX25519ProbeKey() *ecdh.PrivateKey {
	raw := [32]byte{
		0x48, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09,
		0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09,
		0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09,
		0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x09, 0x49,
	}
	k, err := ecdh.X25519().NewPrivateKey(raw[:])
	if err != nil {
		panic(err)
	}
	return k
}

// RSK1 compact subscription key constants — must match Rift core/rsk/rsk.go byte-for-byte.
const (
	RSKPrefix              = "RSK1-"
	RSKDeepLinkPrefix      = "rift://key/"
	RSKEnvelopeVer    byte = 1
	RSKEnvelopeSuite  byte = 1
	RSKPayloadVer     byte = 1

	RSKFlagHideConfig      byte = 1 << 0
	RSKFlagHideOrigin      byte = 1 << 1
	RSKFlagRequireSealed   byte = 1 << 2
	RSKFlagHasAuthSecret   byte = 1 << 3
	RSKFlagHasServerPubKey byte = 1 << 4

	RSKAuthSecretLen = 16
	RSKNonceLen      = 24
)

// ClientSession represents the headers sent by a Rift client requesting a sealed response.
type ClientSession struct {
	ClientPub []byte
	PubB64    string
	TS        string
	Nonce     []byte
	NonceB64  string
	Device    string
	ClientSig string
	KeyAuth   string
}

// SealOptions configures RIFT1 envelope sealing.
type SealOptions struct {
	HideConfig  bool
	Compress    bool
	TTL         time.Duration
	Now         time.Time
	SignPrivKey ed25519.PrivateKey
}

// GenerateEd25519Keypair generates a new Ed25519 keypair encoded in raw base64url.
func GenerateEd25519Keypair() (pubB64, privB64 string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("rift: generate ed25519 keypair: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(priv), nil
}

// GenerateAuthSecret generates a 16-byte random auth secret encoded in raw base64url.
func GenerateAuthSecret() (string, error) {
	buf := make([]byte, RSKAuthSecretLen)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("rift: generate auth secret: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// DecodeBase64Flexible decodes raw/standard/URL base64.
func DecodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		if out, err := enc.DecodeString(s); err == nil {
			return out, nil
		}
	}
	return nil, errors.New("invalid base64")
}

// VerifyClientSession validates the Rift sealed request headers, timestamp skew (±5m),
// X25519 public key, and client proof HMAC.
func VerifyClientSession(pubB64, ts, nonceB64, clientSig, path string, now time.Time) (*ClientSession, error) {
	pubB64 = strings.TrimSpace(pubB64)
	ts = strings.TrimSpace(ts)
	nonceB64 = strings.TrimSpace(nonceB64)
	clientSig = strings.TrimSpace(clientSig)
	if pubB64 == "" || ts == "" || nonceB64 == "" || clientSig == "" {
		return nil, errors.New("rift: missing required sealed headers")
	}

	tsUnix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return nil, errors.New("rift: invalid X-Rift-TS")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	diff := now.Unix() - tsUnix
	if diff < 0 {
		diff = -diff
	}
	if diff > int64(MaxSessionSkew/time.Second) {
		return nil, errors.New("rift: request timestamp outside 5m window")
	}

	pubBytes, err := DecodeBase64Flexible(pubB64)
	if err != nil || len(pubBytes) != ServerPubLen {
		return nil, errors.New("rift: invalid X-Rift-Pub")
	}
	clientPub, err := ecdh.X25519().NewPublicKey(pubBytes)
	if err != nil {
		return nil, errors.New("rift: invalid X25519 public key")
	}
	if _, err := x25519ProbePrivKey.ECDH(clientPub); err != nil {
		return nil, errors.New("rift: low-order X25519 public key")
	}

	nonceBytes, err := DecodeBase64Flexible(nonceB64)
	if err != nil || len(nonceBytes) < 12 || len(nonceBytes) > 64 {
		return nil, errors.New("rift: invalid X-Rift-Nonce")
	}

	mac := hmac.New(sha256.New, []byte(ClientProofContext))
	mac.Write([]byte("1|" + pubB64 + "|" + ts + "|" + nonceB64 + "|" + path))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(clientSig)) {
		return nil, errors.New("rift: invalid X-Rift-Client-Sig")
	}

	return &ClientSession{
		ClientPub: pubBytes,
		PubB64:    pubB64,
		TS:        ts,
		Nonce:     nonceBytes,
		NonceB64:  nonceB64,
		ClientSig: clientSig,
	}, nil
}

// ComputeKeyAuth computes the X-Rift-Key-Auth HMAC matching Rift's core/rsk/rsk.go.
func ComputeKeyAuth(authSecret []byte, ts, nonceB64, reqPath string) string {
	mac := hmac.New(sha256.New, authSecret)
	mac.Write([]byte("rsk1|" + ts + "|" + nonceB64 + "|" + reqPath))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyKeyAuth verifies X-Rift-Key-Auth in constant time.
func VerifyKeyAuth(authSecret []byte, ts, nonceB64, reqPath, headerVal string) bool {
	if len(authSecret) != RSKAuthSecretLen {
		return false
	}
	expected := ComputeKeyAuth(authSecret, strings.TrimSpace(ts), strings.TrimSpace(nonceB64), reqPath)
	return hmac.Equal([]byte(expected), []byte(strings.TrimSpace(headerVal)))
}

// SealPayload seals plaintext JSON bytes into a binary RIFT1 envelope matching Rift's core/sealed/sealed.go.
func SealPayload(clientPubBytes, clientNonce []byte, clientTS string, payloadJSON []byte, opts SealOptions) ([]byte, error) {
	if len(clientPubBytes) != ServerPubLen {
		return nil, errors.New("rift: invalid client public key length")
	}
	clientPub, err := ecdh.X25519().NewPublicKey(clientPubBytes)
	if err != nil {
		return nil, fmt.Errorf("rift: invalid client public key: %w", err)
	}
	serverPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("rift: generate server ephemeral key: %w", err)
	}
	shared, err := serverPriv.ECDH(clientPub)
	if err != nil {
		return nil, fmt.Errorf("rift: ecdh failed: %w", err)
	}
	aeadKey, err := deriveSealedAEADKey(shared, clientNonce, clientTS)
	if err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(aeadKey)
	if err != nil {
		return nil, fmt.Errorf("rift: init aead: %w", err)
	}

	var flags byte
	body := payloadJSON
	if opts.Compress {
		enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		if err != nil {
			return nil, fmt.Errorf("rift: init zstd encoder: %w", err)
		}
		body = enc.EncodeAll(payloadJSON, nil)
		enc.Close()
		flags |= FlagZstd
	}
	if opts.HideConfig {
		flags |= FlagHideConfig
	}
	if len(opts.SignPrivKey) == ed25519.PrivateKeySize {
		flags |= FlagHasEd25519Sig
	}

	nonce := make([]byte, NonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("rift: generate nonce: %w", err)
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	expiresAt := now.Add(ttl).Unix()

	header := make([]byte, HeaderSize)
	copy(header[0:5], envelopeMagic[:])
	header[5] = EnvelopeVersion
	header[6] = flags
	copy(header[7:39], serverPriv.PublicKey().Bytes())
	copy(header[39:63], nonce)
	binary.BigEndian.PutUint64(header[63:71], uint64(expiresAt))

	ciphertext := aead.Seal(nil, nonce, body, header)

	outLen := HeaderSize + len(ciphertext)
	if flags&FlagHasEd25519Sig != 0 {
		outLen += Ed25519SigLen
	}
	out := make([]byte, 0, outLen)
	out = append(out, header...)
	out = append(out, ciphertext...)
	if flags&FlagHasEd25519Sig != 0 {
		sig := ed25519.Sign(opts.SignPrivKey, out)
		out = append(out, sig...)
	}
	return out, nil
}

func deriveSealedAEADKey(shared, clientNonce []byte, clientTS string) ([]byte, error) {
	// Length-prefix clientNonce and clientTS so boundary shifts cannot collide in HKDF salt.
	salt := make([]byte, 0, 8+len(clientNonce)+len(clientTS))
	salt = binary.BigEndian.AppendUint32(salt, uint32(len(clientNonce)))
	salt = append(salt, clientNonce...)
	salt = binary.BigEndian.AppendUint32(salt, uint32(len(clientTS)))
	salt = append(salt, []byte(clientTS)...)
	r := hkdf.New(sha256.New, shared, salt, []byte(HKDFInfo))
	key := make([]byte, chacha20poly1305.KeySize)
	if _, err := io.ReadFull(r, key); err != nil {
		return nil, fmt.Errorf("rift: hkdf derive key: %w", err)
	}
	return key, nil
}

// RSKPayload is the decoded contents of a compact RSK1-... key.
type RSKPayload struct {
	Endpoints    []string
	HideConfig   bool
	HideOrigin   bool
	RequireSeal  bool
	AuthSecret   []byte
	ServerPubKey []byte
	Hint         string
}

// deriveRSKEnvelopeKey matches Rift's core/rsk/rsk.go deriveEnvelopeKey() byte-for-byte.
func deriveRSKEnvelopeKey() [32]byte {
	const mask byte = 0x5A
	p1 := []byte{0x28, 0x33, 0x3C, 0x2E, 0x77, 0x29, 0x2F, 0x38, 0x77}
	p2 := []byte{0x31, 0x3F, 0x23, 0x77, 0x3F, 0x34, 0x2C, 0x3F, 0x36}
	p3 := []byte{0x35, 0x2A, 0x3F, 0x77, 0x2C, 0x6B, 0x77, 0x2A, 0x2F}
	p4 := []byte{0x38, 0x36, 0x33, 0x39, 0x77, 0x31, 0x3F, 0x23}
	buf := make([]byte, 0, len(p1)+len(p2)+len(p3)+len(p4))
	for _, seg := range [][]byte{p1, p2, p3, p4} {
		for _, b := range seg {
			buf = append(buf, b^mask)
		}
	}
	return sha256.Sum256(buf)
}

// EncodeRSK1 encodes an RSKPayload into a "RSK1-..." string.
func EncodeRSK1(p RSKPayload) (string, error) {
	if len(p.Endpoints) == 0 || len(p.Endpoints) > MaxRSKEndpoints {
		return "", fmt.Errorf("rift: RSK1 requires 1..%d endpoints", MaxRSKEndpoints)
	}
	if len(p.AuthSecret) != 0 && len(p.AuthSecret) != RSKAuthSecretLen {
		return "", fmt.Errorf("rift: RSK1 authSecret must be %d bytes", RSKAuthSecretLen)
	}
	if len(p.ServerPubKey) != 0 && len(p.ServerPubKey) != ed25519.PublicKeySize {
		return "", fmt.Errorf("rift: RSK1 serverPubKey must be %d bytes", ed25519.PublicKeySize)
	}
	hint := strings.TrimSpace(p.Hint)
	if len(hint) > MaxRSKHintBytes {
		return "", fmt.Errorf("rift: RSK1 hint exceeds %d bytes", MaxRSKHintBytes)
	}

	var flags byte
	if p.HideConfig {
		flags |= RSKFlagHideConfig
	}
	if p.HideOrigin {
		flags |= RSKFlagHideOrigin
	}
	if p.RequireSeal {
		flags |= RSKFlagRequireSealed
	}
	if len(p.AuthSecret) == RSKAuthSecretLen {
		flags |= RSKFlagHasAuthSecret
	}
	if len(p.ServerPubKey) == ed25519.PublicKeySize {
		flags |= RSKFlagHasServerPubKey
	}

	var buf bytes.Buffer
	buf.WriteByte(RSKPayloadVer)
	buf.WriteByte(flags)
	writeUvarint(&buf, uint64(len(p.Endpoints)))
	for _, ep := range p.Endpoints {
		ep = strings.TrimSpace(ep)
		if ep == "" {
			return "", errors.New("rift: empty RSK1 endpoint")
		}
		if err := ValidatePublicHTTPSURL(ep); err != nil {
			return "", fmt.Errorf("rift: invalid RSK1 endpoint: %w", err)
		}
		if strings.HasPrefix(strings.ToLower(ep), "https://") {
			ep = ep[len("https://"):]
		}
		writeUvarint(&buf, uint64(len(ep)))
		buf.WriteString(ep)
	}
	if flags&RSKFlagHasAuthSecret != 0 {
		buf.Write(p.AuthSecret)
	}
	if flags&RSKFlagHasServerPubKey != 0 {
		buf.Write(p.ServerPubKey)
	}
	writeUvarint(&buf, uint64(len(hint)))
	buf.WriteString(hint)

	key := deriveRSKEnvelopeKey()
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return "", err
	}
	nonce := make([]byte, RSKNonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	aad := []byte{RSKEnvelopeVer, RSKEnvelopeSuite}
	ct := aead.Seal(nil, nonce, buf.Bytes(), aad)

	raw := make([]byte, 0, 2+RSKNonceLen+len(ct))
	raw = append(raw, RSKEnvelopeVer, RSKEnvelopeSuite)
	raw = append(raw, nonce...)
	raw = append(raw, ct...)
	return RSKPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// FormatRiftAddDeepLink builds a rift://add?url=<encoded>[&name=<encoded>] deep link.
func FormatRiftAddDeepLink(subURL, name string) string {
	q := url.Values{}
	q.Set("url", strings.TrimSpace(subURL))
	if n := strings.TrimSpace(name); n != "" {
		q.Set("name", n)
	}
	return "rift://add?" + q.Encode()
}

// FormatRSK1DeepLink wraps an RSK1-... key in rift://key/RSK1-...
func FormatRSK1DeepLink(rskKey string) string {
	return RSKDeepLinkPrefix + strings.TrimSpace(rskKey)
}

func writeUvarint(buf *bytes.Buffer, v uint64) {
	var tmp [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(tmp[:], v)
	buf.Write(tmp[:n])
}
