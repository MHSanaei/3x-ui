package sub

import (
	"net/http"
	"net/http/httptest"
	"reflect"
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

func TestSubPageDisabledPreservesSubscriptionDeliveries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "cmp-sub", "cmp@x")
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	build := func(enabled bool, options ...SUBControllerOption) *gin.Engine {
		router := gin.New()
		all := append([]SUBControllerOption{
			WithSUBPageEnabled(enabled),
			WithSUBJsonEnabled(true),
			WithSUBClashEnabled(true),
			WithSUBEncryption(false),
			WithSUBClashAutoDetect(true),
		}, options...)
		controller := NewSUBController(router.Group("/"), all...)
		t.Cleanup(controller.Close)
		return router
	}
	get := func(router *gin.Engine, target, accept, userAgent string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Host = "sub.example.com"
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		return resp
	}
	compareDeliveries := func(t *testing.T, on, off *gin.Engine, target, accept, userAgent string, wantBuiltinProfile bool) {
		t.Helper()
		onResp := get(on, target, accept, userAgent)
		offResp := get(off, target, accept, userAgent)
		if onResp.Code != http.StatusOK || offResp.Code != http.StatusOK {
			t.Fatalf("status on/off = %d/%d, want 200/200; on=%s off=%s", onResp.Code, offResp.Code, onResp.Body.String(), offResp.Body.String())
		}
		if onResp.Body.String() == "" || onResp.Body.String() != offResp.Body.String() {
			t.Fatalf("subscription body differs with page on/off: on=%q off=%q", onResp.Body.String(), offResp.Body.String())
		}
		onProfile := onResp.Header().Get("Profile-Web-Page-Url")
		offProfile := offResp.Header().Get("Profile-Web-Page-Url")
		if wantBuiltinProfile {
			if !strings.Contains(onProfile, "html=1") {
				t.Fatalf("enabled built-in profile header = %q, want html=1 URL", onProfile)
			}
			if offProfile != "" {
				t.Fatalf("disabled built-in profile header = %q, want suppressed", offProfile)
			}
		} else if onProfile != offProfile {
			t.Fatalf("profile header differs with page on/off: on=%q off=%q", onProfile, offProfile)
		}
		withoutProfile := func(h http.Header) map[string][]string {
			copied := h.Clone()
			copied.Del("Profile-Web-Page-Url")
			return copied
		}
		if !reflect.DeepEqual(withoutProfile(onResp.Header()), withoutProfile(offResp.Header())) {
			t.Fatalf("headers differ with page on/off: on=%v off=%v", onResp.Header(), offResp.Header())
		}
	}

	on := build(true, WithSUBProfileMode(service.SubProfileModeBuiltin))
	off := build(false, WithSUBProfileMode(service.SubProfileModeBuiltin))
	for _, tc := range []struct {
		name, target, accept, userAgent string
	}{
		{"raw base64/plain", "/sub/cmp-sub", "", "v2rayNG/1.8.5"},
		{"json format", "/json/cmp-sub", "", "v2rayNG/1.8.5"},
		{"clash format", "/clash/cmp-sub", "", "mihomo/1.19"},
		{"loon explicit", "/sub/cmp-sub?format=loon", "", "Loon/3.2"},
		{"user-agent clash auto-detect", "/sub/cmp-sub", "", "clash-verge/v1.19.0"},
		{"browser accept still delivers subscription to clients", "/sub/cmp-sub", "", "v2rayNG/1.8.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compareDeliveries(t, on, off, tc.target, tc.accept, tc.userAgent, true)
		})
	}
	// Explicit HTML requests are the only requests the toggle blocks.
	for _, target := range []string{"/sub/cmp-sub", "/json/cmp-sub", "/clash/cmp-sub"} {
		resp := get(off, target, "text/html", "Mozilla/5.0")
		if resp.Code != http.StatusNotFound || resp.Body.String() != "Not Found" {
			t.Fatalf("disabled HTML %s = %d %q, want 404 Not Found", target, resp.Code, resp.Body.String())
		}
	}

	customURL := "https://profile.example.com/custom-page"
	customOn := build(true, WithSUBProfileMode(service.SubProfileModeCustom), WithSUBProfileURL(customURL))
	customOff := build(false, WithSUBProfileMode(service.SubProfileModeCustom), WithSUBProfileURL(customURL))
	compareDeliveries(t, customOn, customOff, "/sub/cmp-sub", "", "v2rayNG/1.8.5", false)
	for _, router := range []*gin.Engine{customOn, customOff} {
		resp := get(router, "/sub/cmp-sub", "", "v2rayNG/1.8.5")
		if got := resp.Header().Get("Profile-Web-Page-Url"); got != customURL {
			t.Fatalf("custom profile header = %q, want %q (custom selection must survive page disable)", got, customURL)
		}
	}
}
