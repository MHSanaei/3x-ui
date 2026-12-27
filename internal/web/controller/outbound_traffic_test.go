package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestOutboundTrafficAPIPinsSavedProxy(t *testing.T) {
	engine := newNodeCredentialTestEngine(t)
	NewXraySettingController(engine.Group("/panel/api"))
	const template = `{"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"edge","protocol":"socks","settings":{"address":"192.0.2.15","port":1080,"user":"test","pass":"private-value"}}]}`
	if err := new(service.XraySettingService).SaveXraySetting(template); err != nil {
		t.Fatal(err)
	}
	request := func(method, body string) string {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/panel/api/xray/trafficChecks", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(w, r)
		result := w.Body.String()
		if w.Code != http.StatusOK || strings.Contains(result, "private-value") || strings.Contains(result, "192.0.2.15") {
			t.Fatalf("unsafe or unsuccessful response, status %d", w.Code)
		}
		return result
	}
	if result := request(http.MethodPost, `{"tag":"edge","trafficCheckInterval":60,"trafficFailureThreshold":2}`); !strings.Contains(result, `"success":true`) {
		t.Fatal(result)
	}
	for _, body := range []string{
		`{"tag":"edge","trafficFailureThreshold":1}`,
		`{"tag":"edge","trafficCheckInterval":59,"trafficFailureThreshold":1}`,
		`{"tag":"edge","trafficCheckInterval":60,"trafficFailureThreshold":11}`,
		`{"tag":"direct","trafficCheckInterval":60,"trafficFailureThreshold":2}`,
	} {
		if result := request(http.MethodPost, body); !strings.Contains(result, `"success":false`) {
			t.Fatalf("accepted invalid change %s: %s", body, result)
		}
	}
	result := request(http.MethodGet, "")
	for _, part := range []string{`"trafficCheckInterval":60`, `"trafficFailureThreshold":2`, `"tag":"edge"`, `"status":"unknown"`} {
		if !strings.Contains(result, part) {
			t.Fatalf("missing %s in %s", part, result)
		}
	}
	if result := request(http.MethodPost, `{"tag":"edge","trafficCheckInterval":0,"trafficFailureThreshold":2}`); !strings.Contains(result, `"success":true`) {
		t.Fatal(result)
	}
	if result := request(http.MethodGet, ""); !strings.Contains(result, `"trafficCheckInterval":0`) || strings.Contains(result, `"trafficCheck":`) {
		t.Fatal(result)
	}
}
