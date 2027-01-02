package service

import (
	"bytes"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift"
	"github.com/mhsanaei/3x-ui/v3/internal/util/rift/rifttest"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

func TestRiftSettingValidationRejectsInvalidInputs(t *testing.T) {
	base := func() entity.AllSetting {
		return entity.AllSetting{
			SubRiftResponseFormat:       "auto",
			SubRiftConfigDelivery:       "auto",
			SubRiftPingConcurrency:      4,
			SubRiftPingConcurrencyScope: "always",
			SubRiftSealedTTL:            3600,
		}
	}

	cases := []struct {
		name    string
		mutate  func(*entity.AllSetting)
		wantErr string
	}{
		{"invalid response format", func(s *entity.AllSetting) { s.SubRiftResponseFormat = "xml" }, "subRiftResponseFormat"},
		{"invalid user agent regex", func(s *entity.AllSetting) { s.SubRiftUserAgentRegex = "[unclosed" }, "Rift User-Agent regex is invalid"},
		{"invalid delivery", func(s *entity.AllSetting) { s.SubRiftConfigDelivery = "ftp" }, "subRiftConfigDelivery"},
		{"external delivery empty url", func(s *entity.AllSetting) { s.SubRiftConfigDelivery = "external"; s.SubRiftConfigExternalUrl = "" }, "subRiftConfigExternalUrl is required"},
		{"external url non-https", func(s *entity.AllSetting) { s.SubRiftConfigExternalUrl = "http://127.0.0.1/cfg.json" }, "subRiftConfigExternalUrl"},
		{"ping concurrency negative", func(s *entity.AllSetting) { s.SubRiftPingConcurrency = -1 }, "subRiftPingConcurrency"},
		{"ping concurrency over max", func(s *entity.AllSetting) { s.SubRiftPingConcurrency = rift.MaxPingConcurrency + 1 }, "subRiftPingConcurrency"},
		{"invalid ping scope", func(s *entity.AllSetting) { s.SubRiftPingConcurrencyScope = "desktop_only" }, "subRiftPingConcurrencyScope"},
		{"announce exceeds max runes", func(s *entity.AllSetting) { s.SubRiftAnnounce = strings.Repeat("a", rift.MaxAnnounceRunes+1) }, "subRiftAnnounce"},
		{"javascript announce url", func(s *entity.AllSetting) { s.SubRiftAnnounceUrl = "javascript:alert(1)" }, "subRiftAnnounceUrl"},
		{"javascript support url", func(s *entity.AllSetting) { s.SubRiftSupportUrl = "javascript:void(0)" }, "subRiftSupportUrl"},
		{"javascript webpage url", func(s *entity.AllSetting) { s.SubRiftWebPageUrl = "data:text/html,hi" }, "subRiftWebPageUrl"},
		{"invalid update interval", func(s *entity.AllSetting) { s.SubRiftUpdateInterval = "99999" }, "subRiftUpdateInterval"},
		{"invalid default mode", func(s *entity.AllSetting) { s.SubRiftDefaultMode = "auto" }, "subRiftDefaultMode"},
		{"invalid routing enable", func(s *entity.AllSetting) { s.SubRiftRoutingEnable = "maybe" }, "subRiftRoutingEnable"},
		{"invalid config json", func(s *entity.AllSetting) { s.SubRiftConfigJson = "{bad json" }, "subRiftConfigJson"},
		{"sealed ttl too low", func(s *entity.AllSetting) { s.SubRiftSealedTTL = 30 }, "subRiftSealedTTL"},
		{"sealed ttl too high", func(s *entity.AllSetting) { s.SubRiftSealedTTL = 86401 }, "subRiftSealedTTL"},
		{"invalid ed25519 private key", func(s *entity.AllSetting) { s.SubRiftEd25519PrivateKey = "not-a-key" }, "subRiftEd25519PrivateKey"},
		{"invalid auth secret", func(s *entity.AllSetting) { s.SubRiftAuthSecret = "short" }, "subRiftAuthSecret"},
		{"hint exceeds max", func(s *entity.AllSetting) { s.SubRiftRskHint = strings.Repeat("a", rift.MaxRSKHintBytes+1) }, "subRiftRskHint"},
		{"mirror non-https", func(s *entity.AllSetting) { s.SubRiftRskMirrors = "http://mirror.example.invalid/sub/" }, "subRiftRskMirrors"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := base()
			tc.mutate(&s)
			err := validateRiftSettings(&s)
			if err == nil {
				t.Fatalf("expected validation error containing %q for %s, got nil", tc.wantErr, tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}

	// Valid settings pass and normalize empty defaults.
	valid := entity.AllSetting{}
	if err := validateRiftSettings(&valid); err != nil {
		t.Fatalf("unexpected error on empty defaults: %v", err)
	}
	if valid.SubRiftResponseFormat != "auto" || valid.SubRiftConfigDelivery != "auto" || valid.SubRiftPingConcurrencyScope != "always" || valid.SubRiftSealedTTL != 3600 {
		t.Fatalf("defaults not normalized: %+v", valid)
	}
}

func TestRiftKeyGenerationAndPublicKeyDerivation(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}

	// Enabling SubRiftSealedEnable without an existing keypair auto-generates a valid Ed25519 pair.
	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	all.SubRiftSealedEnable = true
	all.SubRiftEd25519PrivateKey = ""
	all.SubRiftEd25519PublicKey = ""
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	pub1, err := s.GetSubRiftEd25519PublicKey()
	if err != nil || strings.TrimSpace(pub1) == "" {
		t.Fatalf("expected auto-generated public key, got %q err=%v", pub1, err)
	}
	rawPub1, err := rift.DecodeBase64Flexible(pub1)
	if err != nil || len(rawPub1) != ed25519.PublicKeySize {
		t.Fatalf("invalid auto-generated public key len=%d err=%v", len(rawPub1), err)
	}

	// Regenerate produces a distinct valid keypair.
	pub2, err := s.RegenerateRiftEd25519Keypair()
	if err != nil {
		t.Fatalf("RegenerateRiftEd25519Keypair: %v", err)
	}
	if pub2 == pub1 {
		t.Fatalf("expected rotated public key to differ from previous key")
	}

	// Saving from a stale tab carrying the old public key (and empty private key) MUST preserve pub2.
	stale, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	stale.SubRiftEd25519PrivateKey = ""
	stale.SubRiftEd25519PublicKey = pub1
	if err := s.UpdateAllSetting(stale, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting with stale pubkey: %v", err)
	}
	gotPub, err := s.GetSubRiftEd25519PublicKey()
	if err != nil || gotPub != pub2 {
		t.Fatalf("stored pubkey = %q, want derived %q (must never regress to stale %q)", gotPub, pub2, pub1)
	}

	// Auth secret regeneration produces a valid 16-byte secret.
	sec, err := s.RegenerateRiftAuthSecret()
	if err != nil {
		t.Fatalf("RegenerateRiftAuthSecret: %v", err)
	}
	rawSec, err := rift.DecodeBase64Flexible(sec)
	if err != nil || len(rawSec) != rift.RSKAuthSecretLen {
		t.Fatalf("invalid auth secret len=%d err=%v", len(rawSec), err)
	}
}

func TestRiftLinkServiceGenerateAndRSK1RoundTrip(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}
	cs := &ClientService{}

	pubB64, err := s.RegenerateRiftEd25519Keypair()
	if err != nil {
		t.Fatal(err)
	}
	secB64, err := s.RegenerateRiftAuthSecret()
	if err != nil {
		t.Fatal(err)
	}

	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	all.SubEnable = true
	all.SubDomain = "sub.example.invalid"
	all.SubURI = "https://sub.example.invalid/sub/"
	all.SubPort = 2096
	all.SubPath = "/sub/"
	all.SubTitle = "Rift Provider"
	all.SubRiftAutoDetect = true
	all.SubRiftHideConfig = true
	all.SubRiftSealedEnable = true
	all.SubRiftSealedRequire = true
	all.SubRiftRskEnable = true
	all.SubRiftRskMirrors = "https://mirror1.example.invalid/sub/\nhttps://mirror2.example.invalid/sub"
	all.SubRiftRskHideOrigin = true
	all.SubRiftRskPinPubKey = true
	all.SubRiftRskHint = "EU-Edge"
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting: %v", err)
	}

	db := database.GetDB()
	client := &model.ClientRecord{
		Email:  "rift-link@example.invalid",
		SubID:  "subtoken123",
		UUID:   "11111111-2222-4333-8444-555555555555",
		Enable: true,
	}
	if err := db.Create(client).Error; err != nil {
		t.Fatal(err)
	}

	svc := NewRiftLinkService(cs, s)
	res, err := svc.Generate(client.Id, "sub.example.invalid")
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !strings.HasPrefix(res.AddLink, "rift://add?") {
		t.Fatalf("expected rift://add link, got %q", res.AddLink)
	}
	if !res.RskEnabled || !strings.HasPrefix(res.RskKey, "RSK1-") || !strings.HasPrefix(res.RskDeepLink, "rift://key/RSK1-") {
		t.Fatalf("unexpected RSK1 fields: %+v", res)
	}

	decoded, err := rifttest.DecodeRSK1(res.RskKey)
	if err != nil {
		t.Fatalf("DecodeRSK1: %v", err)
	}
	if len(decoded.Endpoints) != 3 {
		t.Fatalf("expected 3 endpoints (primary + 2 mirrors), got %v", decoded.Endpoints)
	}
	if !strings.HasSuffix(decoded.Endpoints[1], "/sub/subtoken123") || !strings.HasSuffix(decoded.Endpoints[2], "/sub/subtoken123") {
		t.Fatalf("unexpected mirror endpoints: %v", decoded.Endpoints)
	}
	if !decoded.HideConfig || !decoded.HideOrigin || !decoded.RequireSeal || decoded.Hint != "EU-Edge" {
		t.Fatalf("unexpected decoded flags/hint: %+v", decoded)
	}
	wantPub, _ := rift.DecodeBase64Flexible(pubB64)
	wantSec, _ := rift.DecodeBase64Flexible(secB64)
	if !bytes.Equal(decoded.ServerPubKey, wantPub) {
		t.Fatalf("pinned pubkey mismatch")
	}
	if !bytes.Equal(decoded.AuthSecret, wantSec) {
		t.Fatalf("auth secret mismatch")
	}

	// Disabling SealedEnable while SealedRequire remains true must clear RequireSeal in new keys.
	all.SubRiftSealedEnable = false
	all.SubRiftSealedRequire = true
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting disable sealed: %v", err)
	}
	resPlain, err := svc.Generate(client.Id, "sub.example.invalid")
	if err != nil {
		t.Fatalf("Generate with sealed disabled: %v", err)
	}
	decodedPlain, err := rifttest.DecodeRSK1(resPlain.RskKey)
	if err != nil {
		t.Fatalf("DecodeRSK1 plain: %v", err)
	}
	if decodedPlain.RequireSeal {
		t.Fatalf("expected RequireSeal=false when SubRiftSealedEnable=false")
	}

	// H3: When SubURI resolves to http:// (no TLS files and no explicit https:// subURI),
	// RSK1 generation refuses to emit a broken key and reports RskError.
	all.SubURI = ""
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting clear subURI: %v", err)
	}
	resHTTP, err := svc.Generate(client.Id, "sub.example.invalid")
	if err != nil {
		t.Fatalf("Generate with http primary URL: %v", err)
	}
	if resHTTP.RskKey != "" || !strings.Contains(resHTTP.RskError, "https://") {
		t.Fatalf("expected empty RskKey and https:// RskError for http primary URL, got %+v", resHTTP)
	}

	// Corrupt stored auth secret or pinned Ed25519 pubkey must fail closed with RskError.
	all.SubURI = "https://sub.example.invalid/sub/"
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("restore subURI: %v", err)
	}
	if err := s.saveSetting("subRiftAuthSecret", "corrupt-not-16-bytes"); err != nil {
		t.Fatal(err)
	}
	InvalidateSettingsCache()
	resBadSec, err := svc.Generate(client.Id, "sub.example.invalid")
	if err != nil || resBadSec.RskKey != "" || !strings.Contains(resBadSec.RskError, "auth secret is invalid") {
		t.Fatalf("expected fail-closed auth secret error, got res=%+v err=%v", resBadSec, err)
	}

	if err := s.saveSetting("subRiftAuthSecret", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.saveSetting("subRiftEd25519PublicKey", "corrupt-pubkey"); err != nil {
		t.Fatal(err)
	}
	InvalidateSettingsCache()
	resBadPub, err := svc.Generate(client.Id, "sub.example.invalid")
	if err != nil || resBadPub.RskKey != "" || !strings.Contains(resBadPub.RskError, "Ed25519 public key is invalid") {
		t.Fatalf("expected fail-closed pubkey error, got res=%+v err=%v", resBadPub, err)
	}
}
