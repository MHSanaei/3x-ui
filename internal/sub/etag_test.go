package sub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func expectedBodyETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

func etagTestRouter() *gin.Engine {
	return newSubscriptionTestRouter(subscriptionTestRouterConfig{
		clashAutoDetect:    true,
		jsonAutoDetect:     true,
		jsonUserAgentRegex: `(?i)jsonclient([ /]|$)`,
	})
}

func etagRequest(router *gin.Engine, method, path, userAgent, ifNoneMatch string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://sub.example.com"+path, nil)
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	if ifNoneMatch != "" {
		req.Header.Set("If-None-Match", ifNoneMatch)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func seedETagSub(t *testing.T) *model.Inbound {
	t.Helper()
	seedSubDB(t)
	ib := seedSubProtocolInbound(t, "s1", "etag", 4480, 1, `{"network":"tcp","security":"none"}`, model.VMESS)
	if err := database.GetDB().Create(&xray.ClientTraffic{
		Email: "etag@e", Enable: true, Up: 10, Down: 20, Total: 1000,
	}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
	return ib
}

func TestSubscriptionBodiesETagAnd304(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name      string
		path      string
		userAgent string
	}{
		{name: "raw links", path: "/sub/s1", userAgent: "GenericClient/1.0"},
		{name: "loon", path: "/sub/s1?format=loon", userAgent: "Loon/3.0"},
		{name: "json", path: "/json/s1"},
		{name: "json raw view", path: "/json/s1?view=raw"},
		{name: "clash", path: "/clash/s1"},
		{name: "clash raw view", path: "/clash/s1?view=raw"},
		{name: "mihomo", path: "/mihomo/s1"},
		{name: "clash legacy", path: "/clash-legacy/s1"},
		{name: "auto clash via sub", path: "/sub/s1", userAgent: "Clash-Verge/v2.4.2"},
		{name: "auto json via sub", path: "/sub/s1", userAgent: "JsonClient/1.6.32"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedETagSub(t)
			router := etagTestRouter()

			first := etagRequest(router, http.MethodGet, tc.path, tc.userAgent, "")
			if first.Code != http.StatusOK {
				t.Fatalf("initial GET status = %d, want 200; body=%s", first.Code, first.Body.String())
			}
			body := first.Body.Bytes()
			if len(body) == 0 {
				t.Fatal("initial GET returned an empty body")
			}
			etag := first.Header().Get("ETag")
			if want := expectedBodyETag(body); etag != want {
				t.Fatalf("ETag = %q, want %q", etag, want)
			}
			if got := first.Header().Get("Subscription-Userinfo"); !strings.Contains(got, "upload=10; download=20; total=1000") {
				t.Fatalf("initial Subscription-Userinfo = %q", got)
			}

			// Shift usage into the total so TRAFFIC_LEFT (and the body) stays
			// identical while Subscription-Userinfo must still refresh.
			if err := database.GetDB().Model(&xray.ClientTraffic{}).
				Where("email = ?", "etag@e").Updates(map[string]any{"up": 11, "total": 1001}).Error; err != nil {
				t.Fatalf("update traffic: %v", err)
			}

			second := etagRequest(router, http.MethodGet, tc.path, tc.userAgent, etag)
			if second.Code != http.StatusNotModified {
				t.Fatalf("conditional GET status = %d, want 304; body=%s", second.Code, second.Body.String())
			}
			if second.Body.Len() != 0 {
				t.Fatalf("304 body = %q, want empty", second.Body.String())
			}
			if got := second.Header().Get("ETag"); got != etag {
				t.Fatalf("304 ETag = %q, want %q", got, etag)
			}
			if got := second.Header().Get("Subscription-Userinfo"); got != "upload=11; download=20; total=1001; expire=0" {
				t.Fatalf("304 Subscription-Userinfo = %q, want fresh traffic values", got)
			}
			if got := second.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
				t.Fatalf("304 Cache-Control = %q, want no-store preserved", got)
			}
			if got := second.Header().Get("Profile-Update-Interval"); got != "12" {
				t.Fatalf("304 Profile-Update-Interval = %q, want 12", got)
			}
			if strings.HasPrefix(tc.path, "/sub/") && !strings.Contains(second.Header().Get("Vary"), "User-Agent") {
				t.Fatalf("304 Vary = %q, want User-Agent preserved", second.Header().Get("Vary"))
			}

			stale := etagRequest(router, http.MethodGet, tc.path, tc.userAgent, `"stale"`)
			if stale.Code != http.StatusOK {
				t.Fatalf("stale ETag GET status = %d, want 200", stale.Code)
			}
			if got := stale.Header().Get("Subscription-Userinfo"); got != "upload=11; download=20; total=1001; expire=0" {
				t.Fatalf("stale GET Subscription-Userinfo = %q, want fresh traffic values", got)
			}
			if got := stale.Header().Get("ETag"); got != etag {
				t.Fatalf("stale GET ETag = %q, want %q", got, etag)
			}
		})
	}
}

func TestSubscriptionIfNoneMatchForms(t *testing.T) {
	gin.SetMode(gin.TestMode)
	seedETagSub(t)
	router := etagTestRouter()

	first := etagRequest(router, http.MethodGet, "/json/s1", "", "")
	if first.Code != http.StatusOK {
		t.Fatalf("initial GET status = %d, body=%s", first.Code, first.Body.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("initial GET missing ETag")
	}

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"exact", etag, http.StatusNotModified},
		{"weak", "W/" + etag, http.StatusNotModified},
		{"list with another tag", `"other", ` + etag, http.StatusNotModified},
		{"weak list member", `"other", W/` + etag, http.StatusNotModified},
		{"quoted comma list", `"a,b", ` + etag, http.StatusNotModified},
		{"padded list", "\t\"other\" ,  " + etag + " ", http.StatusNotModified},
		{"star", "*", http.StatusNotModified},
		{"star in list", `"other", *`, http.StatusNotModified},
		{"stale", `"other"`, http.StatusOK},
		{"weak stale", `W/"other"`, http.StatusOK},
		{"lowercase weak", "w/" + etag, http.StatusOK},
		{"tag with junk suffix", etag + "junk", http.StatusOK},
		{"unterminated quote", `"` + strings.Trim(etag, `"`), http.StatusOK},
		{"unquoted", strings.Trim(etag, `"`), http.StatusOK},
		{"empty", "", http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := etagRequest(router, http.MethodGet, "/json/s1", "", tc.header)
			if rec.Code != tc.want {
				t.Fatalf("If-None-Match %q: status = %d, want %d", tc.header, rec.Code, tc.want)
			}
			if tc.want == http.StatusNotModified && rec.Body.Len() != 0 {
				t.Fatalf("304 body = %q, want empty", rec.Body.String())
			}
		})
	}

	t.Run("multiple header lines", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://sub.example.com/json/s1", nil)
		req.Header.Add("If-None-Match", `"other"`)
		req.Header.Add("If-None-Match", etag)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("status = %d, want 304", rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("304 body = %q, want empty", rec.Body.String())
		}
	})

	t.Run("wildcard header line", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://sub.example.com/json/s1", nil)
		req.Header.Add("If-None-Match", "*")
		req.Header.Add("If-None-Match", `"other"`)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("status = %d, want 304", rec.Code)
		}
	})
}

func TestSubscriptionRealityBodiesETagAnd304(t *testing.T) {
	gin.SetMode(gin.TestMode)
	names := make([]string, 16)
	ids := make([]string, 16)
	for i := range names {
		names[i] = fmt.Sprintf("sni%02d.example.com", i)
		ids[i] = fmt.Sprintf("%02x%02x", i, i)
	}
	namesJSON, _ := json.Marshal(names)
	idsJSON, _ := json.Marshal(ids)
	stream := fmt.Sprintf(
		`{"network":"tcp","security":"reality","realitySettings":{"serverNames":%s,"shortIds":%s,"settings":{"publicKey":"PBK","fingerprint":"chrome","spiderX":"/seed"}}}`,
		namesJSON, idsJSON,
	)
	for _, path := range []string{"/sub/s1", "/json/s1"} {
		t.Run(path, func(t *testing.T) {
			seedSubDB(t)
			seedSubProtocolInbound(t, "s1", "reality", 4481, 1, stream, model.VLESS)
			router := etagTestRouter()

			first := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", "")
			if first.Code != http.StatusOK {
				t.Fatalf("initial GET status = %d, body=%s", first.Code, first.Body.String())
			}
			etag := first.Header().Get("ETag")
			if etag == "" {
				t.Fatal("initial GET missing ETag")
			}
			second := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", etag)
			if second.Code != http.StatusNotModified {
				t.Fatalf("conditional GET status = %d, want 304; body=%s", second.Code, second.Body.String())
			}
			if second.Body.Len() != 0 {
				t.Fatalf("304 body = %q, want empty", second.Body.String())
			}
		})
	}
}

func TestSubscriptionETagChangesWithBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, path := range []string{"/sub/s1", "/json/s1", "/clash/s1"} {
		t.Run(path, func(t *testing.T) {
			ib := seedETagSub(t)
			router := etagTestRouter()

			first := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", "")
			if first.Code != http.StatusOK {
				t.Fatalf("initial GET status = %d, body=%s", first.Code, first.Body.String())
			}
			firstETag := first.Header().Get("ETag")
			if firstETag == "" {
				t.Fatal("initial GET missing ETag")
			}

			if err := database.GetDB().Model(&model.Inbound{}).
				Where("id = ?", ib.Id).Update("remark", "renamed").Error; err != nil {
				t.Fatalf("update inbound remark: %v", err)
			}

			changed := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", firstETag)
			if changed.Code != http.StatusOK {
				t.Fatalf("changed body status = %d, want 200", changed.Code)
			}
			if changed.Body.String() == first.Body.String() {
				t.Fatal("updating inbound remark did not change the body")
			}
			secondETag := changed.Header().Get("ETag")
			if secondETag == "" || secondETag == firstETag {
				t.Fatalf("ETag after body change = %q, want a new non-empty tag (was %q)", secondETag, firstETag)
			}
			if want := expectedBodyETag(changed.Body.Bytes()); secondETag != want {
				t.Fatalf("ETag after body change = %q, want %q", secondETag, want)
			}

			again := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", secondETag)
			if again.Code != http.StatusNotModified {
				t.Fatalf("new ETag conditional GET status = %d, want 304", again.Code)
			}
		})
	}
}

func TestSubscriptionHeadETag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	seedETagSub(t)
	router := etagTestRouter()

	for _, path := range []string{"/sub/s1", "/json/s1", "/clash/s1"} {
		t.Run(path, func(t *testing.T) {
			get := etagRequest(router, http.MethodGet, path, "GenericClient/1.0", "")
			if get.Code != http.StatusOK {
				t.Fatalf("GET status = %d, want 200", get.Code)
			}
			getETag := get.Header().Get("ETag")
			if getETag == "" {
				t.Fatal("GET response missing ETag")
			}
			first := etagRequest(router, http.MethodHead, path, "GenericClient/1.0", "")
			if first.Code != http.StatusOK {
				t.Fatalf("HEAD status = %d, want 200", first.Code)
			}
			if got := first.Header().Get("ETag"); got != getETag {
				t.Fatalf("HEAD ETag = %q, want GET ETag %q", got, getETag)
			}
			second := etagRequest(router, http.MethodHead, path, "GenericClient/1.0", getETag)
			if second.Code != http.StatusNotModified {
				t.Fatalf("conditional HEAD status = %d, want 304", second.Code)
			}
			if second.Body.Len() != 0 {
				t.Fatalf("conditional HEAD body = %q, want empty", second.Body.String())
			}
			if got := second.Header().Get("Subscription-Userinfo"); got == "" {
				t.Fatal("conditional HEAD missing Subscription-Userinfo")
			}
		})
	}
}

func TestNonBodySubscriptionResponsesHaveNoETag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	seedETagSub(t)
	router := etagTestRouter()

	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	cases := []struct {
		name       string
		path       string
		accept     string
		wantStatus int
	}{
		{name: "html page", path: "/sub/s1", accept: "text/html", wantStatus: http.StatusOK},
		{name: "info endpoint", path: "/sub/s1?format=info", wantStatus: http.StatusOK},
		{name: "hwid status", path: "/sub/s1/hwid-status", wantStatus: http.StatusOK},
		{name: "missing subscription", path: "/sub/missing", wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://sub.example.com"+tc.path, nil)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			req.Header.Set("If-None-Match", "*")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if got := rec.Header().Get("ETag"); got != "" {
				t.Fatalf("ETag = %q, want none on %s (status %d)", got, tc.name, rec.Code)
			}
		})
	}
}

func TestHwidRejectionResponseHasNoETag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router, subID := initHwidSubRouter(t, 1, WithSUBEncryption(false))
	if err := database.GetDB().Create(&model.Setting{Key: "subHwidRejectWithConfig", Value: "true"}).Error; err != nil {
		t.Fatal(err)
	}

	first := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", "203.0.113.10")
	if first.Code != http.StatusOK {
		t.Fatalf("HWID rejection status = %d, want 200; body=%s", first.Code, first.Body.String())
	}
	if got := first.Header().Get("ETag"); got != "" {
		t.Fatalf("HWID rejection ETag = %q, want none", got)
	}

	req := httptest.NewRequest(http.MethodGet, "http://sub.example.com/sub/"+subID, nil)
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Set("X-Forwarded-For", "203.0.113.11")
	req.Header.Set("If-None-Match", "*")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("conditional HWID rejection = %d body=%q, want 200 with replacement body", rec.Code, rec.Body.String())
	}
}

func TestConditionalGet304CountsForLeakDetection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var events []eventbus.Event
	detector := newUnthrottledLeakDetector(2, 24*time.Hour)
	router, subID := initHwidSubRouter(t, 0, leakOptions(detector, func(e eventbus.Event) { events = append(events, e) })...)

	// Prime the ETag from an unresolvable client address so only 304s count.
	prime := leakRequest(t, router, http.MethodGet, "/sub/"+subID, "", "", "", "bad")
	if prime.Code != http.StatusOK {
		t.Fatalf("prime GET status = %d, body=%s", prime.Code, prime.Body.String())
	}
	etag := prime.Header().Get("ETag")
	if etag == "" {
		t.Fatal("prime GET missing ETag")
	}
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodHead, "http://sub.example.com/sub/"+subID, nil)
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", 10+i))
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("conditional HEAD status = %d, want 304", rec.Code)
		}
	}
	if len(events) != 0 {
		t.Fatalf("leak events from HEAD 304 requests = %d, want 0", len(events))
	}
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "http://sub.example.com/sub/"+subID, nil)
		req.RemoteAddr = "127.0.0.1:45678"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d", 10+i))
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("conditional GET status = %d, want 304; body=%s", rec.Code, rec.Body.String())
		}
	}
	if len(events) != 1 {
		t.Fatalf("leak events from 304 requests = %d, want 1", len(events))
	}
}

func TestConditionalGet304RecordsSubscriptionFetch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubFetchDB(t)
	seedSubInbound(t, "sub-etag", "etag-fetch", 9441, 0, wsTLSStream)
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{Email: "etag-fetch@e", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	router := etagTestRouter()

	first := etagRequest(router, http.MethodGet, "/sub/sub-etag", "", "")
	if first.Code != http.StatusOK {
		t.Fatalf("initial GET status = %d, body=%s", first.Code, first.Body.String())
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("initial GET missing ETag")
	}
	service.StopTrafficWriter()
	var traffic xray.ClientTraffic
	if err := db.Where("email = ?", "etag-fetch@e").First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if traffic.LastSubFetch == 0 {
		t.Fatal("200 GET did not record LastSubFetch")
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "etag-fetch@e").
		Update("last_sub_fetch", 0).Error; err != nil {
		t.Fatal(err)
	}

	service.StartTrafficWriter()
	head := etagRequest(router, http.MethodHead, "/sub/sub-etag", "", etag)
	if head.Code != http.StatusNotModified {
		t.Fatalf("conditional HEAD status = %d, want 304", head.Code)
	}
	service.StopTrafficWriter()
	if err := db.Where("email = ?", "etag-fetch@e").First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if traffic.LastSubFetch != 0 {
		t.Fatal("304 HEAD recorded LastSubFetch")
	}

	service.StartTrafficWriter()
	second := etagRequest(router, http.MethodGet, "/sub/sub-etag", "", etag)
	if second.Code != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", second.Code)
	}
	service.StopTrafficWriter()
	if err := db.Where("email = ?", "etag-fetch@e").First(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	if traffic.LastSubFetch == 0 {
		t.Fatal("304 GET did not record LastSubFetch")
	}
}
