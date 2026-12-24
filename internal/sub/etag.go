package sub

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// bodyETag returns a strong validator over the exact response bytes.
func bodyETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// ifNoneMatchMatches implements RFC 9110 weak comparison for If-None-Match.
func ifNoneMatchMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	current := strings.TrimPrefix(strings.TrimSpace(etag), "W/")
	for len(header) > 0 {
		header = strings.TrimLeft(header, " \t")
		if strings.HasPrefix(header, ",") {
			header = header[1:]
			continue
		}
		if strings.HasPrefix(header, "*") {
			rest := strings.TrimLeft(header[1:], " \t")
			if rest == "" || strings.HasPrefix(rest, ",") {
				return true
			}
		}
		header = strings.TrimPrefix(header, "W/")
		if len(header) == 0 || header[0] != '"' {
			comma := strings.IndexByte(header, ',')
			if comma < 0 {
				return false
			}
			header = header[comma+1:]
			continue
		}
		end := strings.IndexByte(header[1:], '"')
		if end < 0 {
			return false
		}
		tag := header[:end+2]
		rest := header[end+2:]
		if rest != "" && rest[0] != ',' && rest[0] != ' ' && rest[0] != '\t' {
			comma := strings.IndexByte(rest, ',')
			if comma < 0 {
				return false
			}
			header = rest[comma+1:]
			continue
		}
		header = rest
		if tag == current {
			return true
		}
	}
	return false
}

// writeSubscriptionBody adds a strong ETag and serves 304 for a matching If-None-Match.
func writeSubscriptionBody(c *gin.Context, contentType string, body []byte) {
	etag := bodyETag(body)
	c.Header("ETag", etag)
	if c.Request != nil && ifNoneMatchMatches(strings.Join(c.Request.Header.Values("If-None-Match"), ", "), etag) {
		c.Status(http.StatusNotModified)
		return
	}
	c.Data(http.StatusOK, contentType, body)
}
