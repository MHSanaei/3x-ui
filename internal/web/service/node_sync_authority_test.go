package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestScheduledSnapshotKeepsUsageWhenDirtyClearsDuringFetch(t *testing.T) {
	for _, revision := range []string{"negotiated-revision", ""} {
		name := "compact"
		if revision == "" {
			name = "legacy"
		}
		t.Run(name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "authority.db"))
			const email = "shared@fixture"
			const resetEmail = "reset@fixture"
			const settings = `{"clients":[{"email":"shared@fixture","id":"11111111-1111-4111-8111-111111111111"},{"email":"reset@fixture","id":"22222222-2222-4222-8222-222222222222"}]}`
			node := &model.Node{
				Id: 1, Name: "peer", Guid: "peer-guid", Enable: true,
				Status: "online", ConfigDirty: true, ConfigDirtyAt: 7,
			}
			seedNodeRow(t, db, node)
			inbound := &model.Inbound{
				UserId: 1, NodeID: &node.Id, OriginNodeGuid: node.Guid, Tag: "stable", Port: 18443,
				Protocol: model.VLESS, Enable: true, Settings: settings,
			}
			record := &model.ClientRecord{Email: email, UUID: "11111111-1111-4111-8111-111111111111", Enable: true}
			resetRecord := &model.ClientRecord{Email: resetEmail, UUID: "22222222-2222-4222-8222-222222222222", Enable: true}
			for _, row := range []any{inbound, record, resetRecord} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			for _, row := range []any{
				&model.ClientInbound{InboundId: inbound.Id, ClientId: record.Id},
				&model.ClientInbound{InboundId: inbound.Id, ClientId: resetRecord.Id},
				&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true, Total: 50, Up: 40, Down: 20},
				&xray.ClientTraffic{InboundId: inbound.Id, Email: resetEmail, Enable: true, Total: 50},
				&model.NodeClientTraffic{NodeId: node.Id, Email: email, Up: 40, Down: 20},
			} {
				if err := db.Create(row).Error; err != nil {
					t.Fatal(err)
				}
			}
			fence := &NodeConfigFence{}
			stamp, err := fence.Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&NodeService{}).ClearNodeDirty(node.Id, 7); err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			snap := &runtime.TrafficSnapshot{StructuralRevision: revision, Inbounds: []*model.Inbound{
				{
					Id: 40, Tag: "stable", Port: 18443, Protocol: model.VLESS, Settings: settings,
					ClientStats: []xray.ClientTraffic{
						{Email: email, Up: 100, Down: 55, Total: 1},
						{Email: resetEmail, Up: 10, Down: 5, Total: 1},
					},
				},
				{Id: 41, Tag: "stale-inbound", Port: 18444, Protocol: model.VLESS, Settings: "{\"clients\":[]}"},
			}}
			for range 2 {
				changed, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id),
					time.Now(), move, stamp, true, func(metrics *runtime.TrafficSnapshot) {
						if len(metrics.Inbounds) != 1 || metrics.Inbounds[0].Tag != "stable" {
							t.Errorf("published unverified inbounds: %+v", metrics.Inbounds)
						}
					})
				if changed || err != nil {
					t.Fatalf("usage-only merge: changed=%t err=%v", changed, err)
				}
			}
			traffic := readTraffic(t, db, email)
			if traffic.Up != 100 || traffic.Down != 55 || !traffic.Enable || traffic.Total != 50 {
				t.Fatalf("unexpected accounting or stale lifecycle applied: %+v", traffic)
			}
			var baseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&baseline).Error; err != nil ||
				baseline.Up != 100 || baseline.Down != 55 {
				t.Fatalf("baseline=%+v err=%v", baseline, err)
			}
			afterReset := readTraffic(t, db, resetEmail)
			if afterReset.Up != 0 || afterReset.Down != 0 || !afterReset.Enable || afterReset.Total != 50 {
				t.Fatalf("the first post-reset sample changed counters or lifecycle: %+v", afterReset)
			}
			var resetBaseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", node.Id, resetEmail).Take(&resetBaseline).Error; err != nil ||
				resetBaseline.Up != 10 || resetBaseline.Down != 5 {
				t.Fatalf("post-reset baseline=%+v err=%v", resetBaseline, err)
			}
			var count int64
			if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Count(&count).Error; err != nil || count != 1 {
				t.Fatalf("a stale inbound was adopted: count=%d err=%v", count, err)
			}
			current, err := (&NodeService{}).GetById(node.Id)
			if err != nil || current.InboundsAdoptedAt != 0 {
				t.Fatalf("a stale observation marked adoption: node=%+v err=%v", current, err)
			}
		})
	}
}

const (
	scheduledSharedEmail    = "scheduled@fixture"
	scheduledSharedUUID     = "11111111-1111-4111-8111-111111111111"
	scheduledSharedSettings = `{"clients":[{"email":"scheduled@fixture","id":"11111111-1111-4111-8111-111111111111","enable":true}]}`
)

func scheduledSharedFixture(t *testing.T, path string) (*gorm.DB, *model.Node, []*model.Inbound) {
	t.Helper()
	db := initNodeSnapshotDB(t, path)
	node := &model.Node{Id: 1, Name: "peer", Guid: "peer-guid", Enable: true, Status: "online", InboundsAdoptedAt: 1}
	seedNodeRow(t, db, node)
	record := model.ClientRecord{Email: scheduledSharedEmail, UUID: scheduledSharedUUID, Enable: true}
	inbounds := []*model.Inbound{
		{NodeID: &node.Id, OriginNodeGuid: node.Guid, UserId: 1, Tag: "one", Port: 18443, Protocol: model.VLESS, Settings: scheduledSharedSettings, Enable: true},
		{NodeID: &node.Id, OriginNodeGuid: node.Guid, UserId: 1, Tag: "two", Port: 18444, Protocol: model.VLESS, Settings: scheduledSharedSettings, Enable: true},
	}
	if err := db.Create(&record).Error; err != nil {
		t.Fatal(err)
	}
	for i, inbound := range inbounds {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{InboundId: inbound.Id, ClientId: record.Id}).Error; err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: record.Email, Up: 100, Down: 100, Enable: true, Total: 500}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	return db, node, inbounds
}

func scheduledSharedSnapshot(inbounds []*model.Inbound, revision string, first, second int64) *runtime.TrafficSnapshot {
	snap := &runtime.TrafficSnapshot{StructuralRevision: revision, OnlineEmails: []string{scheduledSharedEmail}}
	for i, up := range []int64{first, second} {
		inbound := *inbounds[i]
		inbound.Id += 100
		inbound.Up, inbound.Down = up, up
		inbound.ClientStats = []xray.ClientTraffic{{Email: scheduledSharedEmail, Up: up, Down: up, LastOnline: up, Enable: true, Total: 500, ResetCount: 1}}
		snap.Inbounds = append(snap.Inbounds, &inbound)
	}
	return snap
}

func runScheduledAccounting(t *testing.T, svc *InboundService, fence *NodeConfigFence, node *model.Node,
	snapshot *runtime.TrafficSnapshot, publish func(*runtime.TrafficSnapshot),
) error {
	t.Helper()
	stamp, err := fence.Capture(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.MergeScheduledNodeTraffic(t.Context(), node, snapshot, svc.BeginNodeOnlinePoll(node.Id), time.Now(), move, stamp, false, publish)
	return err
}

func TestScheduledSnapshotKeepsCanonicalSharedCounter(t *testing.T) {
	for _, transport := range []string{"legacy", "negotiated"} {
		t.Run(transport, func(t *testing.T) {
			db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "scheduled.db"))
			process := useOnlineTestProcess(t)
			fence := &NodeConfigFence{}
			svc := &InboundService{}
			revision := ""
			low := int64(80)
			if transport == "negotiated" {
				revision, low = "revision", 100
			}
			merge := func(snap *runtime.TrafficSnapshot, publish func(*runtime.TrafficSnapshot)) {
				t.Helper()
				if err := runScheduledAccounting(t, svc, fence, node, snap, publish); err != nil {
					t.Fatal(err)
				}
			}
			renewals := 1
			assertCounters := func(usage, baseline int64, dipped bool) {
				t.Helper()
				got := readTraffic(t, db, scheduledSharedEmail)
				assertUpDown(t, got, usage, usage, "scheduled accounting")
				var row model.NodeClientTraffic
				if err := db.Where("node_id = ? AND email = ?", node.Id, scheduledSharedEmail).Take(&row).Error; err != nil ||
					row.Up != baseline || row.Down != baseline || row.DippedWhileFrozen != dipped || row.ResetCount != renewals {
					t.Fatalf("baseline=%+v err=%v, want %d dipped=%t", row, err, baseline, dipped)
				}
			}
			setDirty := func(on bool) {
				t.Helper()
				if err := db.Model(node).Updates(map[string]any{"config_dirty": on, "config_dirty_at": 1}).Error; err != nil {
					t.Fatal(err)
				}
			}
			merge(scheduledSharedSnapshot(inbounds, revision, low, 100), nil)
			assertCounters(100, 100, false)
			setDirty(true)

			// A mismatched higher copy followed by a missing copy cannot reduce
			// the shared baseline. The verified attachment can still report presence.
			mismatch := scheduledSharedSnapshot(inbounds, revision, 80, 100)
			mismatch.Inbounds[1].Settings = strings.ReplaceAll(scheduledSharedSettings, scheduledSharedUUID, "22222222-2222-4222-8222-222222222222")
			mismatch.OnlineEmails = append(mismatch.OnlineEmails, "unverified")
			mismatch.Inbounds[0].ClientStats[0].LastOnline = 150
			merge(mismatch, func(metrics *runtime.TrafficSnapshot) {
				if !slices.Equal(metrics.OnlineEmails, []string{scheduledSharedEmail}) || len(metrics.Inbounds[0].ClientStats) != 0 {
					t.Errorf("unsafe metrics: emails=%v stats=%v", metrics.OnlineEmails, metrics.Inbounds[0].ClientStats)
				}
			})
			if got := process.GetOnlineClients(); !slices.Equal(got, []string{scheduledSharedEmail}) {
				t.Fatalf("legacy presence lost during dirty accounting: %v", got)
			}
			if got := process.GetNodeOnlineObservations(time.Now())[node.Id]; got.Failure != "unavailable" {
				t.Fatalf("partial coverage reported as complete: %+v", got)
			}
			assertCounters(100, 100, false)

			// Alternate the identity that verifies, then lose the higher copy.
			alternate := scheduledSharedSnapshot(inbounds, revision, low, 100)
			alternate.Inbounds[0].Settings = mismatch.Inbounds[1].Settings
			merge(alternate, nil)
			missing := scheduledSharedSnapshot(inbounds, revision, 80, 100)
			missing.Inbounds = missing.Inbounds[:1]
			merge(missing, nil)
			assertCounters(100, 100, false)
			if got := readTraffic(t, db, scheduledSharedEmail); got.LastOnline != 150 {
				t.Fatalf("verified LastOnline failed to advance or moved backward: %+v", got)
			}
			setDirty(false)
			merge(scheduledSharedSnapshot(inbounds, revision, low, 100), nil)
			assertCounters(100, 100, false)

			// The negotiated accumulator can prove this dip. The preceding
			// divergent legacy copies did not establish a stable domain.
			setDirty(true)
			merge(scheduledSharedSnapshot(inbounds, revision, 20, 20), nil)
			if revision != "" {
				assertCounters(100, 20, true)
				merge(scheduledSharedSnapshot(inbounds, revision, 45, 45), nil)
				assertCounters(125, 45, true)
			} else {
				assertCounters(100, 100, false)
				setDirty(false)
				merge(scheduledSharedSnapshot(inbounds, revision, 20, 20), nil)
				merge(scheduledSharedSnapshot(inbounds, revision, 45, 45), nil)
				assertCounters(125, 45, false)
			}

			// A stale high sample must respect the local inbound reset grace.
			setDirty(true)
			if err := db.Model(inbounds[0]).Updates(map[string]any{
				"up": 0, "down": 0, "last_traffic_reset_time": time.Now().UnixMilli(),
			}).Error; err != nil {
				t.Fatal(err)
			}
			merge(scheduledSharedSnapshot(inbounds, revision, 45, 45), nil)
			var inbound model.Inbound
			if err := db.Take(&inbound, inbounds[0].Id).Error; err != nil || inbound.Up != 0 || inbound.Down != 0 {
				t.Fatalf("snapshot undid inbound reset: inbound=%+v err=%v", inbound, err)
			}

			presence, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.PublishNodePresence(t.Context(), node, presence, node.Guid, &xray.NodeOnlineReport{
				Hosts: map[string]xray.NodeOnlineHost{node.Guid: {Emails: []string{}, Active: []string{}}},
			}, time.Now()); err != nil {
				t.Fatal(err)
			}
			merge(scheduledSharedSnapshot(inbounds, revision, 45, 45), nil)
			if got := process.GetOnlineClients(); len(got) != 0 {
				t.Fatalf("accounting overwrote newer heartbeat presence: %v", got)
			}

			// A genuine renewal is applied only once configuration is authoritative.
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", scheduledSharedEmail).Update("expiry_time", earlyAbs).Error; err != nil {
				t.Fatal(err)
			}
			renewal := scheduledSharedSnapshot(inbounds, revision, 10, 10)
			for _, inbound := range renewal.Inbounds {
				stat := &inbound.ClientStats[0]
				stat.Reset, stat.ResetCount, stat.ExpiryTime = 30, 2, lateAbs
			}
			merge(renewal, nil)
			if got := readTraffic(t, db, scheduledSharedEmail); got.ExpiryTime != earlyAbs {
				t.Fatalf("renewal took effect while dirty: %+v", got)
			}
			setDirty(false)
			merge(renewal, nil)
			got := readTraffic(t, db, scheduledSharedEmail)
			// One 30-day period fits between the deadlines, whatever number the node is at.
			if got.ExpiryTime != lateAbs || got.ResetCount != 1 {
				t.Fatalf("authoritative renewal did not take effect: %+v", got)
			}
			renewals = 2
			assertCounters(10, 10, false)

			// A capture preceding reset delivery cannot be merged afterward.
			stamp, err := fence.Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := queueNodeResets(db, []string{scheduledSharedEmail}, ResetByHand); err != nil {
				t.Fatal(err)
			}
			if err := svc.DeliverNodeResets(t.Context(), node.Id, &resetRecordingRuntime{}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, scheduledSharedSnapshot(inbounds, revision, 60, 60),
				svc.BeginNodeOnlinePoll(node.Id), time.Now(), move, stamp, false, nil); !errors.Is(err, ErrStaleNodeAccountingSnapshot) {
				t.Fatalf("sample predating reset delivery: %v", err)
			}
			// The node counts from zero since the delivery.
			assertCounters(10, 0, false)

			// A multi-device identity needs full reconciliation before its
			// snapshot counters can be used again.
			setDirty(true)
			if err := db.Exec("UPDATE clients SET wg_devices = ? WHERE email = ?",
				`[{"id":"device","publicKey":"peer-key"}]`, scheduledSharedEmail).Error; err != nil {
				t.Fatal(err)
			}
			merge(scheduledSharedSnapshot(inbounds, revision, 60, 60), func(metrics *runtime.TrafficSnapshot) {
				if len(metrics.OnlineEmails) != 0 || len(metrics.Inbounds[0].ClientStats) != 0 {
					t.Errorf("published unverifiable multi-device identity: %+v", metrics)
				}
			})
			assertCounters(10, 0, false)
		})
	}
}

func TestScheduledSnapshotPreservesLegacyCounterEpoch(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared_%t", shared), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "scheduled.db")
			db, node, inbounds := scheduledSharedFixture(t, path)
			if !shared {
				if err := db.Where("inbound_id = ?", inbounds[1].Id).Delete(&model.ClientInbound{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Delete(inbounds[1]).Error; err != nil {
					t.Fatal(err)
				}
			}
			svc, fence := &InboundService{}, &NodeConfigFence{}
			merge := func(counter, usage int64, dipped bool) {
				t.Helper()
				snap := scheduledSharedSnapshot(inbounds, "", counter, counter)
				if !shared {
					snap.Inbounds = snap.Inbounds[:1]
				}
				if err := runScheduledAccounting(t, svc, fence, node, snap, nil); err != nil {
					t.Fatal(err)
				}
				assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), usage, usage, "legacy counter epoch")
				var row model.NodeClientTraffic
				if err := db.Where("node_id = ? AND email = ?", node.Id, scheduledSharedEmail).Take(&row).Error; err != nil ||
					row.Up != counter || row.Down != counter || row.DippedWhileFrozen != dipped {
					t.Fatalf("baseline=%+v err=%v, want %d dipped=%t", row, err, counter, dipped)
				}
			}
			if err := db.Model(&model.ClientInbound{}).Where("incarnation <> ''").UpdateColumn("incarnation", "").Error; err != nil {
				t.Fatal(err)
			}
			merge(100, 100, false)
			if err := database.InitDB(path); err != nil {
				t.Fatal(err)
			}
			db = database.GetDB()
			if err := (&NodeService{}).MarkNodeDirty(node.Id); err != nil {
				t.Fatal(err)
			}
			first := scheduledSharedSnapshot(inbounds, "", 20, 20)
			if !shared {
				first.Inbounds = first.Inbounds[:1]
			}
			if err := runScheduledAccounting(t, svc, fence, node, first, nil); err != nil {
				t.Fatal(err)
			}
			assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "unproven dip after membership upgrade")
			var baseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", node.Id, scheduledSharedEmail).Take(&baseline).Error; err != nil ||
				baseline.Up != 100 || baseline.Down != 100 || baseline.DippedWhileFrozen {
				t.Fatalf("upgrade changed prior counter evidence: baseline=%+v error=%v", baseline, err)
			}
			merge(100, 100, false)
			if shared {
				// Shrinking both rosters leaves a complete current observation,
				// but its source differs from the one that set the baseline.
				var link model.ClientInbound
				if err := db.Where("inbound_id = ?", inbounds[1].Id).Take(&link).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Delete(&link).Error; err != nil {
					t.Fatal(err)
				}
				smaller := scheduledSharedSnapshot(inbounds, "", 20, 100)
				smaller.Inbounds = smaller.Inbounds[:1]
				if err := runScheduledAccounting(t, svc, fence, node, smaller, nil); err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&link).Error; err != nil {
					t.Fatal(err)
				}
				merge(100, 100, false)
				// Reattaching the same credentials creates a new local
				// membership even if the peer reports the same roster.
				if err := db.Delete(&link).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&link).Error; err != nil {
					t.Fatal(err)
				}
				if err := runScheduledAccounting(t, svc, fence, node, scheduledSharedSnapshot(inbounds, "", 20, 20), nil); err != nil {
					t.Fatal(err)
				}
				merge(100, 100, false)
			}
			merge(20, 100, true)
			merge(80, 160, true)
			merge(120, 200, true)
			if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("config_dirty", false).Error; err != nil {
				t.Fatal(err)
			}
			merge(120, 200, false)
		})
	}
}

func TestScheduledReconcileQueuesBehindForeground(t *testing.T) {
	db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "scheduled.db"))
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	type push struct{ path, settings string }
	pushed := make(chan push, len(inbounds))
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var obj any
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog", "/panel/api/inbounds/list":
			obj = []runtime.RemoteInboundOption{
				{Id: 41, Tag: inbounds[0].Tag, Port: inbounds[0].Port, Protocol: model.VLESS},
				{Id: 42, Tag: inbounds[1].Tag, Port: inbounds[1].Port, Protocol: model.VLESS},
			}
		case "/panel/api/inbounds/update/41", "/panel/api/inbounds/update/42":
			select {
			case pushed <- push{path: r.URL.Path, settings: r.FormValue("settings")}:
			default:
				t.Error("duplicate reconcile push")
			}
		default:
			t.Errorf("unexpected node request %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": obj})
	}))
	t.Cleanup(peer.Close)
	addr := peer.Listener.Addr().(*net.TCPAddr)
	if err := db.Model(node).Updates(map[string]any{
		"scheme": "http", "address": addr.IP.String(), "port": addr.Port, "base_path": "/", "api_token": "fixture",
		"allow_private_address": true, "config_dirty": true, "config_dirty_at": 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	mgr := runtime.NewManager(runtime.LocalDeps{})
	foreground := reserveNodeConfigTurn(node.Id, 1, nodeClientDelta)
	defer foreground.release()
	laterInbound := reserveNodeConfigTurn(node.Id, 2, nodeClientDelta)
	defer laterInbound.release()
	type result struct {
		cleared bool
		dirtyAt int64
		err     error
	}
	waiting := make(chan result, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		cleared, dirtyAt, err := (&InboundService{}).ReconcileScheduledNode(ctx, mgr, node, &NodeConfigFence{})
		waiting <- result{cleared: cleared, dirtyAt: dirtyAt, err: err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		nodeConfigDispatchMu.Lock()
		reserved := foreground.queue.reconciles == 1
		nodeConfigDispatchMu.Unlock()
		if reserved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reconcile could not reserve a place behind foreground work")
		}
		time.Sleep(time.Millisecond)
	}
	var latestComment string
	for i := range 3 {
		latestComment = fmt.Sprintf("queued-client-%d", i)
		settings := strings.Replace(scheduledSharedSettings, `"enable":true`, fmt.Sprintf(`"enable":true,"comment":%q`, latestComment), 1)
		mutation := beginInboundClientMutation(inbounds[0].Id)
		err := mutation.commit(inbounds[0], nodeClientDelta, func(tx *gorm.DB) error {
			if err := tx.Model(&model.ClientRecord{}).Where("email = ?", scheduledSharedEmail).Update("comment", latestComment).Error; err != nil {
				return err
			}
			return tx.Model(&model.Inbound{}).Where("id = ?", inbounds[0].Id).Update("settings", settings).Error
		})
		suppressed := mutation.turn == nil
		mutation.close()
		if err != nil || !suppressed {
			t.Fatalf("queued client commit did not fold into reconcile: suppressed=%t err=%v", suppressed, err)
		}
	}
	var queued model.Node
	if err := db.Take(&queued, node.Id).Error; err != nil || queued.ConfigDirtyAt <= node.ConfigDirtyAt {
		t.Fatalf("dirty generation did not advance from %d: node=%+v err=%v", node.ConfigDirtyAt, queued, err)
	}
	deleteTurn := reserveNodeConfigTurn(node.Id, 0, nodeFullClientDelete)
	defer deleteTurn.release()
	foreground.release()
	select {
	case got := <-waiting:
		t.Fatalf("reconcile overtook the other admitted inbound: %+v", got)
	default:
	}
	laterInbound.release()
	select {
	case got := <-waiting:
		if !got.cleared || got.dirtyAt != queued.ConfigDirtyAt || got.err != nil {
			t.Fatalf("reconcile did not apply the queued generation %d: %+v", queued.ConfigDirtyAt, got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("reconcile was starved by foreground deltas")
	}
	if err := db.Take(&queued, node.Id).Error; err != nil || queued.ConfigDirty {
		t.Fatalf("reconcile left the node dirty: %+v err=%v", queued, err)
	}
	if len(pushed) != 2 {
		t.Fatalf("expected both inbounds to be pushed, got %d", len(pushed))
	}
	gotChangedInbound := false
	for range inbounds {
		got := <-pushed
		if strings.HasSuffix(got.path, "/41") {
			gotChangedInbound = true
			if !strings.Contains(got.settings, latestComment) {
				t.Fatalf("queued mutation was not on the wire: %s", got.settings)
			}
		}
	}
	if !gotChangedInbound {
		t.Fatal("reconciliation did not push the changed inbound")
	}
	deleteCtx, cancelDelete := context.WithTimeout(ctx, time.Second)
	defer cancelDelete()
	if !deleteTurn.wait(deleteCtx) {
		t.Fatal("the queued delete did not follow reconciliation")
	}

	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, _, err := (&InboundService{}).ReconcileScheduledNode(canceled, mgr, node, &NodeConfigFence{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceling a queued reconcile: %v", err)
	}
	deleteTurn.release()
	if turn := reserveNodeConfigTurn(node.Id, 1, nodeClientDelta); turn == nil {
		t.Fatal("canceled reconcile left a reserved turn")
	} else {
		turn.release()
	}
}

func TestScheduledSnapshotPostgresDoesNotReplayFencedUsage(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	for _, startDirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("start_dirty_%t", startDirty), func(t *testing.T) {
			db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "scheduled.db"))
			if err := runScheduledAccounting(t, &InboundService{}, &NodeConfigFence{}, node,
				scheduledSharedSnapshot(inbounds, "rev", 100, 100), nil); err != nil {
				t.Fatal(err)
			}
			if startDirty {
				if err := db.Model(node).Update("config_dirty", true).Error; err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			dirtyDone := make(chan error, 1)
			dirtyStarted := false
			defer func() {
				if dirtyStarted {
					if err := <-dirtyDone; err != nil {
						t.Errorf("concurrent dirty update failed: %v", err)
					}
				}
			}()
			const hook = "test:scheduled_accounting_conflict"
			if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table != "node_client_traffics" {
					return
				}
				calls++
				if !startDirty && calls == 1 {
					// Attempt 1 holds the early node row lock; stage the concurrent dirty write before rollback.
					ev := nodeIPTestBackend(tx)
					if ev.Err != nil {
						tx.AddError(ev.Err)
						return
					}
					dirtyStarted = true
					go func() {
						dirtyDone <- db.Model(node).Update("config_dirty", true).Error
					}()
					waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancelWait()
					ticker := time.NewTicker(5 * time.Millisecond)
					defer ticker.Stop()
					for {
						var waiter int
						if qErr := db.WithContext(waitCtx).Raw(
							`SELECT pid FROM pg_stat_activity WHERE pid <> ? AND ? = ANY(pg_blocking_pids(pid)) LIMIT 1`,
							ev.PID, ev.PID,
						).Scan(&waiter).Error; qErr != nil {
							tx.AddError(qErr)
							break
						}
						if waiter != 0 {
							break
						}
						select {
						case <-waitCtx.Done():
							tx.AddError(waitCtx.Err())
							goto injectConflict
						case <-ticker.C:
						}
					}
				}
			injectConflict:
				tx.AddError(&pgconn.PgError{Code: "40001"})
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })
			const waitHook = "test:scheduled_accounting_conflict_dirty_visible"
			if err := db.Callback().Query().Before("gorm:query").Register(waitHook, func(tx *gorm.DB) {
				if !startDirty && dirtyStarted && calls == 1 && tx.Statement.Table == "nodes" {
					if err := <-dirtyDone; err != nil {
						tx.AddError(err)
					}
					dirtyStarted = false
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Callback().Query().Remove(waitHook) })
			err := runScheduledAccounting(t, &InboundService{}, &NodeConfigFence{}, node,
				scheduledSharedSnapshot(inbounds, "rev", 110, 110), func(*runtime.TrafficSnapshot) {
					t.Error("rolled-back metrics were published")
				})
			if !isNodeSerializationFailure(err) || calls != 1 || !startDirty && !errors.Is(err, ErrStaleNodeAccountingSnapshot) {
				t.Fatalf("wanted stale sample rejected, attempts=%d err=%v", calls, err)
			}
			assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 100, 100, "after rollback")
		})
	}
}
