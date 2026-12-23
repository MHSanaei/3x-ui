package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"github.com/gin-gonic/gin"
)

func domainStatus(t *testing.T, domain, host string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(DomainValidatorMiddleware(domain, ""))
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
		{"IPv6 host on the scheme's default port", "2001:db8::1", "[2001:db8::1]", http.StatusOK},
		{"expanded domain matches compressed host", "2001:0db8:0:0:0:0:0:1", "[2001:db8::1]", http.StatusOK},
		{"expanded host matches compressed domain", "2001:db8::1", "[2001:0DB8:0:0:0:0:0:1]", http.StatusOK},
		{"expanded host with port matches compressed domain", "2001:db8::1", "[2001:0db8::1]:2053", http.StatusOK},
		{"mixed-case IPv6 host", "2001:db8::1", "[2001:DB8::1]", http.StatusOK},
		{"other IPv6 host without a port", "2001:db8::1", "[2001:db8::2]", http.StatusForbidden},
		{"other expanded IPv6 host", "2001:db8::1", "[2001:0db8::2]", http.StatusForbidden},
		{"IPv4-mapped IPv6 matches itself", "::ffff:192.0.2.1", "[::ffff:192.0.2.1]", http.StatusOK},
		{"expanded IPv4-mapped IPv6 matches", "::ffff:192.0.2.1", "[0:0:0:0:0:ffff:192.0.2.1]", http.StatusOK},
		{"IPv4-mapped IPv6 does not match IPv4", "::ffff:192.0.2.1", "192.0.2.1", http.StatusForbidden},
		{"IPv4 does not match IPv4-mapped IPv6", "192.0.2.1", "[::ffff:192.0.2.1]", http.StatusForbidden},
		{"IPv4 with port", "192.0.2.10", "192.0.2.10:2053", http.StatusOK},
		{"IPv4 without port", "192.0.2.10", "192.0.2.10", http.StatusOK},
		{"zoned IPv6 host does not match bare IPv6", "2001:db8::1", "[2001:db8::1%eth0]", http.StatusForbidden},
		{"unclosed IPv6 bracket", "2001:db8::1", "[2001:db8::1", http.StatusForbidden},
		{"stray closing IPv6 bracket", "2001:db8::1", "2001:db8::1]", http.StatusForbidden},
		{"double-bracketed IPv6", "2001:db8::1", "[[2001:db8::1]]", http.StatusForbidden},
		{"malformed IPv6 literal", "2001:db8::1", "[2001:db8::zz]", http.StatusForbidden},
		{"brackets around a name", "panel.example.com", "[panel.example.com]", http.StatusForbidden},
		{"brackets around an IPv4 address", "192.0.2.10", "[192.0.2.10]", http.StatusForbidden},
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
	router.Use(DomainValidatorMiddleware("panel.example.com", ""))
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
			for _, want := range []string{`expected="panel.example.com"`, `path="/panel/api/server/status"`, "IP=172.18.0.5"} {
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

func hostMismatchWarning(t *testing.T, hostPrefix string) string {
	t.Helper()
	for _, line := range logger.GetLogs(1000, "warning") {
		if strings.Contains(line, "Domain check failed") && strings.Contains(line, `host="`+hostPrefix) {
			return line
		}
	}
	t.Fatalf("no mismatch warning for host %q", hostPrefix)
	return ""
}

// The host and path come from whoever reaches the server, so they are quoted
// and shortened: a %0A in the path must not start a forged log line, and a
// huge path or Host header must not become a huge log entry.
func TestDomainValidatorEscapesAndCapsLoggedValues(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(DomainValidatorMiddleware("panel.example.com", ""))
	router.NoRoute(func(c *gin.Context) { c.Status(http.StatusOK) })

	const hostPrefix = "escape-test-"
	req := httptest.NewRequest(http.MethodGet, "/x%0A2026/01/01%2000:00:00%20forged"+strings.Repeat("p", 5000), nil)
	req.Host = hostPrefix + strings.Repeat("h", 5000)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}

	line := hostMismatchWarning(t, hostPrefix)
	if strings.ContainsAny(line, "\r\n") {
		t.Fatalf("a newline from the path reached the log: %q", line)
	}
	if !strings.Contains(line, `path="/x\n2026/01/01 00:00:00 forged`) {
		t.Errorf("warning %q does not quote the path", line)
	}
	if len(line) > 2*maxLoggedValueLen+200 {
		t.Errorf("warning is %d bytes long, want host and path capped", len(line))
	}
}

// Behind a local reverse proxy the peer is always 127.0.0.1, so the logged
// address must come from the forwarded headers, but only from a trusted proxy.
func TestDomainValidatorLogsResolvedClientIP(t *testing.T) {
	tests := []struct {
		name, host, remoteAddr, want string
	}{
		{"trusted proxy", "proxy-trusted.example.net", "127.0.0.1:50000", "IP=203.0.113.9"},
		{"untrusted peer", "proxy-untrusted.example.net", "198.51.100.7:50000", "IP=198.51.100.7"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(DomainValidatorMiddleware("panel.example.com", "127.0.0.1/32"))
			router.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Host = tc.host
			req.RemoteAddr = tc.remoteAddr
			req.Header.Set("X-Forwarded-For", "203.0.113.9")
			router.ServeHTTP(httptest.NewRecorder(), req)

			if line := hostMismatchWarning(t, tc.host); !strings.Contains(line, tc.want) {
				t.Errorf("warning %q is missing %q", line, tc.want)
			}
		})
	}
}

func TestLogLimiterAllowsOneEventPerInterval(t *testing.T) {
	limiter := newLogLimiter(50 * time.Millisecond)
	if !limiter.allow() {
		t.Fatal("first event was not allowed")
	}
	if limiter.allow() {
		t.Fatal("second event inside the interval was allowed")
	}
	time.Sleep(60 * time.Millisecond)
	if !limiter.allow() {
		t.Fatal("event after the interval was not allowed")
	}
}
