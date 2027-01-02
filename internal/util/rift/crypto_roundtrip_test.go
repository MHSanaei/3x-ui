package rift_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift/rifttest"
)

func TestRIFT1SealAndOpenRoundTrip(t *testing.T) {
	pubB64, privB64, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}
	pubBytes, _ := rift.DecodeBase64Flexible(pubB64)
	privBytes, _ := rift.DecodeBase64Flexible(privB64)

	clientPriv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("x25519 keygen: %v", err)
	}
	nonce := make([]byte, 16)
	_, _ = io.ReadFull(rand.Reader, nonce)
	now := time.Now().UTC()
	ts := strconv.FormatInt(now.Unix(), 10)
	clientPubB64 := base64.RawURLEncoding.EncodeToString(clientPriv.PublicKey().Bytes())
	nonceB64 := base64.RawURLEncoding.EncodeToString(nonce)
	reqPath := "/sub/test-sub-id"

	mac := hmac.New(sha256.New, []byte(rift.ClientProofContext))
	mac.Write([]byte("1|" + clientPubB64 + "|" + ts + "|" + nonceB64 + "|" + reqPath))
	clientSig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	sess, err := rift.VerifyClientSession(clientPubB64, ts, nonceB64, clientSig, reqPath, now)
	if err != nil {
		t.Fatalf("VerifyClientSession: %v", err)
	}

	payload := rift.SealedPayload{
		Nodes:      []string{"vless://00000000-0000-4000-8000-000000000001@198.51.100.10:443?security=reality#Node-1"},
		HideConfig: true,
		Meta: rift.SealedMeta{
			Title:               "Rift Test Sub",
			UpdateIntervalHours: 12,
			DefaultMode:         "rule",
		},
	}
	rawJSON, _ := json.Marshal(payload)

	env, err := rift.SealPayload(sess.ClientPub, sess.Nonce, sess.TS, rawJSON, rift.SealOptions{
		HideConfig:  true,
		Compress:    true,
		TTL:         time.Hour,
		Now:         now,
		SignPrivKey: ed25519.PrivateKey(privBytes),
	})
	if err != nil {
		t.Fatalf("SealPayload: %v", err)
	}

	pt, flags, verified, err := rifttest.OpenEnvelope(env, clientPriv, nonce, ts, ed25519.PublicKey(pubBytes))
	if err != nil {
		t.Fatalf("OpenEnvelope: %v", err)
	}
	if !verified {
		t.Fatal("expected Ed25519 signature to be verified")
	}
	if flags&rift.FlagZstd == 0 || flags&rift.FlagHideConfig == 0 || flags&rift.FlagHasEd25519Sig == 0 {
		t.Fatalf("unexpected flags: %08b", flags)
	}

	var decoded rift.SealedPayload
	if err := json.Unmarshal(pt, &decoded); err != nil {
		t.Fatalf("unmarshal opened payload: %v", err)
	}
	if decoded.Meta.Title != payload.Meta.Title || len(decoded.Nodes) != 1 || !decoded.HideConfig {
		t.Fatalf("opened payload mismatch: %+v", decoded)
	}

	tampered := append([]byte(nil), env...)
	tampered[10] ^= 0xFF
	if _, _, _, err := rifttest.OpenEnvelope(tampered, clientPriv, nonce, ts, ed25519.PublicKey(pubBytes)); err == nil {
		t.Fatal("expected tampered envelope to fail verification")
	}

	// Low-order all-zero X25519 public key must be rejected early by VerifyClientSession.
	zeroPubB64 := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	macZero := hmac.New(sha256.New, []byte(rift.ClientProofContext))
	macZero.Write([]byte("1|" + zeroPubB64 + "|" + ts + "|" + nonceB64 + "|" + reqPath))
	zeroSig := base64.RawURLEncoding.EncodeToString(macZero.Sum(nil))
	if _, err := rift.VerifyClientSession(zeroPubB64, ts, nonceB64, zeroSig, reqPath, now); err == nil || !strings.Contains(err.Error(), "low-order") {
		t.Fatalf("expected low-order X25519 rejection, got %v", err)
	}
}

func TestRSK1EncodeDecodeAndKeyAuth(t *testing.T) {
	pubB64, _, err := rift.GenerateEd25519Keypair()
	if err != nil {
		t.Fatalf("GenerateEd25519Keypair: %v", err)
	}
	pubBytes, _ := rift.DecodeBase64Flexible(pubB64)
	secB64, err := rift.GenerateAuthSecret()
	if err != nil {
		t.Fatalf("GenerateAuthSecret: %v", err)
	}
	secBytes, _ := rift.DecodeBase64Flexible(secB64)

	key, err := rift.EncodeRSK1(rift.RSKPayload{
		Endpoints: []string{
			"https://sub.example.invalid/sub/abc123",
			"https://mirror.example.invalid/sub/abc123",
		},
		HideConfig:   true,
		HideOrigin:   true,
		RequireSeal:  true,
		AuthSecret:   secBytes,
		ServerPubKey: pubBytes,
		Hint:         "Rift Test",
	})
	if err != nil {
		t.Fatalf("EncodeRSK1: %v", err)
	}
	if !strings.HasPrefix(key, rift.RSKPrefix) {
		t.Fatalf("expected RSK1- prefix, got %q", key)
	}

	decoded, err := rifttest.DecodeRSK1(rift.FormatRSK1DeepLink(key))
	if err != nil {
		t.Fatalf("DecodeRSK1: %v", err)
	}
	if len(decoded.Endpoints) != 2 || !decoded.HideConfig || !decoded.HideOrigin || !decoded.RequireSeal || decoded.Hint != "Rift Test" {
		t.Fatalf("decoded RSK1 mismatch: %+v", decoded)
	}

	authHeader := rift.ComputeKeyAuth(decoded.AuthSecret, "1700000000", "nonce123", "/sub/abc123")
	if !rift.VerifyKeyAuth(secBytes, "1700000000", "nonce123", "/sub/abc123", authHeader) {
		t.Fatal("VerifyKeyAuth failed for valid HMAC")
	}
	if rift.VerifyKeyAuth(secBytes, "1700000000", "nonce123", "/sub/other", authHeader) {
		t.Fatal("VerifyKeyAuth accepted wrong path")
	}
}

// TestRiftGoldenVectorsFromClient verifies wire compatibility against fixed vectors
// generated by Rift v1.1.0 (core/sealed with length-prefixed HKDF salt and core/rsk).
func TestRiftGoldenVectorsFromClient(t *testing.T) {
	const (
		edPubHex      = "79b5562e8fe654f94078b112e8a98ba7901f853ae695bed7e0e3910bad049664"
		cliPrivHex    = "4142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f60"
		cliPubB64     = "ZLEBsdC-WocEvQePmJUAH8A-jp-VIvGI3RKNmEbUhGY"
		nonceB64      = "EBESExQVFhcYGRobHB0eHw"
		authSecretHex = "a0a1a2a3a4a5a6a7a8a9aaabacadaeaf"
		ts            = "1798640000"
		urlPath       = "/sub/test-sub-id"
		wantClientSig = "6sbHturZyYVb_esHuhM26PRziJ_zAft4RI8AbRp9xxI"
		wantKeyAuth   = "owdaAiyjSgtqC-ReOqGLvnHLH1cbZV4DeMczItTAjZs"
		goldenRSK1    = "RSK1-AQH5Xdu7eepX036pVRuk9x9UFZc81q0CHUxljxQQJPMwKmBnwoz9Wju_YO_QeEGosyZl3Ry0w8maMbTdjkC9kFS9AjnS0iJxI_ourMAcSdvP22pB_FN1fkF2ADg22ZbI5uOJttypTyYqUrZ7oiKo22yR0K-mGmLHn7LGpGo6LB1W1DhJeQ2fhUS7sXdugRnu65nTCXVbms1h8wJjVRiK2ZjM0A"
		goldenEnvB64  = "UklGVDEBB5aMS8+pyZxBiio+EQRR6zzk59Nu+Z6ro5qhCHI5v7EenepH9nTt6/joYU685i2Pz610Eid2yZ0AAAAAAGs1H5CrqoyujhJLbfItFEH/6EX69YgIuLo8EjSfAwC8r2eEOs1AcMBKKKwbENVfEV5EfEAsEYy2qK/UcvjE8IAWvI4iMb6My9d6PqdwoifExdE7dvI0rV9t6hatou6THb+wjwWyMUFyNqnLgtKEp7C8hTKE60cuThxbqAY+jIJzgs+ekTJSrN6WkosHE+prf0OBwA0E8mOIpJALJWTs0pWD4kP05YdBt8r6a6ZPBo56ggqL818Tv3wInuSeKGX7DZk+/rCp4rWtZLKZr7WjaVnlDg=="
	)

	edPub, _ := hex.DecodeString(edPubHex)
	cliPrivRaw, _ := hex.DecodeString(cliPrivHex)
	cliPriv, err := ecdh.X25519().NewPrivateKey(cliPrivRaw)
	if err != nil {
		t.Fatalf("client x25519 key: %v", err)
	}
	nonce, _ := base64.RawURLEncoding.DecodeString(nonceB64)
	authSecret, _ := hex.DecodeString(authSecretHex)

	sess, err := rift.VerifyClientSession(cliPubB64, ts, nonceB64, wantClientSig, urlPath, time.Unix(1798640000, 0).UTC())
	if err != nil {
		t.Fatalf("VerifyClientSession golden: %v", err)
	}
	if !bytes.Equal(sess.ClientPub, cliPriv.PublicKey().Bytes()) {
		t.Fatal("golden client pub mismatch")
	}

	if got := rift.ComputeKeyAuth(authSecret, ts, nonceB64, urlPath); got != wantKeyAuth {
		t.Fatalf("ComputeKeyAuth = %q, want %q", got, wantKeyAuth)
	}
	if !rift.VerifyKeyAuth(authSecret, ts, nonceB64, urlPath, wantKeyAuth) {
		t.Fatal("VerifyKeyAuth rejected golden vector")
	}

	rskPayload, err := rifttest.DecodeRSK1(goldenRSK1)
	if err != nil {
		t.Fatalf("DecodeRSK1 golden: %v", err)
	}
	if len(rskPayload.Endpoints) != 2 || rskPayload.Endpoints[0] != "https://sub.example.invalid/sub/abc" ||
		rskPayload.Hint != "GoldenEdge" || !rskPayload.HideConfig || !rskPayload.HideOrigin || !rskPayload.RequireSeal ||
		!bytes.Equal(rskPayload.AuthSecret, authSecret) || !bytes.Equal(rskPayload.ServerPubKey, edPub) {
		t.Fatalf("golden RSK1 decoded mismatch: %+v", rskPayload)
	}

	goldenEnv, err := base64.StdEncoding.DecodeString(goldenEnvB64)
	if err != nil {
		t.Fatalf("decode golden env b64: %v", err)
	}
	pt, flags, verified, err := rifttest.OpenEnvelope(goldenEnv, cliPriv, nonce, ts, ed25519.PublicKey(edPub))
	if err != nil {
		t.Fatalf("OpenEnvelope golden: %v", err)
	}
	if !verified || flags&(rift.FlagZstd|rift.FlagHideConfig|rift.FlagHasEd25519Sig) != (rift.FlagZstd|rift.FlagHideConfig|rift.FlagHasEd25519Sig) {
		t.Fatalf("golden envelope flags/verified mismatch: verified=%v flags=%08b", verified, flags)
	}
	var sp rift.SealedPayload
	if err := json.Unmarshal(pt, &sp); err != nil {
		t.Fatalf("unmarshal golden payload: %v", err)
	}
	if sp.Meta.Title != "Golden Sub" || len(sp.Nodes) != 1 || !strings.Contains(sp.Nodes[0], "#NL-Golden") {
		t.Fatalf("golden payload mismatch: %+v", sp)
	}
}
