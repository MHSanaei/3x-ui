// Package middleware provides HTTP middleware functions for the 3x-ui web panel,
// including domain validation utilities.
package middleware

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/clientip"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"

	"github.com/gin-gonic/gin"
)

// hostMismatchLogInterval is the shortest gap between two logged Host
// mismatches, so scanners probing the server address cannot flood the log.
const hostMismatchLogInterval = time.Minute

// maxLoggedValueLen caps the client-controlled host and path in the mismatch
// warning, so one request cannot write a huge entry to the log.
const maxLoggedValueLen = 200

// DomainValidatorMiddleware returns a Gin middleware that validates the request domain.
// It extracts the host from the request, strips any port number, and compares it
// against the configured domain. Requests from unauthorized domains are rejected
// with HTTP 403 Forbidden status. trustedProxyCIDRs is used to resolve the client
// address that the rejection is logged with.
func DomainValidatorMiddleware(domain, trustedProxyCIDRs string) gin.HandlerFunc {
	domain = normalizeHost(domain)
	limiter := newLogLimiter(hostMismatchLogInterval)
	return func(c *gin.Context) {
		host := c.Request.Host
		if literal, ok := bracketedIPv6(host); ok {
			host = literal
		} else if colonIndex := strings.LastIndex(host, ":"); colonIndex != -1 {
			host, _, _ = net.SplitHostPort(c.Request.Host)
		}

		if normalizeHost(host) != domain {
			if limiter.allow() {
				logHostMismatch(c, domain, trustedProxyCIDRs)
			}
			c.AbortWithStatus(http.StatusForbidden)
			return
		}

		c.Next()
	}
}

// bracketedIPv6 unwraps "[2001:db8::1]", the Host a browser sends for an IPv6
// literal on the scheme's default port. Brackets around anything else are refused.
func bracketedIPv6(host string) (string, bool) {
	if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
		return "", false
	}
	literal := host[1 : len(host)-1]
	addr, err := netip.ParseAddr(literal)
	return literal, err == nil && addr.Is6()
}

// logLimiter lets at most one event through per interval. It measures time on
// the monotonic clock, so a wall-clock change cannot silence it.
type logLimiter struct {
	start    time.Time
	interval time.Duration
	last     atomic.Int64 // offset from start of the last allowed event
}

func newLogLimiter(interval time.Duration) *logLimiter {
	l := &logLimiter{start: time.Now(), interval: interval}
	l.last.Store(-int64(interval))
	return l
}

func (l *logLimiter) allow() bool {
	now := int64(time.Since(l.start))
	last := l.last.Load()
	if now-last < int64(l.interval) {
		return false
	}
	return l.last.CompareAndSwap(last, now)
}

// logHostMismatch explains a bare 403 in the panel log only, so the configured
// domain is never shown to whoever probes the server address. The host and path
// come from the client, so they are quoted and shortened before logging.
func logHostMismatch(c *gin.Context, domain, trustedProxyCIDRs string) {
	ip := clientip.Resolve(c.Request.RemoteAddr, c.GetHeader("X-Real-IP"), c.GetHeader("X-Forwarded-For"), trustedProxyCIDRs)
	logger.Warningf("Domain check failed, request rejected: host=%q expected=%q path=%q IP=%s",
		truncateForLog(c.Request.Host), domain, truncateForLog(c.Request.URL.Path), ip)
}

func truncateForLog(s string) string {
	if len(s) <= maxLoggedValueLen {
		return s
	}
	return s[:maxLoggedValueLen] + "..."
}

// Host names are case-insensitive and may end with the root's dot (RFC 4343, 1034).
func normalizeHost(host string) string {
	return common.NormalizeHostForCompare(host)
}
