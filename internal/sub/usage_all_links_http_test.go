package sub

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// The usage marker appears once per subscription, on the first link, unless the
// switch is on; the info node keeps it off the links. Checked on all three formats.
func TestUsageOnAllLinksInRawJSONAndClashBodies(t *testing.T) {
	const marker = "📶"
	const stream = `{"network":"tcp","security":"none"}`
	gin.SetMode(gin.TestMode)

	cases := []struct {
		name  string
		usage string
		info  string
		want  map[string]int
	}{
		// Clash lists each proxy name twice (proxies and the group); the info node is
		// a status entry of its own and carries the marker once.
		{"off", "false", "false", map[string]int{"/sub/s1": 1, "/json/s1": 1, "/clash/s1": 2}},
		{"on", "true", "false", map[string]int{"/sub/s1": 2, "/json/s1": 2, "/clash/s1": 4}},
		{"on with the info node", "true", "true", map[string]int{"/sub/s1": 1, "/json/s1": 1, "/clash/s1": 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			seedSubInbound(t, "s1", "a", 4601, 1, stream)
			seedSubInbound(t, "s1", "b", 4602, 2, stream)
			db := database.GetDB()
			for key, value := range map[string]string{"subShowUsageOnAllLinks": tc.usage, "subInfoNodeEnable": tc.info} {
				if err := db.Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
					t.Fatal(err)
				}
			}
			service.InvalidateSettingsCache()

			router := gin.New()
			controller := NewSUBController(router.Group("/"),
				WithSUBJsonEnabled(true),
				WithSUBClashEnabled(true),
				WithSUBEncryption(false),
				WithSUBRemarkTemplate("{{INBOUND}}|"+marker+"{{STATUS_EMOJI}}"),
			)
			defer controller.Close()

			for _, path := range []string{"/sub/s1", "/json/s1", "/clash/s1"} {
				req := httptest.NewRequest(http.MethodGet, "http://sub.example.com"+path, nil)
				resp := httptest.NewRecorder()
				router.ServeHTTP(resp, req)
				if resp.Code != http.StatusOK {
					t.Fatalf("%s status = %d; body=%s", path, resp.Code, resp.Body.String())
				}
				body := resp.Body.String()
				if decoded, err := url.PathUnescape(body); err == nil {
					body = decoded
				}
				if got := strings.Count(body, marker); got != tc.want[path] {
					t.Fatalf("%s carries the usage marker %d times, want %d; body=%s", path, got, tc.want[path], body)
				}
			}
		})
	}
}
