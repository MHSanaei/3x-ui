package sub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSubscriptionDomainValidatorCanonicalizesSavedExpandedIPv6(t *testing.T) {
	initSubDB(t)
	if err := database.GetDB().Create(&model.Setting{Key: "subDomain", Value: "2001:0db8:0:0:0:0:0:1"}).Error; err != nil {
		t.Fatal(err)
	}
	s := &Server{}
	t.Cleanup(func() {
		if s.sub != nil {
			s.sub.Close()
		}
	})
	router, err := s.initRouter()
	if err != nil {
		t.Fatal(err)
	}
	const route = "/_domain-validator-test"
	router.GET(route, func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, route, nil)
	req.Host = "[2001:db8::1]"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("subscription router returned %d for a compressed Host, want 200", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, route, nil)
	req.Host = "[2001:db8::2]"
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("subscription router accepted a different IPv6 Host: status=%d", rec.Code)
	}
}
