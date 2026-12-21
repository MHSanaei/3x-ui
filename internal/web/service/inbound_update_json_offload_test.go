package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// Unchanged FromNodeSync settings must not be re-encoded inside runSerializedTx (#7652).
func TestUpdateInboundFromNodeSyncPreservesUnchangedCompactSettings(t *testing.T) {
	setupConflictDB(t)
	probe := &inboundOpsProbe{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(probe)

	compactSettings := `{"clients":[{"email":"compact@node","enable":true,"id":"aaaaaaaa-0000-0000-0000-000000000721","created_at":1700000000000,"updated_at":1700000500000}],"decryption":"none"}`
	ib := mkInbound(t, 53121, model.VLESS, compactSettings)

	push := *ib
	push.Remark = "remark-only-change"
	push.Settings = compactSettings
	if _, _, err := (&InboundService{FromNodeSync: true}).UpdateInboundContext(context.Background(), &push); err != nil {
		t.Fatalf("UpdateInboundContext: %v", err)
	}

	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
		t.Fatalf("reload inbound: %v", err)
	}
	if stored.Settings != compactSettings {
		t.Fatalf("stored.Settings was re-encoded:\ngot:  %s\nwant: %s", stored.Settings, compactSettings)
	}
	if strings.Contains(stored.Settings, "\n") {
		t.Fatalf("expected compact JSON without pretty-print re-encode, got: %s", stored.Settings)
	}

	// Replaying the same push must still hit #7674's receipt fast path without writing.
	db := database.GetDB()
	var inboundUpdates atomic.Int64
	const cbName = "test:count_inbound_updates_receipt"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "inbounds" {
			inboundUpdates.Add(1)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	probe.mu.Lock()
	probe.ops = nil
	probe.mu.Unlock()
	replay := *ib
	replay.Remark = "remark-only-change"
	replay.Settings = compactSettings
	if _, needRestart, err := (&InboundService{FromNodeSync: true}).UpdateInboundContext(context.Background(), &replay); err != nil {
		t.Fatalf("replay UpdateInboundContext: %v", err)
	} else if needRestart {
		t.Fatal("replay set needRestart = true")
	}
	if inboundUpdates.Load() != 0 {
		t.Fatalf("replay ran %d inbound updates, want 0", inboundUpdates.Load())
	}
	if ops := probe.recorded(); len(ops) != 0 {
		t.Fatalf("replay emitted runtime ops %v, want none", ops)
	}
}

func TestInboundSettingsWithoutClientsEqualParity(t *testing.T) {
	a := `{"decryption":"none","clients":[{"email":"a","id":"1"}],"fallbacks":[{"dest":80}]}`
	b := `{
  "fallbacks": [ { "dest": 80 } ],
  "decryption": "none",
  "clients": [{"email":"b","id":"2"},{"email":"c","id":"3"}]
}`
	if !inboundSettingsWithoutClientsEqual(a, b) {
		t.Fatal("expected equal when only clients and formatting differ")
	}
	diffDecryption := `{"decryption":"mlkem768x25519plus.native.0rtt.key","clients":[{"email":"a","id":"1"}],"fallbacks":[{"dest":80}]}`
	if inboundSettingsWithoutClientsEqual(a, diffDecryption) {
		t.Fatal("expected unequal when non-client decryption field differs")
	}
	missingKey := `{"decryption":"none","clients":[]}`
	if inboundSettingsWithoutClientsEqual(a, missingKey) {
		t.Fatal("expected unequal when fallbacks key is missing")
	}
	if inboundSettingsWithoutClientsEqual("{bad", "{other") {
		t.Fatal("expected unequal for distinct malformed JSON strings")
	}
	if !inboundSettingsWithoutClientsEqual("{bad", "{bad") {
		t.Fatal("expected equal for identical malformed JSON strings")
	}
}

// Deferred snapshot builder must match local runtime / node push rules across protocols (#7652).
func TestBuildRuntimeInboundFromSnapshotParity(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	t.Run("vless with managed fallbacks and disabled clients", func(t *testing.T) {
		settings := `{"decryption":"none","encryption":"mlkem768x25519plus.native.0rtt.pub","clients":[` +
			`{"email":"enabled@snap","id":"aaaaaaaa-0000-0000-0000-000000000731","enable":true},` +
			`{"email":"json-off@snap","id":"aaaaaaaa-0000-0000-0000-000000000732","enable":false},` +
			`{"email":"stat-off@snap","id":"aaaaaaaa-0000-0000-0000-000000000733","enable":true}` +
			`]}`
		ib := mkInbound(t, 53131, model.VLESS, settings)
		ib.StreamSettings = `{"network":"tcp","security":"tls"}`
		if err := db.Save(ib).Error; err != nil {
			t.Fatalf("save inbound: %v", err)
		}
		if err := (&FallbackService{}).SetByMaster(ib.Id, []FallbackInput{{Dest: "8080", Alpn: "h2", Path: "/fb", Xver: 1}}); err != nil {
			t.Fatalf("seed fallback: %v", err)
		}
		mkTraffic(t, ib.Id, "enabled@snap", 0, 0, 0, 0, true)
		mkTraffic(t, ib.Id, "json-off@snap", 0, 0, 0, 0, true)
		mkTraffic(t, ib.Id, "stat-off@snap", 0, 0, 0, 0, false)

		clients, err := ParseInboundSettingsClients(ib.Settings)
		if err != nil {
			t.Fatalf("ParseInboundSettingsClients: %v", err)
		}
		snap, err := svc.loadRuntimeInboundSnapshot(db, ib, clientEmailsFromClients(clients), true)
		if err != nil {
			t.Fatalf("loadRuntimeInboundSnapshot: %v", err)
		}
		built, err := buildRuntimeInboundFromSnapshot(ib, snap)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot: %v", err)
		}
		localBuilt, err := svc.buildInboundForLocalRuntime(db, ib)
		if err != nil {
			t.Fatalf("buildInboundForLocalRuntime: %v", err)
		}
		if built.Settings != localBuilt.Settings {
			t.Fatalf("snapshot builder diverged from buildInboundForLocalRuntime:\ngot:  %s\nwant: %s", built.Settings, localBuilt.Settings)
		}

		// Fallbacks attached for local runtime must match buildInboundForNodePush.
		nodePushBuilt, err := svc.buildInboundForNodePush(db, ib)
		if err != nil {
			t.Fatalf("buildInboundForNodePush: %v", err)
		}
		var parsedRuntime, parsedPush map[string]any
		if err := json.Unmarshal([]byte(built.Settings), &parsedRuntime); err != nil {
			t.Fatalf("unmarshal runtime settings: %v", err)
		}
		if err := json.Unmarshal([]byte(nodePushBuilt.Settings), &parsedPush); err != nil {
			t.Fatalf("unmarshal node-push settings: %v", err)
		}
		fbRuntime, _ := json.Marshal(parsedRuntime["fallbacks"])
		fbPush, _ := json.Marshal(parsedPush["fallbacks"])
		if string(fbRuntime) != string(fbPush) || !strings.Contains(string(fbRuntime), "8080") {
			t.Fatalf("fallbacks mismatch: runtime=%s nodePush=%s", fbRuntime, fbPush)
		}
		if _, hasEnc := parsedRuntime["encryption"]; hasEnc {
			t.Fatal("VLESS encryption key was not stripped from runtime config")
		}
		gotClients, _ := parsedRuntime["clients"].([]any)
		if len(gotClients) != 1 || gotClients[0].(map[string]any)["email"] != "enabled@snap" {
			t.Fatalf("unexpected runtime clients: %#v", gotClients)
		}

		// With byStatsRow=false (running config view), stat-off stays while json-off is stripped.
		runningSnap, err := svc.loadRuntimeInboundSnapshot(db, ib, clientEmailsFromClients(clients), false)
		if err != nil {
			t.Fatalf("loadRuntimeInboundSnapshot(running): %v", err)
		}
		runningBuilt, err := buildRuntimeInboundFromSnapshot(ib, runningSnap)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot(running): %v", err)
		}
		var parsedRunning map[string]any
		if err := json.Unmarshal([]byte(runningBuilt.Settings), &parsedRunning); err != nil {
			t.Fatalf("unmarshal running settings: %v", err)
		}
		runningClients, _ := parsedRunning["clients"].([]any)
		if len(runningClients) != 2 {
			t.Fatalf("running clients len = %d, want 2 (enabled + stat-off)", len(runningClients))
		}

		// Managed fallback + active VLESS server decryption must fail with InboundFallbackInvalid on both paths.
		encrypted := *ib
		encrypted.Settings = `{"decryption":"mlkem768x25519plus.native.0rtt.priv","clients":[]}`
		if _, err := buildRuntimeInboundFromSnapshot(&encrypted, snap); !errors.Is(err, wirecodec.InboundFallbackInvalid) || !strings.Contains(err.Error(), "server decryption") {
			t.Fatalf("buildRuntimeInboundFromSnapshot conflict err = %v, want InboundFallbackInvalid with server decryption", err)
		}
		if _, err := svc.buildInboundForNodePush(db, &encrypted); !errors.Is(err, wirecodec.InboundFallbackInvalid) || !strings.Contains(err.Error(), "server decryption") {
			t.Fatalf("buildInboundForNodePush conflict err = %v, want InboundFallbackInvalid with server decryption", err)
		}
	})

	t.Run("shadowsocks-2022 and tuic parity", func(t *testing.T) {
		key16 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
		ss := mkInbound(t, 53132, model.Shadowsocks,
			`{"method":"2022-blake3-aes-128-gcm","password":"`+key16+`","network":"tcp","clients":[{"email":"ss@snap","password":"`+key16+`","enable":true}]}`)
		mkTraffic(t, ss.Id, "ss@snap", 0, 0, 0, 0, true)
		ssClients, err := ParseInboundSettingsClients(ss.Settings)
		if err != nil {
			t.Fatalf("ParseInboundSettingsClients(ss): %v", err)
		}
		ssSnap, err := svc.loadRuntimeInboundSnapshot(db, ss, clientEmailsFromClients(ssClients), true)
		if err != nil {
			t.Fatalf("loadRuntimeInboundSnapshot(ss): %v", err)
		}
		ssBuilt, err := buildRuntimeInboundFromSnapshot(ss, ssSnap)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot(ss): %v", err)
		}
		ssLocal, err := svc.buildInboundForLocalRuntime(db, ss)
		if err != nil {
			t.Fatalf("buildInboundForLocalRuntime(ss): %v", err)
		}
		if ssBuilt.Settings != ssLocal.Settings {
			t.Fatalf("ss runtime settings diverged:\ngot:  %s\nwant: %s", ssBuilt.Settings, ssLocal.Settings)
		}

		tuic := mkInbound(t, 53133, model.TUIC,
			`{"clients":[{"email":"tuic@snap","id":"aaaaaaaa-0000-0000-0000-000000000734","password":"pw","enable":true}]}`)
		mkTraffic(t, tuic.Id, "tuic@snap", 0, 0, 0, 0, true)
		tuicClients, err := ParseInboundSettingsClients(tuic.Settings)
		if err != nil {
			t.Fatalf("ParseInboundSettingsClients(tuic): %v", err)
		}
		tuicSnap, err := svc.loadRuntimeInboundSnapshot(db, tuic, clientEmailsFromClients(tuicClients), true)
		if err != nil {
			t.Fatalf("loadRuntimeInboundSnapshot(tuic): %v", err)
		}
		tuicBuilt, err := buildRuntimeInboundFromSnapshot(tuic, tuicSnap)
		if err != nil {
			t.Fatalf("buildRuntimeInboundFromSnapshot(tuic): %v", err)
		}
		tuicLocal, err := svc.buildInboundForLocalRuntime(db, tuic)
		if err != nil {
			t.Fatalf("buildInboundForLocalRuntime(tuic): %v", err)
		}
		if tuicBuilt.Settings != tuicLocal.Settings || !strings.Contains(tuicBuilt.Settings, `"traffic_id"`) {
			t.Fatalf("tuic runtime settings mismatch or missing traffic_id:\ngot:  %s\nwant: %s", tuicBuilt.Settings, tuicLocal.Settings)
		}
	})
}

func TestStripDisabledClientsLegacyTypedFieldStillFiltersTrafficDisabled(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	ib := mkInbound(t, 53189, model.VLESS, `{"clients":[
		{"email":"legacy-enabled@snap","id":"aaaaaaaa-0000-0000-0000-000000000741","enable":true,"totalGB":"0"},
		{"email":"legacy-disabled@snap","id":"aaaaaaaa-0000-0000-0000-000000000742","enable":true,"totalGB":"0"}
	],"decryption":"none"}`)
	mkTraffic(t, ib.Id, "legacy-enabled@snap", 0, 0, 0, 0, true)
	mkTraffic(t, ib.Id, "legacy-disabled@snap", 0, 0, 0, 0, false)

	if _, err := ParseInboundSettingsClients(ib.Settings); err == nil {
		t.Fatal("expected legacy string totalGB to fail typed client decoding")
	}
	built, err := (&InboundService{}).buildInboundForLocalRuntime(db, ib)
	if err != nil {
		t.Fatalf("buildInboundForLocalRuntime: %v", err)
	}
	if !strings.Contains(built.Settings, "legacy-enabled@snap") || strings.Contains(built.Settings, "legacy-disabled@snap") {
		t.Fatalf("expected only the traffic-enabled client, got %s", built.Settings)
	}
}

func BenchmarkUpdateInboundFromNodeSyncLargeSettings(b *testing.B) {
	setupBulkDB(b)
	probe := &inboundOpsProbe{}
	prevRuntime := runtime.GetManager()
	mgr := runtime.NewManager(runtime.LocalDeps{})
	mgr.SetLocalRuntimeOverride(probe)
	runtime.SetManager(mgr)
	b.Cleanup(func() { runtime.SetManager(prevRuntime) })

	const numClients = 2000
	clients := make([]model.Client, numClients)
	for i := range numClients {
		clients[i] = model.Client{
			Email:     fmt.Sprintf("user-%05d@bench.local", i),
			ID:        fmt.Sprintf("aaaaaaaa-0000-0000-0000-%012d", i+1),
			Enable:    true,
			SubID:     fmt.Sprintf("sub-%05d", i),
			CreatedAt: 1700000000000,
			UpdatedAt: 1700000500000,
		}
	}
	raw, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if err != nil {
		b.Fatalf("marshal bench settings: %v", err)
	}
	compact := string(raw)
	ib := &model.Inbound{
		UserId:         1,
		Tag:            "bench-vless",
		Remark:         "bench-0",
		Enable:         true,
		Port:           53190,
		Protocol:       model.VLESS,
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Settings:       compact,
	}
	svc := &InboundService{FromNodeSync: true}
	created, _, err := svc.AddInboundContext(context.Background(), ib)
	if err != nil {
		b.Fatalf("seed AddInboundContext: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		push := *created
		push.Remark = fmt.Sprintf("bench-%d", i+1)
		push.Settings = compact
		if _, _, err := svc.UpdateInboundContext(context.Background(), &push); err != nil {
			b.Fatalf("UpdateInboundContext iter %d: %v", i, err)
		}
	}
}
