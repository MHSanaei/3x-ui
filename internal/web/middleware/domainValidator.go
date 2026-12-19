// Package middleware provides HTTP middleware functions for the 3x-ui web panel,
// including domain validation utilities.
package middleware

import (
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"github.com/gin-gonic/gin"
)

// hostMismatchLogInterval is the shortest gap between two logged Host
// mismatches, so scanners probing the server address cannot flood the log.
const hostMismatchLogInterval = time.Minute

// DomainValidatorMiddleware returns a Gin middleware that validates the request domain.
// It extracts the host from the request, strips any port number, and compares it
// against the configured domain. Requests from unauthorized domains are rejected
// with HTTP 403 Forbidden status.
func DomainValidatorMiddleware(domain string) gin.HandlerFunc {
	domain = normalizeHost(domain)
	var lastLogged atomic.Int64
	return func(c *gin.Context) {
		host := c.Request.Host
		if colonIndex := strings.LastIndex(host, ":"); colonIndex != -1 {
			host, _, _ = net.SplitHostPort(c.Request.Host)
		}

		if normalizeHost(host) != domain {
			logHostMismatch(&lastLogged, c, domain)
			c.AbortWithStatus(http.StatusForbidden)
			return
		}

		c.Next()
	}
}

// logHostMismatch explains a bare 403 in the panel log only, so the configured
// domain is never shown to whoever probes the server address.
func logHostMismatch(lastLogged *atomic.Int64, c *gin.Context, domain string) {
	now := time.Now().UnixNano()
	last := lastLogged.Load()
	if last != 0 && now-last < int64(hostMismatchLogInterval) {
		return
	}
	if !lastLogged.CompareAndSwap(last, now) {
		return
	}
	ip, _, err := net.SplitHostPort(c.Request.RemoteAddr)
	if err != nil {
		ip = c.Request.RemoteAddr
	}
	logger.Warningf("Domain check failed, request rejected: host=%q expected=%q path=%s IP=%s",
		c.Request.Host, domain, c.Request.URL.Path, ip)
}

// Host names are case-insensitive and may end with the root's dot (RFC 4343, 1034).
func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}
