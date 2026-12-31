package web

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/robfig/cron/v3"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
)

func TestPanelDomainValidatorCanonicalizesSavedExpandedIPv6(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	if err := database.GetDB().Create(&model.Setting{Key: "webDomain", Value: "2001:0db8:0:0:0:0:0:1"}).Error; err != nil {
		t.Fatal(err)
	}
	previous := global.GetWebServer()
	s := NewServer(nil)
	t.Cleanup(func() {
		s.cancel()
		if s.wsHub != nil {
			s.wsHub.Stop()
		}
		global.SetWebServer(previous)
	})
	s.cron = cron.New(cron.WithLocation(time.Local), cron.WithSeconds())
	global.SetWebServer(s)
	engine, err := s.initRouter()
	if err != nil {
		t.Fatal(err)
	}
	const route = "/_domain-validator-test"
	engine.GET(route, func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, route, nil)
	req.Host = "[2001:db8::1]"
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("panel router returned %d for a compressed Host, want 200", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, route, nil)
	req.Host = "[2001:db8::2]"
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("panel router accepted a different IPv6 Host: status=%d", rec.Code)
	}
}
