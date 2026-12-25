package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func setSelfServiceSettings(t *testing.T, enabled bool, cooldownHours int) {
	t.Helper()
	s := &service.SettingService{}
	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	all.SubHwidSelfServiceEnable = &enabled
	all.SubHwidSelfServiceCooldownHours = &cooldownHours
	if err := s.UpdateAllSetting(all, service.SecretClears{}); err != nil {
		t.Fatalf("update self-service settings: %v", err)
	}
}

func requestSubSelfService(t *testing.T, router http.Handler, method, target string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Host = "sub.example.com"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestSubHwidSelfServiceDisabledByDefault(t *testing.T) {
	router, subID := initHwidSubRouter(t, 2)
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-alpha-001", "")

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/sub/" + subID + "/hwid-devices"},
		{http.MethodDelete, "/sub/" + subID + "/hwid-devices"},
		{http.MethodDelete, "/sub/" + subID + "/hwid-devices/1"},
	} {
		rec := requestSubSelfService(t, router, tc.method, tc.path, map[string]string{
			subHwidSelfServiceHeader: "1",
		})
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s when disabled = %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
}

func TestSubHwidSelfServiceOriginAndHeaderGuards(t *testing.T) {
	router, subID := initHwidSubRouter(t, 2)
	setSelfServiceSettings(t, true, 0)
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-alpha-001", "")

	cases := []struct {
		name    string
		headers map[string]string
	}{
		{name: "missing custom header", headers: nil},
		{name: "wrong custom header", headers: map[string]string{subHwidSelfServiceHeader: "0"}},
		{name: "cross-site sec-fetch-site", headers: map[string]string{subHwidSelfServiceHeader: "1", "Sec-Fetch-Site": "cross-site"}},
		{name: "mismatched origin", headers: map[string]string{subHwidSelfServiceHeader: "1", "Origin": "https://evil.example"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := requestSubSelfService(t, router, http.MethodDelete, "/sub/"+subID+"/hwid-devices", tc.headers)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", rec.Code)
			}
		})
	}
}

func TestSubHwidSelfServiceListDeleteCooldownAndAdminBanSafety(t *testing.T) {
	router, subID := initHwidSubRouter(t, 3)
	setSelfServiceSettings(t, true, 24)

	// Register 3 devices: dev-1, dev-2, dev-banned (blocked by admin).
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-alpha-001", "")
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-beta-002", "")
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-banned-003", "")

	var svc service.ClientService
	allHwids, err := svc.ListClientHwids("route@example.com")
	if err != nil || len(allHwids) != 3 {
		t.Fatalf("ListClientHwids = %d (%v), want 3", len(allHwids), err)
	}
	bannedID := allHwids[0].Id
	if err := svc.SetClientHwidBlocked("route@example.com", bannedID, true); err != nil {
		t.Fatalf("SetClientHwidBlocked: %v", err)
	}

	// GET lists only the 2 non-blocked devices.
	listRec := requestSubSelfService(t, router, http.MethodGet, "/sub/"+subID+"/hwid-devices", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET hwid-devices = %d, body=%q", listRec.Code, listRec.Body.String())
	}
	var payload hwidSelfServiceResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !payload.Active || payload.Limit != 3 || payload.Registered != 2 || payload.Remaining != 1 || len(payload.Devices) != 2 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	for _, d := range payload.Devices {
		if d.Id == bannedID {
			t.Fatalf("admin-blocked device %d must not appear in self-service list", bannedID)
		}
	}

	sameOrigin := map[string]string{
		subHwidSelfServiceHeader: "1",
		"Origin":                 "https://sub.example.com",
		"Sec-Fetch-Site":         "same-origin",
	}

	// Attempting to delete the admin-blocked device fails with 404 and does NOT consume cooldown.
	banDel := requestSubSelfService(t, router, http.MethodDelete, fmt.Sprintf("/sub/%s/hwid-devices/%d", subID, bannedID), sameOrigin)
	if banDel.Code != http.StatusNotFound {
		t.Fatalf("DELETE blocked device = %d, want 404", banDel.Code)
	}

	// Delete one legitimate device succeeds and starts the 24h cooldown.
	targetID := payload.Devices[0].Id
	delRec := requestSubSelfService(t, router, http.MethodDelete, fmt.Sprintf("/sub/%s/hwid-devices/%d", subID, targetID), sameOrigin)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE device = %d, body=%q", delRec.Code, delRec.Body.String())
	}
	var afterDel hwidSelfServiceResponse
	if err := json.Unmarshal(delRec.Body.Bytes(), &afterDel); err != nil {
		t.Fatal(err)
	}
	if afterDel.Registered != 1 || len(afterDel.Devices) != 1 || afterDel.RetryAfterSeconds <= 0 {
		t.Fatalf("after delete = %+v, want registered=1 and positive retryAfterSeconds", afterDel)
	}

	// Immediate second delete hits 429 Too Many Requests with Retry-After.
	cdRec := requestSubSelfService(t, router, http.MethodDelete, "/sub/"+subID+"/hwid-devices", sameOrigin)
	if cdRec.Code != http.StatusTooManyRequests || cdRec.Header().Get("Retry-After") == "" {
		t.Fatalf("cooldown delete = %d (Retry-After=%q), want 429 with Retry-After", cdRec.Code, cdRec.Header().Get("Retry-After"))
	}

	// Set cooldown to 0 and clear all remaining non-blocked devices; admin ban must survive!
	setSelfServiceSettings(t, true, 0)
	clearRec := requestSubSelfService(t, router, http.MethodDelete, "/sub/"+subID+"/hwid-devices", sameOrigin)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("DELETE clear all = %d, body=%q", clearRec.Code, clearRec.Body.String())
	}
	var afterClear hwidSelfServiceResponse
	if err := json.Unmarshal(clearRec.Body.Bytes(), &afterClear); err != nil {
		t.Fatal(err)
	}
	if afterClear.Registered != 0 || len(afterClear.Devices) != 0 {
		t.Fatalf("after clear = %+v, want 0 registered devices", afterClear)
	}

	// Verify admin-blocked row is still present in DB.
	var blockedCount int64
	if err := database.GetDB().Model(&model.ClientHwid{}).Where("sub_id = ? AND id = ? AND blocked = ?", subID, bannedID, true).Count(&blockedCount).Error; err != nil {
		t.Fatal(err)
	}
	if blockedCount != 1 {
		t.Fatalf("admin-blocked device count = %d, want 1", blockedCount)
	}
}

func TestSubHwidResetLimiterBoundsEntries(t *testing.T) {
	limiter := newSubHwidResetLimiter(3)
	const cooldown = int64(3600)

	for i := 1; i <= 5; i++ {
		ok, _, _, _ := limiter.tryAcquire(fmt.Sprintf("sub-%d", i), int64(1000+i), cooldown)
		if !ok {
			t.Fatalf("sub-%d should be allowed", i)
		}
	}
	if got := len(limiter.entries); got != 3 {
		t.Fatalf("limiter entries = %d, want 3 (bounded LRU)", got)
	}
	// sub-1 and sub-2 were evicted; sub-3..5 remain on cooldown.
	if rem := limiter.remaining("sub-1", 1010, cooldown); rem != 0 {
		t.Fatalf("evicted sub-1 remaining = %d, want 0", rem)
	}
	if rem := limiter.remaining("sub-5", 1010, cooldown); rem <= 0 {
		t.Fatalf("recent sub-5 remaining = %d, want > 0", rem)
	}
}

func TestSubHwidSelfServiceOriginPortAndFormatPaths(t *testing.T) {
	router, subID := initHwidSubRouter(t, 2)
	setSelfServiceSettings(t, true, 0)
	requestSub(t, router, http.MethodGet, "/sub/"+subID, "device-alpha-001", "")

	// Reverse proxy on a non-default port forwarding $host without port is accepted.
	rec := requestSubSelfService(t, router, http.MethodDelete, "/sub/"+subID+"/hwid-devices", map[string]string{
		subHwidSelfServiceHeader: "1",
		"Origin":                 "https://sub.example.com:8443",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE with non-default Origin port = %d, want 200", rec.Code)
	}
}
