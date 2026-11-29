package service

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func setupOidcTestDB(t *testing.T) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	if err := database.InitDB(filepath.Join(t.TempDir(), "x-ui.db")); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
}

func seedAdmin(t *testing.T, id int, username string) {
	t.Helper()
	if err := database.GetDB().Create(&model.User{Id: id, Username: username}).Error; err != nil {
		t.Fatalf("seed admin: %v", err)
	}
}

// The binding is the security boundary: a valid identity at the provider must
// not be enough. This is the assertion that matters most.
func TestOidcUnboundIdentityIsRefused(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")

	s := &OidcService{}
	user, err := s.BoundUser("https://idp.example", "unknown-subject")
	if err == nil || user != nil {
		t.Fatalf("an unbound identity must not resolve to a user, got %+v", user)
	}
}

func TestOidcBindThenResolve(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")

	s := &OidcService{}
	if err := s.Bind("https://idp.example", "subject-1", 1); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	user, err := s.BoundUser("https://idp.example", "subject-1")
	if err != nil {
		t.Fatalf("BoundUser: %v", err)
	}
	if user.Id != 1 || user.Username != "admin" {
		t.Fatalf("resolved the wrong user: %+v", user)
	}
}

// The issuer is part of the key, so the same subject at a different provider is
// a different identity. Without this a second IdP could impersonate the first.
func TestOidcBindingIsScopedToIssuer(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")

	s := &OidcService{}
	if err := s.Bind("https://idp-a.example", "same-subject", 1); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if user, err := s.BoundUser("https://idp-b.example", "same-subject"); err == nil || user != nil {
		t.Fatalf("a subject from another issuer must not resolve: %+v", user)
	}
}

func TestOidcBindRejectsUnknownAdmin(t *testing.T) {
	setupOidcTestDB(t)
	s := &OidcService{}
	if err := s.Bind("https://idp.example", "subject-1", 42); err == nil {
		t.Fatal("binding to a missing administrator must fail")
	}
}

func TestOidcBindRejectsEmptyIdentity(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")
	s := &OidcService{}
	if err := s.Bind("", "subject", 1); err == nil {
		t.Fatal("an empty issuer must be refused")
	}
	if err := s.Bind("https://idp.example", "  ", 1); err == nil {
		t.Fatal("an empty subject must be refused")
	}
}

// Rebinding moves the identity instead of creating a second row, so an operator
// can hand an existing provider account to a different administrator.
func TestOidcRebindMovesIdentity(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")
	seedAdmin(t, 2, "other")

	s := &OidcService{}
	if err := s.Bind("https://idp.example", "subject-1", 1); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	if err := s.Bind("https://idp.example", "subject-1", 2); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	user, err := s.BoundUser("https://idp.example", "subject-1")
	if err != nil {
		t.Fatalf("BoundUser: %v", err)
	}
	if user.Id != 2 {
		t.Fatalf("rebind did not move the identity, got user %d", user.Id)
	}
	var count int64
	if err := database.GetDB().Model(model.OidcIdentity{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("rebind must update in place, found %d rows", count)
	}
}

// A callback replayed with a different state must be refused before any network
// call or user lookup happens.
func TestOidcExchangeRejectsStateMismatch(t *testing.T) {
	setupOidcTestDB(t)
	seedAdmin(t, 1, "admin")

	s := &OidcService{}
	flow := OidcFlow{State: "expected", Verifier: "v", Nonce: "n"}
	if user, err := s.Exchange(context.Background(), flow, "forged", "code"); err == nil || user != nil {
		t.Fatalf("a callback with the wrong state must be refused: %+v", user)
	}
	if user, err := s.Exchange(context.Background(), OidcFlow{}, "", "code"); err == nil || user != nil {
		t.Fatalf("a callback with no pending flow must be refused: %+v", user)
	}
}

func TestOidcExchangeRejectsMissingCode(t *testing.T) {
	setupOidcTestDB(t)
	s := &OidcService{}
	flow := OidcFlow{State: "s", Verifier: "v", Nonce: "n"}
	if user, err := s.Exchange(context.Background(), flow, "s", "  "); err == nil || user != nil {
		t.Fatalf("a callback without a code must be refused: %+v", user)
	}
}

// PKCE must send the S256 challenge, never the verifier itself.
func TestPKCEChallengeIsS256(t *testing.T) {
	got := PKCEChallenge("verifier")
	if len(got) != 43 {
		t.Fatalf("S256 challenge must be 43 base64url chars, got %d", len(got))
	}
	if got == "verifier" {
		t.Fatal("the challenge must not be the verifier")
	}
	if got == PKCEChallenge("verifier2") {
		t.Fatal("different verifiers must produce different challenges")
	}
	// Fixed vector: SHA-256("verifier") base64url-encoded without padding.
	if got != "iMnq5o6zALKXGivsnlom_0F5_WYda32GHkxlV7mq7hQ" {
		t.Fatalf("unexpected S256 challenge %q", got)
	}
}

func TestOidcSettingsRequireConfiguration(t *testing.T) {
	setupOidcTestDB(t)
	s := &OidcService{}
	if _, err := s.Settings(); err == nil {
		t.Fatal("OIDC must be off until an operator enables it")
	}
}
