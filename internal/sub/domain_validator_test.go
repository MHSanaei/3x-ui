package sub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSubscriptionDomainValidatorCanonicalizesSavedExpandedIPv6(t *testing.T) {
	initSubDB(t)
	if err := database.GetDB().Create(&model.Setting{Key: "subDomain", Value: "2001:0db8:0:0:0:0:0:1"}).Error; err != nil {
		t.Fatal(err)
	}
	router, err := (&Server{}).initRouter()
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/sub/test", nil)
	req.Host = "[2001:db8::1]"
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatal("subscription router refused a compressed Host for an expanded saved IPv6 domain")
	}
	req = httptest.NewRequest(http.MethodGet, "/sub/test", nil)
	req.Host = "[2001:db8::2]"
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("subscription router accepted a different IPv6 Host: status=%d", rec.Code)
	}
}
