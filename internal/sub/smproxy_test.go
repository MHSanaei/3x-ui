package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/smproxy"
)

func TestSMProxyAgentAndHeaderIsolation(t *testing.T) {
	for _, tc := range []struct {
		ua   string
		want bool
	}{
		{"SMProxy/3.0.16/665-Android", true},
		{"smproxy/0.1.13/13-BrowserFirefox", true},
		{"SMProxy/3.0.16/665-AndroidTV", true},
		{"SMProxy/3.0.83/518-iOS", true},
		{"SMProxy/3.0.83/518-macOS", true},
		{"SMProxy/3.0.83/518-tvOS", true},
		{"SMProxy/2.0.86/438-Windows", true},
		{"SMProxy/2.0.86/438-Linux", true},
		{"Happ/4.0 SMProxy/3.0", false},
		{"Mozilla/5.0", false},
		{"NotSMProxy/1", false},
	} {
		t.Run(tc.ua, func(t *testing.T) {
			if IsSMProxyClient(tc.ua) != tc.want {
				t.Fatal("wrong UA classification")
			}
			for _, enabled := range []bool{false, true} {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodGet, "/sub/synthetic", nil)
				c.Request.Header.Set("User-Agent", tc.ua)
				cfg := SMProxyConfig{AutoDetect: enabled, Headers: []smproxy.Header{{Name: "s-providerid", Value: "operator-id"}, {Name: "s-hide-protocol", Value: "0"}}}
				ApplySMProxyHeaders(c, cfg)
				if (w.Header().Get("s-providerid") != "") != (tc.want && enabled) {
					t.Fatal("headers reached another app or opt-out")
				}
			}
		})
	}
}

func TestSMProxyHTTPSubscriptionAndPublicImport(t *testing.T) {
	initSubDB(t)
	seedInfoEndpointSub(t, "smproxy-sub", "smproxy@synthetic")
	headers, err := smproxy.ParseHeaders(`[{"name":"s-providerid","value":"operator-id"},{"name":"s-dns","value":"off"},{"name":"profile-description","value":"Synthetic description"}]`)
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	NewSUBController(router.Group("/"), WithSUBSMProxyConfig(SMProxyConfig{AutoDetect: true, LinkEnable: true, Headers: headers}))
	for _, ua := range []string{"SMProxy/3.0.16/665-Android", "Happ/4.0/Android"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/sub/smproxy-sub", nil)
		req.Header.Set("User-Agent", ua)
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("subscription status %d", w.Code)
		}
		if (w.Header().Get("s-providerid") != "") != IsSMProxyClient(ua) {
			t.Fatal("wrong app received SMProxy headers")
		}
		if w.Header().Get("Subscription-Userinfo") == "" {
			t.Fatal("standard quota metadata missing")
		}
	}
	for _, query := range []string{"?format=info", "?format=info&smproxy=crypt2"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sub/smproxy-sub"+query, nil))
		var info map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &info) != nil {
			t.Fatal("info delivery failed")
		}
		link, _ := info["smproxyEncryptedLink"].(string)
		if strings.Contains(query, "crypt2") {
			if !strings.HasPrefix(link, "smproxy://crypt2/") {
				t.Fatal("explicit encrypted import missing")
			}
		} else if link != "" {
			t.Fatal("encryption is not opt-in")
		}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sub/missing?format=info&smproxy=crypt2", nil))
	if w.Code != 404 {
		t.Fatal("invalid subscription token accepted")
	}
}

func TestSMProxyHTTPHonorsHwidLimit(t *testing.T) {
	router, subID := initHwidSubRouter(t, 1, WithSUBSMProxyConfig(SMProxyConfig{AutoDetect: true}))
	for _, tc := range []struct {
		name, hwid, header string
		status             int
	}{
		{"missing", "", "X-Hwid-Not-Supported", http.StatusNotFound},
		{"first", "synthetic-device-one", "X-Hwid-Active", http.StatusOK},
		{"same", "synthetic-device-one", "X-Hwid-Active", http.StatusOK},
		{"second", "synthetic-device-two", "X-Hwid-Max-Devices-Reached", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/sub/"+subID, nil)
			req.Header.Set("User-Agent", "SMProxy/3.0.16/665-Android")
			req.Header.Set("X-HWID", tc.hwid)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tc.status || w.Header().Get(tc.header) != "true" {
				t.Fatalf("HWID gate: status=%d headers=%v", w.Code, w.Header())
			}
		})
	}
}
