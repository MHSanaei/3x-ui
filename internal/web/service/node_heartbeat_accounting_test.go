package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeAccountingAndHeartbeatSQLiteCompatible(t *testing.T) {
	t.Run("structural_warm_and_fenced_on_single_connection_pool", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "sqlite-one-conn.db"))
		startSerializedWriter(t)
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { sqlDB.SetMaxOpenConns(10) })

		svc, fence := &InboundService{}, &NodeConfigFence{}
		steps := []struct {
			dirty bool
			rev   string
			up    int64
		}{
			{false, "rev-1", 100},
			{false, "rev-1", 120},
			{false, "rev-1", 140},
			{true, "rev-1", 170},
			{true, "", 200},
		}
		for i, step := range steps {
			if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("config_dirty", step.dirty).Error; err != nil {
				t.Fatal(err)
			}
			sampled, err := (&NodeService{}).GetById(node.Id)
			if err != nil {
				t.Fatal(err)
			}
			stamp, err := fence.Capture(t.Context(), sampled)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), sampled.Id)
			if err != nil {
				t.Fatal(err)
			}
			published := 0
			ctx, diag := snapshotdiag.New(t.Context())
			if _, err := svc.MergeScheduledNodeTraffic(ctx, sampled, scheduledSharedSnapshot(inbounds, step.rev, step.up, step.up),
				svc.BeginNodeOnlinePoll(sampled.Id), time.Now(), move, stamp, false, func(*runtime.TrafficSnapshot) { published++ }); err != nil {
				t.Fatalf("step %d (dirty=%t rev=%q) failed: %v", i, step.dirty, step.rev, err)
			}
			if published != 1 {
				t.Fatalf("step %d published=%d, want 1", i, published)
			}
			if step.dirty != diag.AccountingFenced {
				t.Fatalf("step %d fenced=%t, want %t", i, diag.AccountingFenced, step.dirty)
			}
		}
		assertUpDown(t, readTraffic(t, db, scheduledSharedEmail), 200, 200, "sqlite exact accounting")
	})

	t.Run("heartbeat_enrollment_checks_guid_restart_and_cancel", func(t *testing.T) {
		db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "sqlite-hb.db"))
		process := useOnlineTestProcess(t)
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
			"uptime_secs": uint64(400), "scheme": "http", "address": "127.0.0.1", "port": 2053,
			"base_path": "/", "api_token": "token", "allow_private_address": true,
		}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}

		// Canceled context fails before modifying the node row.
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(canceled, sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(), UptimeSecs: 450,
		})
		if !errors.Is(err, context.Canceled) || updated {
			t.Fatalf("canceled heartbeat: updated=%t err=%v", updated, err)
		}

		// Normal heartbeat updates telemetry and learns GUID without clearing online polls.
		poll := process.BeginNodeOnlinePoll(sampled.Id)
		poll.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")
		updated, err = (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(), LatencyMs: 17, UptimeSecs: 450,
		})
		if err != nil || !updated {
			t.Fatalf("normal heartbeat failed: updated=%t err=%v", updated, err)
		}
		if !slices.Equal(process.GetOnlineClients(), []string{scheduledSharedEmail}) {
			t.Fatalf("normal heartbeat cleared online clients: %v", process.GetOnlineClients())
		}

		// Uptime regression invalidates online polls.
		updated, err = (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: time.Now().Unix(), LatencyMs: 18, UptimeSecs: 5,
		})
		if err != nil || !updated {
			t.Fatalf("restart heartbeat failed: updated=%t err=%v", updated, err)
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("restart heartbeat kept stale online clients: %v", got)
		}

		// Disabled or re-enrolled node rejects stale heartbeat cleanly.
		if err := (&NodeService{}).SetEnable(sampled.Id, false); err != nil {
			t.Fatal(err)
		}
		updated, err = (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "offline", LastError: "stale", LastHeartbeat: time.Now().Unix(),
		})
		if err != nil || updated {
			t.Fatalf("disabled node accepted stale heartbeat: updated=%t err=%v", updated, err)
		}
	})

	t.Run("set_inbound_sub_sort_index_marks_node_dirty_via_serialized_writer", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "sqlite-sort.db"))
		startSerializedWriter(t)
		svc := &InboundService{}
		if err := svc.SetInboundSubSortIndex(inbounds[0].Id, 42); err != nil {
			t.Fatalf("SetInboundSubSortIndex failed: %v", err)
		}
		var ib model.Inbound
		if err := db.Take(&ib, inbounds[0].Id).Error; err != nil {
			t.Fatal(err)
		}
		if ib.SubSortIndex != 42 {
			t.Fatalf("SubSortIndex=%d, want 42", ib.SubSortIndex)
		}
		var updatedNode model.Node
		if err := db.Take(&updatedNode, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if !updatedNode.ConfigDirty {
			t.Fatal("SetInboundSubSortIndex did not mark node dirty")
		}
	})

	t.Run("out_of_order_manual_and_scheduled_probes_and_disabled_manual_test", func(t *testing.T) {
		db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "sqlite-hb-order.db"))
		process := useOnlineTestProcess(t)
		baseTS := time.Now().Unix()
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
			"last_heartbeat": baseTS + 10, "uptime_secs": uint64(500), "scheme": "http",
			"address": "127.0.0.1", "port": 2053, "base_path": "/", "api_token": "token", "allow_private_address": true,
		}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		poll := process.BeginNodeOnlinePoll(sampled.Id)
		poll.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")

		// Delayed older probes (scheduled and manual) are rejected atomically without side effects.
		for _, manual := range []bool{false, true} {
			patch := HeartbeatPatch{Status: "offline", Guid: "old-guid", LastHeartbeat: baseTS + 5, UptimeSecs: 2}
			var updated bool
			if manual {
				updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), sampled, patch)
			} else {
				updated, err = (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, patch)
			}
			if err != nil || updated {
				t.Fatalf("manual=%t stale probe accepted: updated=%t err=%v", manual, updated, err)
			}
		}
		if !slices.Equal(process.GetOnlineClients(), []string{scheduledSharedEmail}) {
			t.Fatalf("stale probe cleared online clients: %v", process.GetOnlineClients())
		}

		// Newer observation with lower uptime is a real reboot and invalidates online polls.
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 15, UptimeSecs: 3,
		})
		if err != nil || !updated {
			t.Fatalf("reboot probe rejected: updated=%t err=%v", updated, err)
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("reboot probe kept stale online clients: %v", got)
		}

		// Disabled node accepts manual probe for matching binding and rejects after endpoint change.
		if err := (&NodeService{}).SetEnable(sampled.Id, false); err != nil {
			t.Fatal(err)
		}
		disabled, err := (&NodeService{}).GetById(sampled.Id)
		if err != nil {
			t.Fatal(err)
		}
		updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), disabled, HeartbeatPatch{
			Status: "online", Guid: disabled.Guid, LastHeartbeat: baseTS + 20, UptimeSecs: 8,
		})
		if err != nil || !updated {
			t.Fatalf("disabled manual probe failed: updated=%t err=%v", updated, err)
		}
		if err := db.Model(&model.Node{}).Where("id = ?", sampled.Id).Update("port", 2099).Error; err != nil {
			t.Fatal(err)
		}
		updated, err = (&NodeService{}).UpdateHeartbeatForManualProbe(t.Context(), disabled, HeartbeatPatch{
			Status: "offline", LastHeartbeat: baseTS + 25,
		})
		if err != nil || updated {
			t.Fatalf("edited disabled node accepted stale manual probe: updated=%t err=%v", updated, err)
		}
	})

	t.Run("concurrent_cas_transition_race_and_sql_stale_rejection", func(t *testing.T) {
		db, node, inbounds := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "hb-cas-race.db"))
		process := useOnlineTestProcess(t)
		baseTS := time.Now().Unix()
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Updates(map[string]any{
			"last_heartbeat": baseTS, "uptime_secs": uint64(100), "scheme": "http",
			"address": "127.0.0.1", "port": 2053, "base_path": "/", "api_token": "token", "allow_private_address": true,
		}).Error; err != nil {
			t.Fatal(err)
		}
		sampled, err := (&NodeService{}).GetById(node.Id)
		if err != nil {
			t.Fatal(err)
		}
		poll := process.BeginNodeOnlinePoll(sampled.Id)
		poll.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")

		const baseline = "last-delivered"
		for _, inbound := range inbounds {
			if err := setInboundDeliveredFingerprintTx(db, inbound.Id, node.Id, baseline); err != nil {
				t.Fatal(err)
			}
		}
		assertBaseline := func(want string) {
			t.Helper()
			for _, inbound := range inbounds {
				var row model.Inbound
				if err := db.Select("node_delivered_fp").Take(&row, inbound.Id).Error; err != nil {
					t.Fatal(err)
				}
				if row.NodeDeliveredFp != want {
					t.Fatalf("inbound %d baseline = %q, want %q", inbound.Id, row.NodeDeliveredFp, want)
				}
			}
		}

		type pauseKey struct{}
		paused, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		var pauseOnce sync.Once
		const hook = "test:hb_cas_pause_before_update"
		if err := db.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
			if tx.Statement.Table == "nodes" && tx.Statement.Context.Value(pauseKey{}) != nil {
				pauseOnce.Do(func() {
					close(paused)
					<-release
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		bExited := make(chan struct{})
		closeUpdateHook := sync.OnceFunc(func() {
			unblock()
			<-bExited
			_ = db.Callback().Update().Remove(hook)
		})
		t.Cleanup(closeUpdateHook)

		// Case 1: newer reboot B (uptime 150) reads 100 and pauses; older A (uptime 200) commits first.
		// CAS misses once, re-reads 200, commits 150, and detects the reboot (150 < 200).
		type res struct {
			updated bool
			err     error
		}
		bDone := make(chan res, 1)
		go func() {
			defer close(bExited)
			u, e := (&NodeService{}).UpdateHeartbeatForEnrollment(context.WithValue(t.Context(), pauseKey{}, true), sampled, HeartbeatPatch{
				Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 10, UptimeSecs: 150,
			})
			bDone <- res{u, e}
		}()
		select {
		case <-paused:
		case <-time.After(5 * time.Second):
			t.Fatal("probe B did not reach the update hook")
		}
		updatedA, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 5, UptimeSecs: 200,
		})
		if err != nil || !updatedA {
			t.Fatalf("earlier probe A failed: updated=%t err=%v", updatedA, err)
		}
		unblock()
		select {
		case gotB := <-bDone:
			if gotB.err != nil || !gotB.updated {
				t.Fatalf("newer reboot probe B failed CAS retry: %+v", gotB)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("newer reboot probe B did not finish")
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("CAS retry missed reboot relative to concurrent probe A (150 < 200): %v", got)
		}

		// Case 2: a stale probe reads the old row, then loses the SQL CAS to a newer probe.
		closeUpdateHook()
		poll2 := process.BeginNodeOnlinePoll(sampled.Id)
		poll2.Publish(process, map[string][]string{sampled.Guid: {scheduledSharedEmail}}, nil, sampled.Guid, 1, time.Now(), "")
		paused2, release2 := make(chan bool, 1), make(chan struct{})
		unblock2 := sync.OnceFunc(func() { close(release2) })
		var pauseOnce2 sync.Once
		const queryHook = "test:hb_cas_pause_after_select"
		if err := db.Callback().Query().After("gorm:after_query").Register(queryHook, func(tx *gorm.DB) {
			if tx.Statement.Table == "nodes" && tx.Statement.Context.Value(pauseKey{}) != nil {
				pauseOnce2.Do(func() {
					_, inTransaction := tx.Statement.ConnPool.(gorm.TxCommitter)
					paused2 <- inTransaction
					<-release2
				})
			}
		}); err != nil {
			t.Fatal(err)
		}

		exited := make(chan struct{})
		t.Cleanup(func() {
			unblock2()
			<-exited
			_ = db.Callback().Query().Remove(queryHook)
		})

		staleDone := make(chan res, 1)
		go func() {
			defer close(exited)
			u, e := (&NodeService{}).UpdateHeartbeatForEnrollment(context.WithValue(t.Context(), pauseKey{}, true), sampled, HeartbeatPatch{
				Status: "offline", Guid: "stale-guid", LastHeartbeat: baseTS + 12, UptimeSecs: 5,
			})
			staleDone <- res{u, e}
		}()
		select {
		case inTransaction := <-paused2:
			if inTransaction {
				t.Fatal("stale probe holds a transaction at the pause")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stale probe did not read its predecessor")
		}
		updatedNewer, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 20, UptimeSecs: 250,
		})
		if err != nil || !updatedNewer {
			t.Fatalf("newer probe failed: updated=%t err=%v", updatedNewer, err)
		}
		unblock2()
		select {
		case gotStale := <-staleDone:
			if gotStale.err != nil || gotStale.updated {
				t.Fatalf("stale probe bypassed SQL CAS guard: %+v", gotStale)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stale probe did not finish")
		}
		var after model.Node
		if err := db.Take(&after, sampled.Id).Error; err != nil {
			t.Fatal(err)
		}
		if after.Status != "online" || after.UptimeSecs != 250 || after.LastHeartbeat != baseTS+20 {
			t.Fatalf("stale probe mutated newer row: %+v", after)
		}
		if !slices.Equal(process.GetOnlineClients(), []string{scheduledSharedEmail}) {
			t.Fatalf("rejected stale probe invalidated online polls: %v", process.GetOnlineClients())
		}

		assertBaseline(baseline)

		// Case 3: equal-second observation with lower uptime succeeds and detects reboot against exact predecessor.
		updatedEq, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: baseTS + 20, UptimeSecs: 10,
		})
		if err != nil || !updatedEq {
			t.Fatalf("equal-second reboot failed: updated=%t err=%v", updatedEq, err)
		}
		if got := process.GetOnlineClients(); len(got) != 0 {
			t.Fatalf("equal-second reboot did not invalidate online polls: %v", got)
		}
		assertBaseline(baseline)

		// A real swap clears only this enrollment's baseline and is atomic on error.
		other := model.Node{Name: "unrelated", Address: "127.0.0.1", Port: 2098, Enable: true}
		if err := db.Create(&other).Error; err != nil {
			t.Fatal(err)
		}
		otherInbound := model.Inbound{Tag: "unrelated-baseline", NodeID: &other.Id, Protocol: model.VLESS}
		if err := db.Create(&otherInbound).Error; err != nil {
			t.Fatal(err)
		}
		if err := setInboundDeliveredFingerprintTx(db, otherInbound.Id, other.Id, baseline); err != nil {
			t.Fatal(err)
		}
		swap := HeartbeatPatch{Status: "online", Guid: "replacement-guid", LastHeartbeat: baseTS + 21, UptimeSecs: 20}
		clearErr := errors.New("injected baseline clear failure")
		const clearHook = "test:heartbeat_baseline_clear_failure"
		if err := db.Callback().Raw().Before("gorm:raw").Register(clearHook, func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE inbounds SET node_delivered_fp = ''") {
				_ = tx.AddError(clearErr)
			}
		}); err != nil {
			t.Fatal(err)
		}
		removeClearHook := sync.OnceFunc(func() { _ = db.Callback().Raw().Remove(clearHook) })
		t.Cleanup(removeClearHook)
		nodeSvc := &NodeService{}
		if updated, err := nodeSvc.UpdateHeartbeatForEnrollment(t.Context(), sampled, swap); updated || !errors.Is(err, clearErr) {
			t.Fatalf("failed swap = %t, %v", updated, err)
		}
		assertBaseline(baseline)
		current, err := nodeSvc.GetById(node.Id)
		if err != nil || current.Guid != sampled.Guid {
			t.Fatalf("failed clear changed peer GUID: %v", err)
		}
		removeClearHook()
		if updated, err := nodeSvc.UpdateHeartbeatForEnrollment(t.Context(), sampled, swap); !updated || err != nil {
			t.Fatalf("accepted swap = %t, %v", updated, err)
		}
		assertBaseline("")
		if err := db.Take(&otherInbound, otherInbound.Id).Error; err != nil || otherInbound.NodeDeliveredFp != baseline {
			t.Fatalf("accepted swap touched unrelated baseline: %v", err)
		}
	})
}

// A runtime held-back report rides server status into the persisted node row
// and clears on the next heartbeat once a confirmed apply drops it.
func TestHeldBackReportSurvivesStatusHeartbeatAndClearsOnRecovery(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	db, node, _ := scheduledSharedFixture(t, filepath.Join(t.TempDir(), "sqlite-heldback.db"))
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewTestProcess(&xray.Config{}, filepath.Join(t.TempDir(), "config.json"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	t.Cleanup(SetXrayProcessForTest(process))

	const want = "Xray started, but a TUIC relay is not ready"
	// A settled IP cache keeps GetStatus from starting a background resolver.
	svc := &ServerService{cachedIPv4: "192.0.2.1", cachedIPv6: "N/A", nextIPv4Lookup: time.Now().Add(time.Hour), nextIPv6Lookup: time.Now().Add(time.Hour)}
	sampled, err := (&NodeService{}).GetById(node.Id)
	if err != nil {
		t.Fatal(err)
	}
	heartbeat := func(ts int64, state, xrayErr string) {
		t.Helper()
		updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(t.Context(), sampled, HeartbeatPatch{
			Status: "online", Guid: sampled.Guid, LastHeartbeat: ts, XrayState: state, XrayError: xrayErr,
		})
		if err != nil || !updated {
			t.Fatalf("heartbeat at %d: updated=%t err=%v", ts, updated, err)
		}
		var row model.Node
		if err := db.Take(&row, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if row.XrayError != xrayErr {
			t.Fatalf("persisted xray_error = %q, want %q", row.XrayError, xrayErr)
		}
	}

	xrayState.setTuicCause(want)
	status := svc.GetStatus(nil)
	if status.Xray.State != Running || status.Xray.ErrorMsg != want {
		t.Fatalf("server status xray = %q/%q, want running with the held-back report", status.Xray.State, status.Xray.ErrorMsg)
	}
	base := time.Now().Unix()
	heartbeat(base, string(status.Xray.State), status.Xray.ErrorMsg)

	xrayState.clearConfirmedApplyCauses()
	status = svc.GetStatus(nil)
	if status.Xray.ErrorMsg != "" {
		t.Fatalf("server status after recovery = %q, want empty", status.Xray.ErrorMsg)
	}
	heartbeat(base+1, string(status.Xray.State), status.Xray.ErrorMsg)

	// An old node whose status payload has no errorMsg decodes to an empty report.
	xrayState.setTuicCause(want)
	heartbeat(base+2, string(Running), want)
	var legacy struct {
		State    string `json:"state"`
		ErrorMsg string `json:"errorMsg"`
	}
	if err := json.Unmarshal([]byte(`{"state":"running"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	heartbeat(base+3, legacy.State, legacy.ErrorMsg)
}
