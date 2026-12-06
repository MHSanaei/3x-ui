package service

import (
	"encoding/json"
	"fmt"
	"os"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestCreateMixedScopeBatchesEachPeer(t *testing.T) {
	const tail = `,"fixture": { "preserve": true }}`
	ids, peers, sizes := mixedCreateFixture(t, `{"clients":[]`+tail)
	svc := (&ClientService{}).TrackNodeApplies()
	inboundSvc := &InboundService{}
	client := model.Client{Email: "mixed-batch@x", SubID: "mixed-batch", Enable: true}
	for i := range 2 {
		if _, err := svc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{Client: client, InboundIds: ids}); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			updated := database.GetDB().Table("client_traffics").Where("email = ?", client.Email).
				Updates(map[string]any{"up": 17, "down": 23})
			if updated.Error != nil || updated.RowsAffected != 1 {
				t.Fatalf("seed traffic before replay: rows=%d err=%v", updated.RowsAffected, updated.Error)
			}
		}
	}
	assertUpDown(t, readTraffic(t, database.GetDB(), client.Email), 17, 23, "mixed create replay")
	rec := lookupClientRecord(t, client.Email)
	attached, err := svc.GetInboundIdsForRecord(rec.Id)
	slices.Sort(attached)
	if err != nil || rec.UUID == "" || !slices.Equal(attached, ids) {
		t.Fatalf("client attachment set = %v, err=%v", attached, err)
	}
	for _, id := range ids {
		ib, err := inboundSvc.GetInbound(id)
		if err != nil || !strings.HasSuffix(ib.Settings, tail) || !settingsHoldUUID(t, inboundSvc, id, rec.UUID) {
			t.Fatalf("inbound %d did not preserve the splice or use the shared UUID: %v", id, err)
		}
	}
	for i, peer := range peers {
		peer.mu.Lock()
		calls := slices.Clone(peer.clientAdds)
		peer.mu.Unlock()
		if len(calls) != 1 || len(calls[0].InboundIds) != sizes[i] || calls[0].Client.ID != rec.UUID {
			t.Fatalf("peer %d got %d calls with an unexpected roster or identity", i, len(calls))
		}
	}
	if report := svc.NodeApplyResponse(); report == nil || report.NodePending || len(report.NodeResults) != len(peers) {
		t.Fatalf("unexpected node outcomes: %+v", report)
	}
}

func TestMixedCreateRejectsLongTUICEmailBeforeAnyWrite(t *testing.T) {
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	peer := newFakeNodeHTTP(t)
	remote := realNodeInbound(t, peer, 41004, nil)
	local := mkInbound(t, 41005, model.TUIC, `{"clients":[]}`)
	email := strings.Repeat("x", 256) + "@fixture"
	for _, ids := range [][]int{{local.Id, remote.Id}, {remote.Id, local.Id}} {
		client := model.Client{Email: email, Enable: true}
		if _, err := (&ClientService{}).CreateWithContext(t.Context(), &InboundService{}, &ClientCreatePayload{
			Client: client, InboundIds: ids,
		}); err == nil || !strings.Contains(err.Error(), "255") {
			t.Fatalf("create %v returned %v, want TUIC email-length error", ids, err)
		}
		for _, table := range []string{"clients", "client_inbounds", "client_traffics"} {
			var count int64
			if err := database.GetDB().Table(table).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("%s left %d rows: %v", table, count, err)
			}
		}
		for _, id := range ids {
			if stored := settingsClientEmails(t, id); len(stored) != 0 {
				t.Fatalf("invalid request wrote inbound %d", id)
			}
		}
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.clientAdds) != 0 {
		t.Fatal("invalid request reached the receiver")
	}
}

func mixedCreateFixture(t *testing.T, settings string) ([]int, []*fakeNodeHTTP, []int) {
	t.Helper()
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	ids := make([]int, 0, 23)
	for i := range 11 {
		ids = append(ids, mkInbound(t, 46900+i, model.VLESS, settings).Id)
	}
	var peers []*fakeNodeHTTP
	sizes := []int{1, 10, 1}
	for _, size := range sizes {
		peer := newFakeNodeHTTP(t)
		peers = append(peers, peer)
		first := realNodeInbound(t, peer, 46900+len(ids), nil)
		for i := range size {
			ib := first
			if i != 0 {
				ib = nodeInbound(t, *first.NodeID, 46900+len(ids), nil)
				peer.tags[ib.Tag] = 101 + i
			}
			if err := database.GetDB().Model(ib).Update("settings", settings).Error; err != nil {
				t.Fatal(err)
			}
			ids = append(ids, ib.Id)
		}
	}
	return ids, peers, sizes
}

// TestCreateMixedScopeScale measures master work with lightweight HTTP receivers.
func TestCreateMixedScopeScale(t *testing.T) {
	if os.Getenv("XUI_MIXED_CREATE_SCALE") != "1" || os.Getenv("XUI_DB_TYPE") != database.DialectPostgres {
		t.Skip("requires opt-in and disposable PostgreSQL")
	}
	const members = 4612
	clients := make([]model.Client, members)
	records := make([]model.ClientRecord, members)
	for i := range clients {
		email := fmt.Sprintf("mixed-scale-%05d@fixture", i)
		id := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(email)).String()
		clients[i] = model.Client{Email: email, ID: id, Enable: true, Comment: strings.Repeat("x", 410)}
		records[i] = model.ClientRecord{Email: email, UUID: id, Enable: true}
	}
	settings, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	ids, peers, _ := mixedCreateFixture(t, string(settings))
	db := database.GetDB()
	if err := db.CreateInBatches(&records, 125).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		links := make([]model.ClientInbound, len(records))
		for i, rec := range records {
			links[i] = model.ClientInbound{ClientId: rec.Id, InboundId: id}
		}
		if err := db.CreateInBatches(&links, 250).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("mixed fixture: memberships=%d settings_bytes=%d", len(ids)*members, len(ids)*len(settings))
	for i := range 8 {
		svc := (&ClientService{}).TrackNodeApplies()
		email := fmt.Sprintf("scale-create-%02d@fixture", i)
		client := model.Client{Email: email, SubID: email, Enable: true}
		var before, after goruntime.MemStats
		goruntime.ReadMemStats(&before)
		start := time.Now()
		_, err := svc.CreateWithContext(t.Context(), &InboundService{}, &ClientCreatePayload{Client: client, InboundIds: ids})
		elapsed := time.Since(start)
		goruntime.ReadMemStats(&after)
		if err != nil {
			t.Fatal(err)
		}
		rec := lookupClientRecord(t, email)
		attached, err := svc.GetInboundIdsForRecord(rec.Id)
		if err != nil || len(attached) != len(ids) {
			t.Fatalf("attached %d/%d: %v", len(attached), len(ids), err)
		}
		for _, peer := range peers {
			peer.mu.Lock()
			calls := len(peer.clientAdds)
			peer.mu.Unlock()
			if calls != i+1 {
				t.Fatalf("peer create calls = %d, want %d", calls, i+1)
			}
		}
		outcome := svc.NodeApplyResponse()
		if outcome == nil || outcome.NodePending || len(outcome.NodeResults) != len(peers) {
			t.Fatalf("unexpected scale outcomes: %+v", outcome)
		}
		t.Logf("MIXED_CREATE sample=%d ms=%.2f allocations=%d bytes=%d", i, elapsed.Seconds()*1e3, after.Mallocs-before.Mallocs, after.TotalAlloc-before.TotalAlloc)
	}
}
