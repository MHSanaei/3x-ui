package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
)

func TestWithServerBasePath(t *testing.T) {
	spec := []byte(`{"openapi":"3.0.3","info":{"title":"x"},"servers":[{"url":"/","description":"old"}],"paths":{"/p":{"get":{"summary":"s"}}}}`)

	out, err := withServerBasePath(spec, "/test/")
	if err != nil {
		t.Fatalf("withServerBasePath: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}

	servers, ok := doc["servers"].([]any)
	if !ok || len(servers) != 1 {
		t.Fatalf("servers = %v, want one entry", doc["servers"])
	}
	srv, _ := servers[0].(map[string]any)
	if srv["url"] != "/test" {
		t.Errorf("server url = %v, want /test (trailing slash trimmed)", srv["url"])
	}

	if doc["openapi"] != "3.0.3" {
		t.Errorf("openapi field not preserved: %v", doc["openapi"])
	}
	if _, ok := doc["paths"].(map[string]any)["/p"]; !ok {
		t.Errorf("paths content not preserved verbatim")
	}
}

func TestWithServerBasePathInvalidJSON(t *testing.T) {
	if _, err := withServerBasePath([]byte("not json"), "/test/"); err == nil {
		t.Errorf("expected error on invalid spec, got nil")
	}
}

func TestPWAHeadInjectionUsesRuntimeBasePath(t *testing.T) {
	tests := []struct {
		name     string
		basePath string
		wantPath string
	}{
		{name: "root", basePath: "/", wantPath: "/manifest.webmanifest"},
		{name: "secret path", basePath: "panel-secret", wantPath: "/panel-secret/manifest.webmanifest"},
		{name: "trailing slash", basePath: "/panel-secret/", wantPath: "/panel-secret/manifest.webmanifest"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			head := string(pwaHeadInjection(test.basePath, "login.html"))
			if !strings.Contains(head, `href="`+test.wantPath+`"`) {
				t.Fatalf("manifest URL = %q, want %q", head, test.wantPath)
			}
			if !strings.Contains(head, `src="`+strings.Replace(test.wantPath, "manifest.webmanifest", "pwa-register.js", 1)+`"`) {
				t.Fatalf("registration URL = %q", head)
			}
		})
	}
}

func TestPWAHeadInjectionSkipsSubscriptionPage(t *testing.T) {
	if got := pwaHeadInjection("/panel-secret/", "subpage.html"); got != nil {
		t.Fatalf("subpage injection = %q, want nil", got)
	}
}

func TestServeDistPageEscapesInlineScriptAndAssetAttributes(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldDistFS := distFS
	SetDistFS(fstest.MapFS{
		"dist/index.html": {Data: []byte(`<!doctype html><html><head><link rel="stylesheet" href="/assets/app.css"><script type="module" src="/assets/app.js"></script></head><body></body></html>`)},
		"dist/login.html": {Data: []byte(`<!doctype html><html><head><link rel="stylesheet" href="/assets/login.css"><script type="module" src="/assets/login.js"></script></head><body></body></html>`)},
	})
	t.Cleanup(func() { SetDistFS(oldDistFS) })

	const hostileBase = `/a"</script><img/src=x>&/`
	const wantJS = `window.X_UI_BASE_PATH="/a\"\u003c/script\u003e\u003cimg/src=x\u003e\u0026/"`
	const wantEscAttr = `/a&#34;&lt;/script&gt;&lt;img/src=x&gt;&amp;/`

	for _, page := range []string{"index.html", "login.html"} {
		t.Run(page, func(t *testing.T) {
			engine := gin.New()
			engine.Use(sessions.Sessions("3x-ui", cookie.NewStore([]byte("dist-escape-test-secret"))))
			engine.GET("/", func(c *gin.Context) {
				c.Set("base_path", hostileBase)
				serveDistPage(c, http.StatusOK, page)
			})

			w := httptest.NewRecorder()
			engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", w.Code)
			}
			body := w.Body.String()
			if !strings.Contains(body, wantJS) {
				t.Fatalf("body missing escaped JS basePath %q:\n%s", wantJS, body)
			}
			if strings.Contains(body, `</script><img`) {
				t.Fatalf("body contains unescaped </script> breakout:\n%s", body)
			}
			if !strings.Contains(body, `href="`+wantEscAttr+`assets/`) {
				t.Fatalf("body missing HTML-escaped href attribute:\n%s", body)
			}
			if !strings.Contains(body, `src="`+wantEscAttr+`assets/`) {
				t.Fatalf("body missing HTML-escaped src attribute:\n%s", body)
			}
		})
	}
}
