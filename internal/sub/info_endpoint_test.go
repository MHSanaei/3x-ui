package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func seedInfoEndpointSub(t *testing.T, subId, email string) {
	t.Helper()
	db := database.GetDB()
	rec := &model.ClientRecord{Email: email, SubID: subId, UUID: "info-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	link := "vless://11111111-1111-1111-1111-111111111111@example.com:443?type=tcp&security=reality&pbk=abc&sid=12&fp=chrome#orig"
	if err := db.Create(&model.ClientExternalLink{ClientId: rec.Id, Kind: model.ExternalLinkKindLink, Value: link, Remark: "DE-Provider", SortIndex: 1}).Error; err != nil {
		t.Fatalf("seed external link: %v", err)
	}
}

func TestSubInfoEndpoint_ServesStatusJSONEvenForBrowsers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "info-sub", "info@x")

	router := gin.New()
	NewSUBController(router.Group("/"))

	req := httptest.NewRequest(http.MethodGet, "/sub/info-sub?format=info", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q, want a no-store directive", cc)
	}

	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("body is not valid JSON: %v; body=%s", err, w.Body.String())
	}
	if info["sId"] != "info-sub" {
		t.Fatalf("sId = %v, want %q", info["sId"], "info-sub")
	}
	if _, hasLinks := info["links"]; hasLinks {
		t.Fatal("info payload must not include the links list")
	}
	if isOnline, ok := info["isOnline"].(bool); !ok || isOnline {
		t.Fatalf("isOnline = %v, want false with no live xray", info["isOnline"])
	}
	emails, ok := info["emails"].([]any)
	if !ok || len(emails) != 1 || emails[0] != "info@x" {
		t.Fatalf("emails = %v, want [info@x]", info["emails"])
	}
	subUrl, _ := info["subUrl"].(string)
	if !strings.HasSuffix(subUrl, "/sub/info-sub") {
		t.Fatalf("subUrl = %q, want a /sub/info-sub suffix", subUrl)
	}
	for _, key := range []string{"enabled", "used", "remained", "expire", "lastOnline", "datepicker", "announce"} {
		if _, present := info[key]; !present {
			t.Fatalf("info payload missing %q; body=%s", key, w.Body.String())
		}
	}
	if info["subUpdates"] != float64(12) {
		t.Fatalf("subUpdates = %v, want the default 12-hour interval", info["subUpdates"])
	}
}

func TestSubInfoEndpoint_UnknownSubIs404(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)

	router := gin.New()
	NewSUBController(router.Group("/"))

	req := httptest.NewRequest(http.MethodGet, "/sub/does-not-exist?format=info", nil)
	req.Host = "sub.example.com"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestSubInfoEndpoint_HTMLPageStillWinsWithoutFormatParam(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "html-sub", "html@x")
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	router := gin.New()
	NewSUBController(router.Group("/"))

	req := httptest.NewRequest(http.MethodGet, "/sub/html-sub", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html for a browser request", ct)
	}
	if !strings.Contains(w.Body.String(), "__SUB_PAGE_DATA__") {
		t.Fatal("browser request must still get the SPA page with injected page data")
	}
	if !strings.Contains(w.Body.String(), `"isOnline":false`) {
		t.Fatalf("injected page data must carry isOnline; body=%s", w.Body.String())
	}
}

// setSubShowDevices flips the device-card opt-in for the current test DB.
// Absent row reads as off, matching the setting's default.
func setSubShowDevices(t *testing.T, enabled bool) {
	t.Helper()
	db := database.GetDB()
	if err := db.Where("key = ?", "subShowDevices").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("clear subShowDevices: %v", err)
	}
	if !enabled {
		return
	}
	if err := db.Create(&model.Setting{Key: "subShowDevices", Value: "true"}).Error; err != nil {
		t.Fatalf("set subShowDevices: %v", err)
	}
}

func seedTrackerIP(t *testing.T, email, ip string, ts int64) {
	t.Helper()
	ips, err := model.MarshalClientIpEntries([]model.ClientIpEntry{{IP: ip, Timestamp: ts}})
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if err := database.GetDB().Create(&model.InboundClientIps{ClientEmail: email, Ips: ips}).Error; err != nil {
		t.Fatalf("seed ip row: %v", err)
	}
}

// The sub page's device card lists the addresses the account recently
// connected from, newest first, from the IP-limit tracker's InboundClientIps
// rows. Empty addresses are skipped and the list is capped at 20 entries.
func TestSubInfoEndpoint_ListsRecentDevicesNewestFirst(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	setSubShowDevices(t, true)
	seedInfoEndpointSub(t, "dev-sub", "dev@x")
	ips, err := model.MarshalClientIpEntries([]model.ClientIpEntry{
		{IP: "203.0.113.9", Timestamp: 1_700_000_100},
		{IP: "", Timestamp: 1_700_000_300},
		{IP: "198.51.100.7", Timestamp: 1_700_000_200},
	})
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if err := database.GetDB().Create(&model.InboundClientIps{ClientEmail: "dev@x", Ips: ips}).Error; err != nil {
		t.Fatalf("seed ip row: %v", err)
	}

	router := gin.New()
	NewSUBController(router.Group("/"))

	req := httptest.NewRequest(http.MethodGet, "/sub/dev-sub?format=info", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("body is not valid JSON: %v; body=%s", err, w.Body.String())
	}
	devices, ok := info["devices"].([]any)
	if !ok || len(devices) != 2 {
		t.Fatalf("devices = %v, want the two seeded addresses newest-first", info["devices"])
	}
	first, _ := devices[0].(map[string]any)
	second, _ := devices[1].(map[string]any)
	if first["ip"] != "198.51.100.7" || first["lastSeen"] != float64(1_700_000_200) {
		t.Fatalf("first device = %v, want 198.51.100.7 seen at 1700000200", devices[0])
	}
	if second["ip"] != "203.0.113.9" || second["lastSeen"] != float64(1_700_000_100) {
		t.Fatalf("second device = %v, want 203.0.113.9 seen at 1700000100", devices[1])
	}
}

func TestSubInfoEndpoint_CapsDeviceListAtTwenty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	setSubShowDevices(t, true)
	seedInfoEndpointSub(t, "cap-sub", "cap@x")
	entries := make([]model.ClientIpEntry, 0, 25)
	for i := 0; i < 25; i++ {
		entries = append(entries, model.ClientIpEntry{
			IP:        "198.51.100." + strconv.Itoa(i+1),
			Timestamp: int64(1_700_000_000 + i),
		})
	}
	ips, err := model.MarshalClientIpEntries(entries)
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if err := database.GetDB().Create(&model.InboundClientIps{ClientEmail: "cap@x", Ips: ips}).Error; err != nil {
		t.Fatalf("seed ip row: %v", err)
	}

	router := gin.New()
	NewSUBController(router.Group("/"))

	req := httptest.NewRequest(http.MethodGet, "/sub/cap-sub?format=info", nil)
	req.Host = "sub.example.com"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}
	devices, _ := info["devices"].([]any)
	if len(devices) != 20 {
		t.Fatalf("devices length = %d, want the 20 newest", len(devices))
	}
	newest, _ := devices[0].(map[string]any)
	if newest["ip"] != "198.51.100.25" {
		t.Fatalf("newest device = %v, want 198.51.100.25", devices[0])
	}
}

func TestSubPageDataNamesTheFormatOfTheVisitedRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "fmt-sub", "fmt@x")
	for key, value := range map[string]string{
		"subPath": "/sub/", "subJsonPath": "/json/", "subClashPath": "/clash/",
		"subJsonEnable": "true", "subClashEnable": "true",
	} {
		if err := database.GetDB().Where("key = ?", key).Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("clear %s: %v", key, err)
		}
		if err := database.GetDB().Create(&model.Setting{Key: key, Value: value}).Error; err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	router, err := (&Server{}).initRouter()
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"/sub/fmt-sub":          "raw",
		"/json/fmt-sub":         "json",
		"/clash/fmt-sub":        "clash",
		"/mihomo/fmt-sub":       "clash",
		"/clash-legacy/fmt-sub": "clash",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "sub.example.com"
			req.Header.Set("Accept", "text/html")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if marker := `"subFormat":"` + want + `"`; !strings.Contains(w.Body.String(), marker) {
				t.Fatalf("page data lacks %s; body=%s", marker, w.Body.String())
			}
		})
	}
}

// tg://proxy links carry no #remark, so the page data must name the MTProto row
// at the link's own index and leave self-named links empty (#7198).
func TestSubPage_MtprotoRowCarriesInboundRemark(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "mt-page", "user")
	db := database.GetDB()
	inbound := &model.Inbound{
		Listen: "203.0.113.7", Port: 8443, Protocol: model.MTProto, Enable: true,
		Tag: "mt-page", Remark: "mt-sub",
		Settings: `{"fakeTlsDomain":"www.cloudflare.com","clients":[{"email":"user","enable":true,"subId":"mt-page","secret":"` + mtprotoTestSecret + `"}]}`,
	}
	if err := db.Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	var client model.ClientRecord
	if err := db.Where("email = ?", "user").First(&client).Error; err != nil {
		t.Fatalf("load client: %v", err)
	}
	if err := db.Model(&client).Update("secret", mtprotoTestSecret).Error; err != nil {
		t.Fatalf("set secret: %v", err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("attach client: %v", err)
	}
	oldDistFS := distFS
	distFS = testDistFS
	t.Cleanup(func() { distFS = oldDistFS })

	router := gin.New()
	NewSUBController(router.Group("/"))
	req := httptest.NewRequest(http.MethodGet, "/sub/mt-page", nil)
	req.Host = "sub.example.com"
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	_, rest, found := strings.Cut(w.Body.String(), "window.__SUB_PAGE_DATA__=")
	raw, _, closed := strings.Cut(rest, ";</script>")
	if w.Code != http.StatusOK || !found || !closed {
		t.Fatalf("status = %d, page data not found; body=%s", w.Code, w.Body.String())
	}
	var page struct {
		Links       []string `json:"links"`
		LinkRemarks []string `json:"linkRemarks"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatalf("page data is not valid JSON: %v; data=%s", err, raw)
	}
	want := make([]string, len(page.Links))
	mtproto := 0
	for i, link := range page.Links {
		if strings.HasPrefix(link, "tg://proxy") {
			want[i] = "mt-sub-user"
			mtproto++
		}
	}
	if mtproto != 1 || len(page.Links) != 2 {
		t.Fatalf("links = %q, want one tg://proxy link and one external link", page.Links)
	}
	if len(page.LinkRemarks) != len(want) || page.LinkRemarks[0] != want[0] || page.LinkRemarks[1] != want[1] {
		t.Fatalf("linkRemarks = %q, want %q for links %q", page.LinkRemarks, want, page.Links)
	}
}

// fetchInfo returns the ?format=info JSON body for subID on a fresh router.
func fetchInfo(t *testing.T, subID string) map[string]any {
	t.Helper()
	router := gin.New()
	NewSUBController(router.Group("/"))
	req := httptest.NewRequest(http.MethodGet, "/sub/"+subID+"?format=info", nil)
	req.Host = "sub.example.com"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var info map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatalf("body is not valid JSON: %v; body=%s", err, w.Body.String())
	}
	return info
}

// A subscription link is a shared bearer secret, so the device card is opt-in:
// with subShowDevices off the payload must carry no `devices` key at all.
func TestSubInfoEndpoint_DevicesAreOptIn(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	seedInfoEndpointSub(t, "opt-sub", "opt@x")
	seedTrackerIP(t, "opt@x", "203.0.113.9", 1_700_000_100)

	setSubShowDevices(t, false)
	if _, present := fetchInfo(t, "opt-sub")["devices"]; present {
		t.Fatal("devices must be absent while subShowDevices is off")
	}

	setSubShowDevices(t, true)
	info := fetchInfo(t, "opt-sub")
	devices, ok := info["devices"].([]any)
	if !ok || len(devices) != 1 {
		t.Fatalf("devices = %v, want the seeded address once subShowDevices is on", info["devices"])
	}
}

// Garbage rows from the tracker must never reach subscribers: non-IP text and
// non-positive timestamps are dropped, and IPv6 spellings dedupe canonically.
func TestSubInfoEndpoint_DevicesValidateEntries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	setSubShowDevices(t, true)
	seedInfoEndpointSub(t, "val-sub", "val@x")

	ips, err := model.MarshalClientIpEntries([]model.ClientIpEntry{
		{IP: "not-an-ip", Timestamp: 1_700_000_400},
		{IP: "198.51.100.7", Timestamp: 0},
		{IP: "203.0.113.9", Timestamp: -5},
		{IP: "2001:0DB8::0001", Timestamp: 1_700_000_300},
		{IP: "2001:db8::1", Timestamp: 1_700_000_200},
		{IP: "192.0.2.5", Timestamp: 1_700_000_100},
	})
	if err != nil {
		t.Fatalf("marshal entries: %v", err)
	}
	if err := database.GetDB().Create(&model.InboundClientIps{ClientEmail: "val@x", Ips: ips}).Error; err != nil {
		t.Fatalf("seed ip row: %v", err)
	}

	devices, _ := fetchInfo(t, "val-sub")["devices"].([]any)
	seen := make([]string, 0, len(devices))
	for _, d := range devices {
		entry, _ := d.(map[string]any)
		seen = append(seen, entry["ip"].(string))
	}
	want := []string{"2001:db8::1", "192.0.2.5"}
	if len(seen) != len(want) {
		t.Fatalf("ips = %v, want only valid unique addresses %v", seen, want)
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("ips = %v, want %v", seen, want)
		}
	}
}

// Scanning tracker rows for a huge subscription would stall every page render,
// so past maxSubPageDeviceEmails addresses the whole device scan is skipped.
func TestSubInfoEndpoint_SkipsDeviceScanForHugeSubs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	initSubDB(t)
	setSubShowDevices(t, true)

	db := database.GetDB()
	for i := 0; i <= maxSubPageDeviceEmails; i++ {
		email := "big-" + strconv.Itoa(i) + "@x"
		rec := &model.ClientRecord{Email: email, SubID: "big-sub", UUID: "big-uuid", Enable: true}
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed client %d: %v", i, err)
		}
		link := "vless://11111111-1111-1111-1111-111111111111@example.com:443?type=tcp&port=" +
			strconv.Itoa(i) + "#big-" + strconv.Itoa(i)
		if err := db.Create(&model.ClientExternalLink{ClientId: rec.Id, Kind: model.ExternalLinkKindLink, Value: link, Remark: "Big", SortIndex: 1}).Error; err != nil {
			t.Fatalf("seed external link %d: %v", i, err)
		}
	}
	seedTrackerIP(t, "big-0@x", "203.0.113.9", 1_700_000_100)

	info := fetchInfo(t, "big-sub")
	devices, _ := info["devices"].([]any)
	if len(devices) != 0 {
		t.Fatalf("devices = %v, want the scan skipped above %d addresses", info["devices"], maxSubPageDeviceEmails)
	}
}
