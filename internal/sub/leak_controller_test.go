package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
)

func leakRequest(t *testing.T, router *gin.Engine, method, path, hwid, accept, userAgent, clientIP string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://sub.example.com"+path, nil)
	if clientIP == "bad" {
		req.RemoteAddr = "not-an-address"
	} else {
		req.RemoteAddr = "127.0.0.1:45678"
		if clientIP != "" {
			req.Header.Set("X-Forwarded-For", clientIP)
		}
	}
	if hwid != "" {
		req.Header.Set("X-HWID", hwid)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func leakOptions(detector *subLeakDetector, publish func(eventbus.Event)) []SUBControllerOption {
	return []SUBControllerOption{
		WithSUBEncryption(false),
		WithSUBLeakDetector(detector, "127.0.0.1/32", publish),
	}
}

func triggerLeakRequests(t *testing.T, router *gin.Engine, method, path, hwid, accept, ua string) {
	t.Helper()
	for i := 0; i < 3; i++ {
		rec := leakRequest(t, router, method, path, hwid, accept, ua, fmt.Sprintf("203.0.113.%d", 10+i))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status = %d, body=%s", method, path, rec.Code, rec.Body.String())
		}
	}
}

func TestSubLeakRouteObservationGate(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		path       func(string) string
		hwid       string
		accept     string
		ua         string
		limit      int
		rejectHWID bool
		setup      func(*testing.T)
		wantCode   int
		wantEvents int
	}{
		{"raw", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "", "", 0, false, nil, http.StatusOK, 1},
		{"explicit JSON", http.MethodGet, func(id string) string { return "/json/" + id }, "", "", "", 0, false, nil, http.StatusOK, 1},
		{"auto JSON", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "", "xray/1.0", 0, false, nil, http.StatusOK, 1},
		{"explicit Clash", http.MethodGet, func(id string) string { return "/clash/" + id }, "", "", "", 0, false, nil, http.StatusOK, 1},
		{"auto Clash", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "", "Clash/1.0", 0, false, nil, http.StatusOK, 1},
		{"HTML page", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "text/html", "", 0, false, nil, http.StatusOK, 1},
		{"HTML info JSON", http.MethodGet, func(id string) string { return "/sub/" + id + "?format=info" }, "", "", "", 0, false, nil, http.StatusOK, 0},
		{"status", http.MethodGet, func(id string) string { return "/sub/" + id + "/hwid-status" }, "", "", "", 0, false, nil, http.StatusOK, 0},
		{"HEAD", http.MethodHead, func(id string) string { return "/sub/" + id }, "", "", "", 0, false, nil, http.StatusOK, 0},
		{"wrong id", http.MethodGet, func(string) string { return "/sub/does-not-exist" }, "", "", "", 0, false, nil, http.StatusNotFound, 0},
		{"HWID metadata-only page", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "text/html", "", 1, false, nil, http.StatusOK, 0},
		{"HWID rejected body", http.MethodGet, func(id string) string { return "/sub/" + id }, "", "", "", 1, true, nil, http.StatusOK, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var events []eventbus.Event
			detector := newUnthrottledLeakDetector(2, 24*time.Hour)
			options := leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })
			if tc.name == "auto JSON" {
				options = append(options, WithSUBJsonUserAgentRegex("(?i)xray"))
			}
			if tc.name == "auto Clash" {
				options = append(options, WithSUBClashUserAgentRegex("(?i)clash"))
			}
			if tc.rejectHWID {
				options = append(options, WithSUBEncryption(false))
			}
			router, subID := initHwidSubRouter(t, tc.limit, options...)
			if tc.rejectHWID {
				if err := database.GetDB().Create(&model.Setting{Key: "subHwidRejectWithConfig", Value: "true"}).Error; err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 3; i++ {
				rec := leakRequest(t, router, tc.method, tc.path(subID), tc.hwid, tc.accept, tc.ua, fmt.Sprintf("203.0.113.%d", 10+i))
				if rec.Code != tc.wantCode {
					t.Fatalf("%s %s status = %d, want %d; body=%s", tc.method, tc.path(subID), rec.Code, tc.wantCode, rec.Body.String())
				}
			}
			if len(events) != tc.wantEvents {
				t.Fatalf("leak events = %d, want %d", len(events), tc.wantEvents)
			}
		})
	}
}

func TestSubLeakHTMLCustomThemeAndFailedRender(t *testing.T) {
	t.Run("custom theme counts when links are exposed", func(t *testing.T) {
		var events []eventbus.Event
		detector := newUnthrottledLeakDetector(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })...)
		theme := t.TempDir()
		if err := os.WriteFile(filepath.Join(theme, "sub.html"), []byte(`{{range .links}}[{{.}}]{{end}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Setting{Key: "subThemeDir", Value: theme}).Error; err != nil {
			t.Fatal(err)
		}
		triggerLeakRequests(t, router, http.MethodGet, "/sub/"+subID, "", "text/html", "")
		if len(events) != 1 {
			t.Fatalf("custom theme leak events = %d, want 1", len(events))
		}
	})

	t.Run("failed render does not count", func(t *testing.T) {
		var events []eventbus.Event
		detector := newUnthrottledLeakDetector(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })...)
		oldFS := distFS
		distFS = fstest.MapFS{}
		t.Cleanup(func() { distFS = oldFS })
		if err := os.Remove("internal/web/dist/subpage.html"); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "text/html", "", fmt.Sprintf("203.0.113.%d", 10+i))
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("failed render status = %d, want 500", rec.Code)
			}
		}
		if len(events) != 0 {
			t.Fatalf("failed render events = %d, want 0", len(events))
		}
	})
}

func TestSubLeakRateLimitDisabledPageAndInvalidIP(t *testing.T) {
	t.Run("rate limited before handler", func(t *testing.T) {
		var events []eventbus.Event
		detector := newUnthrottledLeakDetector(2, 24*time.Hour)
		limiter := newSubRateLimiter(1, time.Minute)
		options := append(leakOptions(detector, func(e eventbus.Event) { events = append(events, e) }),
			WithSUBRateLimit(limiter, "127.0.0.1/32"))
		router, subID := initHwidSubRouter(t, 0, options...)
		for i := 0; i < 3; i++ {
			ip := fmt.Sprintf("203.0.113.%d", 10+i)
			first := leakRequest(t, router, http.MethodGet, "/sub/unknown", "", "", "", ip)
			if first.Code != http.StatusNotFound {
				t.Fatalf("priming request = %d, want 404", first.Code)
			}
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", ip)
			if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("rate limited fetch = %d %v", rec.Code, rec.Header())
			}
		}
		if len(events) != 0 {
			t.Fatalf("rate limited events = %d, want 0", len(events))
		}
	})

	t.Run("disabled HTML page", func(t *testing.T) {
		var events []eventbus.Event
		detector := newUnthrottledLeakDetector(2, 24*time.Hour)
		options := append(leakOptions(detector, func(e eventbus.Event) { events = append(events, e) }),
			WithSUBPageEnabled(false))
		router, subID := initHwidSubRouter(t, 0, options...)
		for i := 0; i < 3; i++ {
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "text/html", "", fmt.Sprintf("203.0.113.%d", 10+i))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("disabled page status = %d, want 404", rec.Code)
			}
		}
		if len(events) != 0 {
			t.Fatalf("disabled page events = %d, want 0", len(events))
		}
	})

	t.Run("invalid client address sentinel ignored", func(t *testing.T) {
		var events []eventbus.Event
		detector := newUnthrottledLeakDetector(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })...)
		for i := 0; i < 3; i++ {
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", "bad")
			if rec.Code != http.StatusOK {
				t.Fatalf("invalid address fetch status = %d, want 200", rec.Code)
			}
		}
		if len(events) != 0 {
			t.Fatalf("invalid address events = %d, want 0", len(events))
		}
	})
}

func TestSubLeakObservationDoesNotChangeResponse(t *testing.T) {
	var events []eventbus.Event
	detector := newUnthrottledLeakDetector(2, 24*time.Hour)
	router, subID := initHwidSubRouter(t, 0, leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })...)
	control := gin.New()
	NewSUBController(control.Group("/"),
		WithSUBPath("/sub/"), WithSUBJsonPath("/json/"), WithSUBClashPath("/clash/"),
		WithSUBClashAutoDetect(true), WithSUBJsonAutoDetect(true), WithSUBJsonEnabled(true), WithSUBClashEnabled(true),
		WithSUBEncryption(false),
	)

	withLeak := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", "203.0.113.10")
	without := leakRequest(t, control, http.MethodGet, "/sub/"+subID, "", "", "", "203.0.113.10")
	if withLeak.Code != without.Code || withLeak.Body.String() != without.Body.String() || !reflect.DeepEqual(withLeak.Header(), without.Header()) {
		t.Fatalf("detector changed response: leak=%d %q %v control=%d %q %v",
			withLeak.Code, withLeak.Body.String(), withLeak.Header(),
			without.Code, without.Body.String(), without.Header())
	}
	_ = events
}
