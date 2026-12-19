package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"github.com/gin-gonic/gin"
)

func domainStatus(t *testing.T, domain, host string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(DomainValidatorMiddleware(domain))
	router.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = host
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec.Code
}

// A domain saved as "Panel.Example.com" or with a stray space answered every
// request with 403, locking the admin out of the panel.
func TestDomainValidatorComparesHostNamesCaseInsensitively(t *testing.T) {
	tests := []struct {
		name, domain, host string
		want               int
	}{
		{"capitals in saved domain", "Panel.Example.com", "panel.example.com", http.StatusOK},
		{"space in saved domain", "panel.example.com ", "panel.example.com:2053", http.StatusOK},
		{"capitals in Host header", "panel.example.com", "PANEL.example.com", http.StatusOK},
		{"trailing dot in Host header", "panel.example.com", "panel.example.com.:443", http.StatusOK},
		{"bracketed IPv6 host", "2001:db8::1", "[2001:db8::1]:2053", http.StatusOK},
		{"other host", "panel.example.com", "evil.example.com", http.StatusForbidden},
		{"domain as a prefix", "panel.example.com", "panel.example.com.evil.net", http.StatusForbidden},
		{"empty host", "panel.example.com", "", http.StatusForbidden},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := domainStatus(t, tc.domain, tc.host); got != tc.want {
				t.Errorf("domain %q, host %q: status %d, want %d", tc.domain, tc.host, got, tc.want)
			}
		})
	}
}

func hostMismatchWarnings(host string) int {
	needle := "host=" + `"` + host + `"`
	count := 0
	for _, line := range logger.GetLogs(1000, "warning") {
		if strings.Contains(line, "Domain check failed") && strings.Contains(line, needle) {
			count++
		}
	}
	return count
}

// A Host mismatch used to be rejected with an empty 403 and no log line, which
// looked like an auth or API problem to the client and its admin.
func TestDomainValidatorLogsRejectedHostOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(DomainValidatorMiddleware("panel.example.com"))
	router.GET("/panel/api/server/status", func(c *gin.Context) { c.Status(http.StatusOK) })

	const host = "3x-ui-mismatch-test:2053"
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/panel/api/server/status", nil)
		req.Host = host
		req.RemoteAddr = "172.18.0.5:41000"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("request %d: status %d, want 403", i, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("request %d: body %q, want it empty so the domain is not revealed", i, rec.Body.String())
		}
	}

	if got := hostMismatchWarnings(host); got != 1 {
		t.Fatalf("mismatch warnings = %d, want 1 within the log interval", got)
	}
	for _, line := range logger.GetLogs(1000, "warning") {
		if strings.Contains(line, `host="`+host+`"`) {
			for _, want := range []string{`expected="panel.example.com"`, "path=/panel/api/server/status", "IP=172.18.0.5"} {
				if !strings.Contains(line, want) {
					t.Errorf("warning %q is missing %q", line, want)
				}
			}
		}
	}
}

func TestDomainValidatorDoesNotLogMatchingHost(t *testing.T) {
	const domain = "match-test.example.com"
	if got := domainStatus(t, domain, domain+":2053"); got != http.StatusOK {
		t.Fatalf("status %d, want 200", got)
	}
	if got := hostMismatchWarnings(domain + ":2053"); got != 0 {
		t.Fatalf("mismatch warnings = %d for a matching host, want 0", got)
	}
}
