package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/web/locale"
)

func postParseOutboundLink(t *testing.T, link string) (success bool, msg string, obj map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("I18n", func(_ locale.I18nType, key string, _ ...string) string { return key })
		c.Next()
	})
	NewXraySettingController(engine.Group("/panel/api"))
	form := url.Values{"link": {link}}
	req := httptest.NewRequest(http.MethodPost, "/panel/api/xray/parseOutboundLink", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, req)
	var body struct {
		Success bool           `json:"success"`
		Msg     string         `json:"msg"`
		Obj     map[string]any `json:"obj"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body.String(), err)
	}
	return body.Success, body.Msg, body.Obj
}

func TestParseOutboundLinkReturnsTheTemplateOutbound(t *testing.T) {
	success, msg, obj := postParseOutboundLink(t, "trojan://p%40ss@example.com:8443?security=tls&sni=example.com#edge")
	if !success {
		t.Fatalf("parse failed: %s", msg)
	}
	server := obj["settings"].(map[string]any)["servers"].([]any)[0].(map[string]any)
	if obj["protocol"] != "trojan" || obj["tag"] != "edge" || server["address"] != "example.com" ||
		server["port"] != float64(8443) || server["password"] != "p@ss" {
		t.Fatalf("outbound = %v", obj)
	}
}

// url.Parse quotes the whole link in its error, and the response and the warning log must not.
func TestParseOutboundLinkKeepsTheLinkOutOfTheError(t *testing.T) {
	success, msg, obj := postParseOutboundLink(t, "vless://secret-uuid@exa%zzmple.com:443?type=tcp")
	if success || obj != nil {
		t.Fatalf("a malformed link parsed: %v", obj)
	}
	if strings.Contains(msg, "secret-uuid") || !strings.Contains(msg, `invalid URL escape "%zz"`) {
		t.Fatalf("msg = %q, want the parse error without the link", msg)
	}
}
