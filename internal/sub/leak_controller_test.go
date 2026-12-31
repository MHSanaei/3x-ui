package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/subleak"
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

func everyReport(subleak.Report) bool { return true }

func leakOptions(detector *subleak.Detector) []SUBControllerOption {
	return []SUBControllerOption{
		WithSUBEncryption(false),
		WithSUBLeakObserver(detector.Observe, "127.0.0.1/32"),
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
			detector := subleak.New(2, 24*time.Hour)
			options := leakOptions(detector)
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
			if reports := len(detector.Drain(everyReport)); reports != tc.wantEvents {
				t.Fatalf("leak events = %d, want %d", reports, tc.wantEvents)
			}
		})
	}
}

func TestSubLeakHTMLCustomThemeAndFailedRender(t *testing.T) {
	t.Run("custom theme counts when links are exposed", func(t *testing.T) {
		detector := subleak.New(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector)...)
		theme := t.TempDir()
		if err := os.WriteFile(filepath.Join(theme, "sub.html"), []byte(`{{range .links}}[{{.}}]{{end}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := database.GetDB().Create(&model.Setting{Key: "subThemeDir", Value: theme}).Error; err != nil {
			t.Fatal(err)
		}
		triggerLeakRequests(t, router, http.MethodGet, "/sub/"+subID, "", "text/html", "")
		if reports := len(detector.Drain(everyReport)); reports != 1 {
			t.Fatalf("custom theme leak events = %d, want 1", reports)
		}
	})

	t.Run("failed render does not count", func(t *testing.T) {
		detector := subleak.New(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector)...)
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
		if reports := len(detector.Drain(everyReport)); reports != 0 {
			t.Fatalf("failed render events = %d, want 0", reports)
		}
	})
}

func TestSubLeakRateLimitDisabledPageAndInvalidIP(t *testing.T) {
	t.Run("rate limited before handler", func(t *testing.T) {
		detector := subleak.New(2, 24*time.Hour)
		limiter := newSubRateLimiter(1, time.Minute)
		options := append(leakOptions(detector),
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
		if reports := len(detector.Drain(everyReport)); reports != 0 {
			t.Fatalf("rate limited events = %d, want 0", reports)
		}
	})

	t.Run("disabled HTML page", func(t *testing.T) {
		detector := subleak.New(2, 24*time.Hour)
		options := append(leakOptions(detector),
			WithSUBPageEnabled(false))
		router, subID := initHwidSubRouter(t, 0, options...)
		for i := 0; i < 3; i++ {
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "text/html", "", fmt.Sprintf("203.0.113.%d", 10+i))
			if rec.Code != http.StatusNotFound {
				t.Fatalf("disabled page status = %d, want 404", rec.Code)
			}
		}
		if reports := len(detector.Drain(everyReport)); reports != 0 {
			t.Fatalf("disabled page events = %d, want 0", reports)
		}
	})

	t.Run("invalid client address sentinel ignored", func(t *testing.T) {
		detector := subleak.New(2, 24*time.Hour)
		router, subID := initHwidSubRouter(t, 0, leakOptions(detector)...)
		for i := 0; i < 3; i++ {
			rec := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", "bad")
			if rec.Code != http.StatusOK {
				t.Fatalf("invalid address fetch status = %d, want 200", rec.Code)
			}
		}
		if reports := len(detector.Drain(everyReport)); reports != 0 {
			t.Fatalf("invalid address events = %d, want 0", reports)
		}
	})
}

// What leaves the controller names the clients and stands for the subscription without its id.
func TestSubLeakFeedCarriesClientsButNotTheSubscriptionID(t *testing.T) {
	detector := subleak.New(2, 12*time.Hour)
	router, subID := initHwidSubRouter(t, 0, leakOptions(detector)...)
	triggerLeakRequests(t, router, http.MethodGet, "/sub/"+subID, "", "", "")

	reports := detector.Drain(everyReport)
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reports))
	}
	report := reports[0]
	if report.DistinctIPs != 3 || len(report.SampleIPs) != 3 || len(report.Labels.Emails) == 0 {
		t.Fatalf("report = %+v, want three addresses and the subscription's clients", report)
	}
	digest := subscriptionFetchKey(subID)
	if strings.Contains(report.Label, subID) || report.Label == fmt.Sprintf("%x", digest[:8]) {
		t.Fatalf("label %q exposes the subscription id or its plain digest", report.Label)
	}
}

func TestUniqueCappedEmailsCleansAndCapsLabels(t *testing.T) {
	long := strings.Repeat("x", 400)
	raw := []string{
		"  alice\n@example.com ", "alice @example.com", "bob", "carol", "dave", "erin", "frank", long, "",
	}
	got, more := uniqueCappedEmails(raw, subLeakEmailCap)
	if len(got) != subLeakEmailCap || more != 2 {
		t.Fatalf("got %d emails more=%d, want %d/2", len(got), more, subLeakEmailCap)
	}
	for _, label := range got {
		if strings.ContainsAny(label, "\r\n\t") || utf8.RuneCountInString(label) > 129 {
			t.Fatalf("label not normalized/bounded: %q", label)
		}
	}
}
