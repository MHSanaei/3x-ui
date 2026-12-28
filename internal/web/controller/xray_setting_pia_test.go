package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	piaprotocol "github.com/mhsanaei/3x-ui/v3/internal/pia"
	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/integration"
)

type stubControllerPiaAuth struct {
	calls int
}

func (s *stubControllerPiaAuth) Authenticate(context.Context, string, []byte) (piaprotocol.Token, error) {
	s.calls++
	return piaprotocol.Token{
		Value:     []byte("controller-pia-token-secret"),
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}, nil
}

func setupPiaControllerFixture(t *testing.T, encrypt bool) (*gin.Engine, *integration.PiaService, *stubControllerPiaAuth) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	if encrypt {
		var key [32]byte
		for i := range key {
			key[i] = byte(i + 3)
		}
		codec, err := nodetoken.NewCodec(nodetoken.ModeRequired, &nodetoken.Keyring{
			ActiveID: "c1", Keys: map[string][32]byte{"c1": key},
		})
		if err != nil {
			t.Fatal(err)
		}
		nodetoken.Init(codec)
	} else {
		off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
		nodetoken.Init(off)
	}
	t.Cleanup(func() {
		off, _ := nodetoken.NewCodec(nodetoken.ModeOff, nil)
		nodetoken.Init(off)
	})
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	ctrl := NewXraySettingController(engine.Group("/panel/api"))
	auth := &stubControllerPiaAuth{}
	ctrl.PiaService.Auth = auth
	return engine, ctrl.PiaService, auth
}

func postPiaForm(t *testing.T, engine *gin.Engine, action string, form url.Values) (int, map[string]any, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/pia/"+action, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s response %q: %v", action, rec.Body.String(), err)
	}
	return rec.Code, body, rec.Body.String()
}

func TestPiaControllerRegOptInAndDisableRenewal(t *testing.T) {
	t.Run("opt-in rejected before auth when encryption is off", func(t *testing.T) {
		engine, _, auth := setupPiaControllerFixture(t, false)
		_, body, raw := postPiaForm(t, engine, "reg", url.Values{
			"username":  {"p1234567"},
			"password":  {"PIA-SECRET-PW"},
			"autoRenew": {"true"},
		})
		if body["success"] != false {
			t.Fatalf("expected failure when encryption off, got %s", raw)
		}
		if auth.calls != 0 {
			t.Fatalf("expected 0 auth calls, got %d", auth.calls)
		}
	})

	t.Run("omitted and false default to token-only; true enables renewal; disableRenewal erases password", func(t *testing.T) {
		engine, svc, _ := setupPiaControllerFixture(t, true)
		for _, form := range []url.Values{
			{"username": {"p1234567"}, "password": {"PIA-SECRET-PW"}},
			{"username": {"p1234567"}, "password": {"PIA-SECRET-PW"}, "autoRenew": {"false"}},
		} {
			_, body, raw := postPiaForm(t, engine, "reg", form)
			if body["success"] != true {
				t.Fatalf("reg %v failed: %s", form, raw)
			}
			obj := body["obj"].(map[string]any)
			if obj["autoRenew"] != false || obj["encryptionEnabled"] != true {
				t.Fatalf("expected token-only view, got %s", raw)
			}
			if strings.Contains(raw, "PIA-SECRET-PW") || strings.Contains(raw, "controller-pia-token-secret") {
				t.Fatalf("reg response leaked secret: %s", raw)
			}
		}

		// Opt in explicitly with autoRenew=true.
		_, body, raw := postPiaForm(t, engine, "reg", url.Values{
			"username":  {"p1234567"},
			"password":  {"PIA-SECRET-PW"},
			"autoRenew": {"true"},
		})
		if body["success"] != true || body["obj"].(map[string]any)["autoRenew"] != true {
			t.Fatalf("opt-in reg failed: %s", raw)
		}
		if strings.Contains(raw, "PIA-SECRET-PW") || strings.Contains(raw, "controller-pia-token-secret") {
			t.Fatalf("opt-in reg response leaked secret: %s", raw)
		}

		// Inject persistence failure on disableRenewal: must fail without erasing stored password.
		db := database.GetDB()
		const cb = "test:fail_pia_ctrl_disable"
		if err := db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
			if st, ok := tx.Statement.Model.(*model.Setting); ok && st.Key == "pia" {
				tx.AddError(errors.New("injected disable persistence error"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		_, failBody, failRaw := postPiaForm(t, engine, "disableRenewal", url.Values{})
		_ = db.Callback().Update().Remove(cb)
		if failBody["success"] != false {
			t.Fatalf("expected disableRenewal failure on DB error, got %s", failRaw)
		}
		if view, err := svc.GetPiaData(); err != nil || view == nil || !view.AutoRenew {
			t.Fatalf("failed disableRenewal changed account state: view=%+v err=%v", view, err)
		}

		// Normal disableRenewal erases saved password while keeping token and account.
		_, disBody, disRaw := postPiaForm(t, engine, "disableRenewal", url.Values{})
		if disBody["success"] != true {
			t.Fatalf("disableRenewal failed: %s", disRaw)
		}
		disObj := disBody["obj"].(map[string]any)
		if disObj["autoRenew"] != false || disObj["encryptionEnabled"] != true || disObj["accountHint"] != "p1****67" {
			t.Fatalf("unexpected disableRenewal view: %s", disRaw)
		}
		if strings.Contains(disRaw, "PIA-SECRET-PW") || strings.Contains(disRaw, "controller-pia-token-secret") {
			t.Fatalf("disableRenewal leaked secret: %s", disRaw)
		}
		if storedRaw, err := svc.GetPia(); err != nil || strings.Contains(storedRaw, `"password"`) {
			t.Fatalf("stored PIA setting still has password after disableRenewal: %q err=%v", storedRaw, err)
		}
	})
}
