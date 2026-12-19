package sub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestSubPageDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "off-sub", "off@x")
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	router := gin.New()
	NewSUBController(router.Group("/"), WithSUBPageEnabled(false), WithSUBJsonEnabled(true), WithSUBClashEnabled(true))

	get := func(target, accept string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = "sub.example.com"
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	for _, tc := range []struct{ name, target, accept string }{
		{"browser accept raw", "/sub/off-sub", "text/html"},
		{"html query raw", "/sub/off-sub?html=1", ""},
		{"view query raw", "/sub/off-sub?view=html", ""},
		{"browser accept json", "/json/off-sub", "text/html"},
		{"browser accept clash", "/clash/off-sub", "text/html"},
		{"info json", "/sub/off-sub?format=info", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if w := get(tc.target, tc.accept); w.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body=%s", w.Code, w.Body.String())
			}
		})
	}

	// Subscription clients are unaffected.
	for _, target := range []string{"/sub/off-sub", "/json/off-sub", "/clash/off-sub"} {
		if w := get(target, ""); w.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200; body=%s", target, w.Code, w.Body.String())
		}
	}
}

func TestSubPageEnabledByDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)
	if c := NewSUBController(gin.New().Group("/")); c.pageDisabled {
		t.Fatal("the subscription page must be on by default")
	}
	if c := NewSUBController(gin.New().Group("/"), WithSUBPageEnabled(false)); !c.pageDisabled {
		t.Fatal("WithSUBPageEnabled(false) did not disable the page")
	}
}

func TestBuiltinProfileURLNotAnnouncedWhenPageDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const builtin = "https://sub.example.com/sub/x?html=1"
	on := NewSUBController(gin.New().Group("/"), WithSUBProfileMode(service.SubProfileModeBuiltin))
	if got := on.metadataForSubRequest(func() *SubService { return on.subService }, "x", builtin).ProfileURL; got != builtin {
		t.Fatalf("profile URL with the page on = %q, want %q", got, builtin)
	}
	off := NewSUBController(gin.New().Group("/"), WithSUBProfileMode(service.SubProfileModeBuiltin), WithSUBPageEnabled(false))
	if got := off.metadataForSubRequest(func() *SubService { return off.subService }, "x", builtin).ProfileURL; strings.TrimSpace(got) != "" {
		t.Fatalf("profile URL with the page off = %q, want none", got)
	}
}
