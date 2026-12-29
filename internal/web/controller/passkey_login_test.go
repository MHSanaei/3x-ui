package controller

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/session"
)

func TestPasskeyLoginRequiresDeviceVerification(t *testing.T) {
	const origin = "https://panel.example.org:8443"
	const base = origin + "/custom/"
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	router := gin.New()
	router.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("disposable-passkey-test-cookie"))))
	router.Use(func(c *gin.Context) {
		c.Set("base_path", "/custom/")
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	old := passkeyBeginLimiter
	passkeyBeginLimiter = newLoginLimiter(20, time.Minute, time.Minute)
	t.Cleanup(func() { passkeyBeginLimiter = old })
	a := NewIndexController(router.Group("/custom/"))
	user, err := a.userService.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cose, err := webauthncbor.Marshal(webauthncose.OKPPublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{KeyType: int64(webauthncose.OctetKey), Algorithm: int64(webauthncose.AlgEdDSA)},
		Curve:         6, XCoord: pub,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := []byte("test-credential")
	raw, err := json.Marshal(webauthn.Credential{
		ID: id, PublicKey: cose,
		Flags: webauthn.NewCredentialFlags(protocol.FlagUserPresent | protocol.FlagUserVerified),
	})
	if err != nil {
		t.Fatal(err)
	}
	key := model.Passkey{UserID: user.Id, Origin: origin, Handle: "test-handle", CredentialID: base64.RawURLEncoding.EncodeToString(id), Credential: string(raw)}
	if err := database.GetDB().Create(&key).Error; err != nil {
		t.Fatal(err)
	}

	token := httptest.NewRecorder()
	router.ServeHTTP(token, httptest.NewRequest(http.MethodGet, base+"csrf-token", nil))
	var csrf struct{ Obj string }
	if err := json.Unmarshal(token.Body.Bytes(), &csrf); err != nil {
		t.Fatal(err)
	}
	anonymous := token.Result().Cookies()[0]
	post := func(path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, base+"passkeys/"+path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(session.CSRFHeaderName, csrf.Obj)
		req.AddCookie(anonymous)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	for _, tc := range []struct {
		name, signedOrigin   string
		verified, totp, want bool
	}{
		{"presence only", origin, false, false, false},
		{"different port", "https://panel.example.org", true, false, false},
		{"verified", origin, true, false, true},
		{"verified after enabling TOTP", origin, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.totp {
				if err := a.settingService.SetTwoFactorToken("JBSWY3DPEHPK3PXP"); err != nil {
					t.Fatal(err)
				}
				if err := a.settingService.SetTwoFactorEnable(true); err != nil {
					t.Fatal(err)
				}
				if err := a.userService.BumpLoginEpoch(); err != nil {
					t.Fatal(err)
				}
			}
			var start struct {
				Obj struct{ Challenge, UserVerification string }
			}
			if err := json.Unmarshal(post("login", nil).Body.Bytes(), &start); err != nil || start.Obj.UserVerification != "required" || start.Obj.Challenge == "" {
				t.Fatalf("expected a challenge requiring UV: %v", err)
			}
			client, err := json.Marshal(protocol.CollectedClientData{Type: "webauthn.get", Challenge: start.Obj.Challenge, Origin: tc.signedOrigin})
			if err != nil {
				t.Fatal(err)
			}
			flags := protocol.FlagUserPresent
			if tc.verified {
				flags |= protocol.FlagUserVerified
			}
			rp := sha256.Sum256([]byte("panel.example.org"))
			data := append(rp[:], byte(flags), 0, 0, 0, 0)
			hash := sha256.Sum256(client)
			body, err := json.Marshal(protocol.CredentialAssertionResponse{
				PublicKeyCredential: protocol.PublicKeyCredential{Credential: protocol.Credential{ID: key.CredentialID, Type: "public-key"}, RawID: id},
				AssertionResponse: protocol.AuthenticatorAssertionResponse{
					AuthenticatorResponse: protocol.AuthenticatorResponse{ClientDataJSON: client},
					AuthenticatorData:     data, UserHandle: []byte(key.Handle), Signature: ed25519.Sign(priv, append(data, hash[:]...)),
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []bool{tc.want, false} {
				result := post("verify", body)
				var msg struct{ Success bool }
				if err := json.Unmarshal(result.Body.Bytes(), &msg); err != nil || msg.Success != want || (len(result.Result().Cookies()) > 0) != want {
					t.Fatalf("wanted session=%v, got %s", want, result.Body)
				}
				if want {
					req := httptest.NewRequest(http.MethodGet, base, nil)
					req.AddCookie(result.Result().Cookies()[0])
					rec := httptest.NewRecorder()
					router.ServeHTTP(rec, req)
					if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/custom/panel/" {
						t.Fatal("session did not redirect to the panel")
					}
				}
			}
		})
	}
}
