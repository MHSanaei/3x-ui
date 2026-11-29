package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// Admin sign-in through OpenID Connect.
//
// Deliberately narrow: this opens a panel session for an administrator whose
// provider identity is already bound here. It does not provision clients, sync
// groups or create users, and local username/password login keeps working.
//
// The binding is the security boundary. A valid ID token proves who the caller
// is at the provider; it does not prove they may use this panel. Only an
// (issuer, subject) pair present in oidc_identities may open a session, so a
// freshly created provider account cannot walk in.

// OidcFlow is one pending sign-in. The verifier and state live in the session
// between the redirect out and the callback, so a replayed callback fails.
type OidcFlow struct {
	State    string
	Verifier string
	Nonce    string
}

// OidcSettings is the resolved, validated configuration for one request.
type OidcSettings struct {
	DiscoveryURL string
	ClientId     string
	ClientSecret string
	Scopes       []string
	RedirectURL  string
}

// OidcService resolves provider configuration and verifies identities.
type OidcService struct {
	settingService SettingService
}

// OidcConfigError marks a configuration problem that an operator must fix.
// Callers show these to the operator rather than a generic failure.
type OidcConfigError struct {
	msg string
}

func (e *OidcConfigError) Error() string {
	return e.msg
}

func newOidcConfigError(format string, args ...any) error {
	return &OidcConfigError{msg: fmt.Sprintf(format, args...)}
}

// Settings returns the provider configuration, or an error when OIDC is off.
func (s *OidcService) Settings() (*OidcSettings, error) {
	enabled, err := s.settingService.GetOidcEnable()
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, newOidcConfigError("OpenID Connect sign-in is not enabled")
	}

	discoveryURL, err := s.settingService.GetOidcDiscoveryUrl()
	if err != nil {
		return nil, err
	}
	clientId, err := s.settingService.GetOidcClientId()
	if err != nil {
		return nil, err
	}
	clientSecret, err := s.settingService.GetOidcClientSecret()
	if err != nil {
		return nil, err
	}
	scopes, err := s.settingService.GetOidcScopes()
	if err != nil {
		return nil, err
	}
	redirectURL, err := s.settingService.GetOidcRedirectUrl()
	if err != nil {
		return nil, err
	}

	discoveryURL = strings.TrimSpace(discoveryURL)
	clientId = strings.TrimSpace(clientId)
	redirectURL = strings.TrimSpace(redirectURL)
	if discoveryURL == "" || clientId == "" || redirectURL == "" {
		return nil, newOidcConfigError("OpenID Connect needs a discovery URL, a client id and a redirect URL")
	}
	parsed, err := url.Parse(discoveryURL)
	if err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, newOidcConfigError("OpenID Connect discovery URL must be an http(s) URL")
	}

	return &OidcSettings{
		DiscoveryURL: discoveryURL,
		ClientId:     clientId,
		ClientSecret: strings.TrimSpace(clientSecret),
		Scopes:       splitScopes(scopes),
		RedirectURL:  redirectURL,
	}, nil
}

func splitScopes(scopes string) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, scope := range strings.Fields(scopes) {
		if !seen[scope] {
			seen[scope] = true
			out = append(out, scope)
		}
	}
	if len(out) == 0 {
		out = []string{oidc.ScopeOpenID}
	}
	if !seen[oidc.ScopeOpenID] {
		out = append([]string{oidc.ScopeOpenID}, out...)
	}
	return out
}

// provider resolves the discovery document. It is not cached on purpose: an
// operator rotating endpoints expects the next sign-in to pick it up.
func (s *OidcService) provider(ctx context.Context, settings *OidcSettings) (*oidc.Provider, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, settings.DiscoveryURL)
	if err != nil {
		return nil, fmt.Errorf("OpenID Connect discovery failed: %w", err)
	}
	return provider, nil
}

// oauthConfig builds the code-flow client for these settings.
func (s *OidcService) oauthConfig(provider *oidc.Provider, settings *OidcSettings) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     settings.ClientId,
		ClientSecret: settings.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  settings.RedirectURL,
		Scopes:       settings.Scopes,
	}
}

// NewFlow starts a sign-in: it returns the provider URL to redirect to, plus the
// flow values the caller must keep in the session until the callback.
func (s *OidcService) NewFlow(ctx context.Context) (string, OidcFlow, error) {
	settings, err := s.Settings()
	if err != nil {
		return "", OidcFlow{}, err
	}
	provider, err := s.provider(ctx, settings)
	if err != nil {
		return "", OidcFlow{}, err
	}

	state, err := randomToken()
	if err != nil {
		return "", OidcFlow{}, err
	}
	verifier, err := randomToken()
	if err != nil {
		return "", OidcFlow{}, err
	}
	nonce, err := randomToken()
	if err != nil {
		return "", OidcFlow{}, err
	}

	opts := []oauth2.AuthCodeOption{
		oauth2.S256ChallengeOption(verifier),
		oidc.Nonce(nonce),
	}
	authURL := s.oauthConfig(provider, settings).AuthCodeURL(state, opts...)
	return authURL, OidcFlow{State: state, Verifier: verifier, Nonce: nonce}, nil
}

// Exchange completes a sign-in. state must equal the flow that this browser
// started, and the ID token is verified before any user is looked up.
//
// It returns the bound administrator on success. Callers still own session
// creation, so this package never touches cookies.
func (s *OidcService) Exchange(ctx context.Context, flow OidcFlow, state, code string) (*model.User, error) {
	if flow.State == "" || state == "" || flow.State != state {
		return nil, errors.New("OpenID Connect state mismatch")
	}
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("OpenID Connect callback is missing a code")
	}

	settings, err := s.Settings()
	if err != nil {
		return nil, err
	}
	provider, err := s.provider(ctx, settings)
	if err != nil {
		return nil, err
	}

	exchangeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	token, err := s.oauthConfig(provider, settings).Exchange(exchangeCtx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return nil, fmt.Errorf("OpenID Connect code exchange failed: %w", err)
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return nil, errors.New("OpenID Connect provider returned no ID token")
	}

	verifier := provider.Verifier(&oidc.Config{ClientID: settings.ClientId})
	idToken, err := verifier.Verify(exchangeCtx, rawIDToken)
	if err != nil {
		return nil, fmt.Errorf("OpenID Connect ID token is not valid: %w", err)
	}
	if flow.Nonce != "" && idToken.Nonce != flow.Nonce {
		return nil, errors.New("OpenID Connect nonce mismatch")
	}

	// The provider's issuer is what gets bound, not the configured discovery
	// host: a redirected discovery document must not widen the binding.
	issuer := idToken.Issuer
	subject := idToken.Subject
	if issuer == "" || subject == "" {
		return nil, errors.New("OpenID Connect ID token has no issuer or subject")
	}

	user, err := s.BoundUser(issuer, subject)
	if err != nil {
		return nil, err
	}
	logger.Infof("OpenID Connect sign-in accepted: issuer=%q subject=%q user=%q", issuer, subject, user.Username)
	return user, nil
}

// BoundUser resolves an (issuer, subject) pair to a panel administrator.
func (s *OidcService) BoundUser(issuer, subject string) (*model.User, error) {
	db := database.GetDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	identity := &model.OidcIdentity{}
	err := db.Model(model.OidcIdentity{}).
		Where("issuer = ? AND subject = ?", issuer, subject).
		First(identity).Error
	if err != nil {
		if database.IsNotFound(err) {
			return nil, errors.New("this identity is not bound to a panel administrator")
		}
		return nil, err
	}
	user := &model.User{}
	if err := db.Model(model.User{}).Where("id = ?", identity.UserId).First(user).Error; err != nil {
		return nil, err
	}
	return user, nil
}

// Bind attaches a provider identity to an existing administrator. It is an
// operator action, typically run once per person; re-binding the same pair to a
// different user moves it.
func (s *OidcService) Bind(issuer, subject string, userId int) error {
	issuer, subject = strings.TrimSpace(issuer), strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		return errors.New("issuer and subject are required")
	}
	db := database.GetDB()
	if db == nil {
		return errors.New("database is not ready")
	}
	user := &model.User{}
	if err := db.Model(model.User{}).Where("id = ?", userId).First(user).Error; err != nil {
		return fmt.Errorf("no such administrator: %w", err)
	}

	identity := &model.OidcIdentity{}
	err := db.Model(model.OidcIdentity{}).
		Where("issuer = ? AND subject = ?", issuer, subject).
		First(identity).Error
	if err == nil {
		return db.Model(model.OidcIdentity{}).
			Where("id = ?", identity.Id).
			Update("user_id", userId).Error
	}
	if !database.IsNotFound(err) {
		return err
	}
	return db.Create(&model.OidcIdentity{Issuer: issuer, Subject: subject, UserId: userId}).Error
}

// randomToken returns 32 bytes of base64url randomness, used for state, the
// PKCE verifier and the nonce. A predictable value here would let a caller fix
// the flow, so it must come from crypto/rand.
func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// PKCEChallenge is exported for tests: it is the S256 verifier transform the
// provider expects, so a test can assert we send a challenge, not the verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
