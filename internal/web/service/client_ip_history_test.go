package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin/binding"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

func TestRetainClientIpEntries(t *testing.T) {
	const cutoff = int64(1000)

	t.Run("default zero keeps 30-minute window behavior", func(t *testing.T) {
		old := []model.ClientIpEntry{
			{IP: "198.51.100.1", Timestamp: 900},
			{IP: "198.51.100.2", Timestamp: 1050},
		}
		incoming := []model.ClientIpEntry{
			{IP: "198.51.100.3", Timestamp: 800},
			{IP: "198.51.100.4", Timestamp: 1100},
		}
		got := RetainClientIpEntries(old, incoming, cutoff, 0, false)
		if len(got) != 2 {
			t.Fatalf("len = %d (%v), want 2", len(got), got)
		}
		gotLive := RetainClientIpEntries(old, incoming, cutoff, 0, true)
		if len(gotLive) != 3 {
			t.Fatalf("len(incomingAlwaysLive) = %d (%v), want 3", len(gotLive), gotLive)
		}
	})

	t.Run("positive limit keeps newest historical entries up to cap", func(t *testing.T) {
		old := []model.ClientIpEntry{
			{IP: "198.51.100.1", Timestamp: 100},
			{IP: "198.51.100.2", Timestamp: 200},
			{IP: "198.51.100.3", Timestamp: 300},
			{IP: "198.51.100.4", Timestamp: 400},
		}
		incoming := []model.ClientIpEntry{
			{IP: "198.51.100.2", Timestamp: 500},
			{IP: "198.51.100.5", Timestamp: 450},
		}
		got := RetainClientIpEntries(old, incoming, cutoff, 3, false)
		model.SortClientIpEntries(got)
		if len(got) != 3 {
			t.Fatalf("len = %d (%v), want 3", len(got), got)
		}
		want := []model.ClientIpEntry{
			{IP: "198.51.100.4", Timestamp: 400},
			{IP: "198.51.100.5", Timestamp: 450},
			{IP: "198.51.100.2", Timestamp: 500},
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got[%d] = %+v, want %+v (full=%+v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("active entries are never dropped when active count exceeds historyLimit", func(t *testing.T) {
		old := []model.ClientIpEntry{
			{IP: "198.51.100.1", Timestamp: 100},
		}
		incoming := []model.ClientIpEntry{
			{IP: "203.0.113.1", Timestamp: 1001},
			{IP: "203.0.113.2", Timestamp: 1002},
			{IP: "203.0.113.3", Timestamp: 1003},
		}
		got := RetainClientIpEntries(old, incoming, cutoff, 2, true)
		if len(got) != 3 {
			t.Fatalf("len = %d (%v), want all 3 active entries preserved", len(got), got)
		}
		for _, e := range got {
			if e.IP == "198.51.100.1" {
				t.Fatalf("stale historical entry should have been trimmed when active >= limit: %+v", got)
			}
		}
	})
}

func TestPruneStaleClientIpsHonorsHistoryLimit(t *testing.T) {
	setupClientIpTestDB(t)
	db := database.GetDB()
	settingSvc := &SettingService{}
	inboundSvc := &InboundService{}

	setLimit := func(limit int) {
		t.Helper()
		all, err := settingSvc.GetAllSetting()
		if err != nil {
			t.Fatal(err)
		}
		all.ClientIpHistoryLimit = &limit
		if err := settingSvc.UpdateAllSetting(all, SecretClears{}); err != nil {
			t.Fatalf("set clientIpHistoryLimit=%d: %v", limit, err)
		}
	}

	now := time.Now().Unix()
	old1 := model.ClientIpEntry{IP: "198.51.100.1", Timestamp: now - clientIpStaleAfterSeconds - 500}
	old2 := model.ClientIpEntry{IP: "198.51.100.2", Timestamp: now - clientIpStaleAfterSeconds - 400}
	old3 := model.ClientIpEntry{IP: "198.51.100.3", Timestamp: now - clientIpStaleAfterSeconds - 300}
	old4 := model.ClientIpEntry{IP: "198.51.100.4", Timestamp: now - clientIpStaleAfterSeconds - 200}

	if err := db.Create(&model.Node{Name: "EU-Node", Guid: "node-guid-1", Address: "1.2.3.4", Port: 2053, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundClientIps{
		ClientEmail: "hist@x",
		Ips:         marshalIps(t, old1, old2, old3, old4),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientIp{
		NodeGuid: "node-guid-1",
		Email:    "hist@x",
		Ips:      marshalIps(t, old1, old2, old3, old4),
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Keep 3 most recent historical IPs.
	setLimit(3)
	if err := inboundSvc.PruneStaleClientIps(); err != nil {
		t.Fatalf("PruneStaleClientIps(limit=3): %v", err)
	}
	got, exists := readClientIps(t, "hist@x")
	if !exists || len(got) != 3 {
		t.Fatalf("got = %v (exists=%t), want 3 entries", got, exists)
	}
	if _, dropped := got[old1.IP]; dropped {
		t.Fatalf("oldest IP %s should be trimmed: %v", old1.IP, got)
	}

	// Node attribution should still label historical IPs when historyLimit > 0.
	infos, err := inboundSvc.GetClientIpsWithNodes("hist@x")
	if err != nil {
		t.Fatalf("GetClientIpsWithNodes: %v", err)
	}
	if len(infos) != 3 {
		t.Fatalf("infos len = %d, want 3", len(infos))
	}
	for _, info := range infos {
		if info.Node != "EU-Node" {
			t.Fatalf("info %+v missing EU-Node attribution", info)
		}
	}

	// Lowering limit to 2 trims further on next prune.
	setLimit(2)
	if err := inboundSvc.PruneStaleClientIps(); err != nil {
		t.Fatalf("PruneStaleClientIps(limit=2): %v", err)
	}
	got, exists = readClientIps(t, "hist@x")
	if !exists || len(got) != 2 {
		t.Fatalf("got = %v (exists=%t), want 2 entries", got, exists)
	}
	if _, ok := got[old3.IP]; !ok {
		t.Fatalf("expected %s to remain: %v", old3.IP, got)
	}
	if _, ok := got[old4.IP]; !ok {
		t.Fatalf("expected %s to remain: %v", old4.IP, got)
	}

	// Disabling history (0) resumes 30-minute expiry and deletes stale rows.
	setLimit(0)
	if err := inboundSvc.PruneStaleClientIps(); err != nil {
		t.Fatalf("PruneStaleClientIps(limit=0): %v", err)
	}
	if _, exists := readClientIps(t, "hist@x"); exists {
		t.Fatal("stale row should be deleted once clientIpHistoryLimit is reset to 0")
	}
	var remainingNodeRows int64
	if err := db.Model(&model.NodeClientIp{}).Where("email = ?", "hist@x").Count(&remainingNodeRows).Error; err != nil {
		t.Fatal(err)
	}
	if remainingNodeRows != 0 {
		t.Fatalf("remaining node_client_ips rows = %d, want 0", remainingNodeRows)
	}
}

func TestClientIpHistoryLimitSettingSurvivesOlderPayload(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.ClientIpHistoryLimit == nil || *settings.ClientIpHistoryLimit != 0 {
		t.Fatalf("default clientIpHistoryLimit = %v, want 0", settings.ClientIpHistoryLimit)
	}

	// Out-of-range values are rejected.
	badLow := -1
	settings.ClientIpHistoryLimit = &badLow
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil {
		t.Fatal("expected error for negative clientIpHistoryLimit")
	}
	badHigh := MaxClientIpHistoryLimit + 1
	settings.ClientIpHistoryLimit = &badHigh
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil {
		t.Fatal("expected error for clientIpHistoryLimit above max")
	}

	limit := 50
	settings.ClientIpHistoryLimit = &limit
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save clientIpHistoryLimit=50: %v", err)
	}
	reloaded, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ClientIpHistoryLimit == nil || *reloaded.ClientIpHistoryLimit != 50 {
		t.Fatalf("reloaded clientIpHistoryLimit = %v, want 50", reloaded.ClientIpHistoryLimit)
	}

	// Legacy JSON payload omitting clientIpHistoryLimit preserves stored value.
	encoded, err := json.Marshal(reloaded)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "clientIpHistoryLimit")
	fields["pageSize"] = json.RawMessage("40")
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var decoded entity.AllSetting
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(&decoded, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterJSON, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterJSON.PageSize != 40 || afterJSON.ClientIpHistoryLimit == nil || *afterJSON.ClientIpHistoryLimit != 50 {
		t.Fatalf("after legacy JSON save = page %d limit %v, want 40 / 50", afterJSON.PageSize, afterJSON.ClientIpHistoryLimit)
	}

	// Legacy form payload omitting clientIpHistoryLimit preserves stored value.
	form := make(url.Values, len(fields))
	for key, val := range fields {
		var str string
		if err := json.Unmarshal(val, &str); err != nil {
			str = string(val)
		}
		form.Set(key, str)
	}
	form.Set("pageSize", "45")
	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var legacyForm entity.AllSetting
	if err := binding.Form.Bind(req, &legacyForm); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAllSetting(&legacyForm, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterForm, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterForm.PageSize != 45 || afterForm.ClientIpHistoryLimit == nil || *afterForm.ClientIpHistoryLimit != 50 {
		t.Fatalf("after legacy form save = page %d limit %v, want 45 / 50", afterForm.PageSize, afterForm.ClientIpHistoryLimit)
	}

	// Explicit 0 disables count-based history.
	zero := 0
	afterForm.ClientIpHistoryLimit = &zero
	if err := s.UpdateAllSetting(afterForm, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	afterReset, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if afterReset.ClientIpHistoryLimit == nil || *afterReset.ClientIpHistoryLimit != 0 {
		t.Fatalf("after explicit reset = %v, want 0", afterReset.ClientIpHistoryLimit)
	}
}

func TestNodeIpSyncExcludesHistoricalEntries(t *testing.T) {
	setupClientIpTestDB(t)
	db := database.GetDB()
	now := time.Now().Unix()

	if err := (&SettingService{}).saveSetting(clientIpHistoryLimitKey, "50"); err != nil {
		t.Fatal(err)
	}
	node := &model.Node{Name: "Sync-Node", Guid: "node-guid-sync", Address: "127.0.0.1", Port: 2053}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientTraffic{NodeId: node.Id, Email: "sync@x"}).Error; err != nil {
		t.Fatal(err)
	}

	fresh := model.ClientIpEntry{IP: "203.0.113.1", Timestamp: now - 60}
	stale1 := model.ClientIpEntry{IP: "203.0.113.2", Timestamp: now - 3600}
	stale2 := model.ClientIpEntry{IP: "203.0.113.3", Timestamp: now - 7200}
	if err := db.Create(&model.InboundClientIps{ClientEmail: "sync@x", Ips: marshalIps(t, fresh, stale1, stale2)}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.InboundClientIps{ClientEmail: "stale-only@x", Ips: marshalIps(t, stale1, stale2)}).Error; err != nil {
		t.Fatal(err)
	}

	inboundSvc := &InboundService{}
	all, err := inboundSvc.GetAllInboundClientIps()
	if err != nil {
		t.Fatalf("GetAllInboundClientIps: %v", err)
	}
	if len(all) != 1 || all[0].ClientEmail != "sync@x" {
		t.Fatalf("GetAllInboundClientIps = %+v, want only sync@x", all)
	}
	var allEntries []model.ClientIpEntry
	if err := json.Unmarshal([]byte(all[0].Ips), &allEntries); err != nil {
		t.Fatal(err)
	}
	if len(allEntries) != 1 || allEntries[0].IP != fresh.IP {
		t.Fatalf("GetAllInboundClientIps entries = %+v, want only %s", allEntries, fresh.IP)
	}

	pushed, err := inboundSvc.GetNodeInboundClientIps(node.Id)
	if err != nil {
		t.Fatalf("GetNodeInboundClientIps: %v", err)
	}
	if len(pushed) != 1 || pushed[0].ClientEmail != "sync@x" {
		t.Fatalf("GetNodeInboundClientIps = %+v, want only sync@x", pushed)
	}
	var pushedEntries []model.ClientIpEntry
	if err := json.Unmarshal([]byte(pushed[0].Ips), &pushedEntries); err != nil {
		t.Fatal(err)
	}
	if len(pushedEntries) != 1 || pushedEntries[0].IP != fresh.IP {
		t.Fatalf("GetNodeInboundClientIps entries = %+v, want only %s", pushedEntries, fresh.IP)
	}
}

func TestClearClientIpsRemovesNodeAttribution(t *testing.T) {
	setupClientIpTestDB(t)
	db := database.GetDB()
	now := time.Now().Unix()

	if err := (&SettingService{}).saveSetting(clientIpHistoryLimitKey, "20"); err != nil {
		t.Fatal(err)
	}
	stale := model.ClientIpEntry{IP: "198.51.100.9", Timestamp: now - 5400}
	if err := db.Create(&model.InboundClientIps{ClientEmail: "clear@x", Ips: marshalIps(t, stale)}).Error; err != nil {
		t.Fatal(err)
	}
	inboundSvc := &InboundService{}
	if err := inboundSvc.RecordLocalClientIps("node-guid-clear", map[string][]model.ClientIpEntry{
		"clear@x": {stale},
	}); err != nil {
		t.Fatal(err)
	}

	if err := inboundSvc.ClearClientIps("clear@x"); err != nil {
		t.Fatalf("ClearClientIps: %v", err)
	}
	var flat model.InboundClientIps
	if err := db.Where("client_email = ?", "clear@x").First(&flat).Error; err != nil {
		t.Fatal(err)
	}
	if flat.Ips != "" {
		t.Fatalf("flat ips = %q, want empty", flat.Ips)
	}
	var nodeRows int64
	if err := db.Model(&model.NodeClientIp{}).Where("email = ?", "clear@x").Count(&nodeRows).Error; err != nil {
		t.Fatal(err)
	}
	if nodeRows != 0 {
		t.Fatalf("node_client_ips rows = %d, want 0", nodeRows)
	}
}
