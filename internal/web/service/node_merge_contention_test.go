package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeMergeLetsSubscriptionTouchDuringClientReconciliationPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "contention.db"))
	node := &model.Node{Name: "merge-lock-window", Enable: true}
	seedNodeRow(t, db, node)
	svc := &InboundService{}
	const email = "subscription-touch@example.test"
	snapshot := func(up, quota int64) *runtime.TrafficSnapshot {
		settings := fmt.Sprintf(`{"clients":[{"email":%q,"subId":"touch-sub","enable":true,"totalGB":%d}]}`, email, quota)
		return snapshotWithClients(t, "contention", settings, xray.ClientTraffic{Email: email, Up: up, Enable: true, Total: quota})
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(100, 1000), false, false); err != nil {
		t.Fatal(err)
	}
	before := readTraffic(t, db, email)

	const touchedAt = 1730000000123
	probed := false
	var probeErr error
	if err := db.Callback().Update().Before("gorm:update").Register("test:touch_during_reconcile", func(tx *gorm.DB) {
		if tx.Statement.Table != "clients" || probed {
			return
		}
		probed = true
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		probeErr = db.WithContext(ctx).Transaction(func(other *gorm.DB) error {
			if err := other.Exec("SET LOCAL lock_timeout = '150ms'").Error; err != nil {
				return err
			}
			return other.Model(&xray.ClientTraffic{}).
				Where("email IN (SELECT email FROM clients WHERE sub_id = ?)", "touch-sub").
				Update("last_sub_fetch", touchedAt).Error
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(130, 2000), false, false); err != nil {
		t.Fatal(err)
	}
	if !probed || probeErr != nil {
		t.Fatalf("subscription update during client reconciliation: probed=%t err=%v", probed, probeErr)
	}
	if after := readTraffic(t, db, email); after.Up != before.Up+30 || after.Total != 2000 || after.LastSubFetch != touchedAt {
		t.Fatalf("merge or subscription touch lost data: before=%+v after=%+v", before, after)
	}
}

func TestNodeMergeBatchesBaselinesForActiveClients(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "batch.db"))
	node := &model.Node{Name: "batch-baselines", Enable: true}
	seedNodeRow(t, db, node)
	svc := &InboundService{}
	const clients = 24
	snapshot := func(up int64) *runtime.TrafficSnapshot {
		rows := make([]xray.ClientTraffic, 0, clients)
		entries := make([]model.Client, 0, clients)
		for i := range clients {
			email := fmt.Sprintf("batch-%d@x", i)
			rows = append(rows, xray.ClientTraffic{Email: email, Enable: true, Up: up})
			entries = append(entries, model.Client{Email: email, Enable: true})
		}
		return snapshotWithClients(t, "batch-baselines", clientsSettings(t, entries), rows...)
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(100), false, false); err != nil {
		t.Fatal(err)
	}
	trace := &snapshotReadLog{Interface: logger.Discard}
	previous := db.Logger
	db.Logger = trace
	t.Cleanup(func() { db.Logger = previous })
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(107), false, false); err != nil {
		t.Fatal(err)
	}
	writes, trafficUpdates := 0, 0
	for _, sql := range trace.statements {
		if strings.Contains(strings.ToUpper(sql), "UPDATE CLIENT_TRAFFICS") {
			trafficUpdates++
		}
		if strings.HasPrefix(strings.ToUpper(sql), "INSERT INTO") && strings.Contains(sql, "node_client_traffics") {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("baseline upserts=%d for %d changed clients, want one", writes, clients)
	}
	if trafficUpdates != 1 {
		t.Errorf("traffic updates=%d for %d changed clients, want one", trafficUpdates, clients)
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(107), false, false); err != nil {
		t.Fatal(err)
	}
	var rows []model.NodeClientTraffic
	if err := db.Where("node_id = ?", node.Id).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != clients {
		t.Fatalf("stored %d baselines, want %d", len(rows), clients)
	}
	for _, row := range rows {
		if row.Up != 107 {
			t.Errorf("%s baseline up=%d, want 107", row.Email, row.Up)
		}
		if traffic := readTraffic(t, db, row.Email); traffic.Up != 107 {
			t.Errorf("%s stored up=%d, want one 7-byte delta on top of adoption", row.Email, traffic.Up)
		}
	}
}

func TestNodeTrafficBatchesPreserveSequentialUpdates(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "batch-parity.db"))
	const count = 201
	rows := make([]xray.ClientTraffic, count)
	var writes []nodeClientTrafficWrite
	for index := range rows {
		email := fmt.Sprintf("batch-%d@x", index)
		rows[index] = xray.ClientTraffic{
			Email: email, Enable: index%2 == 0, Up: database.TrafficMax - 10, Down: 3,
			LastOnline: 50, LastSubFetch: 1234, ResetCount: 2, ResetMax: 7, ExpiryTime: int64(index%3-1) * 1000,
		}
		stats := xray.ClientTraffic{
			Email: email, Enable: true, Total: int64(index + 100), ExpiryTime: 2000,
			Reset: index % 10, ResetDay: index % 28, ResetWeekday: index % 7, ResetMax: 9, LastOnline: int64(index),
		}
		writes = append(writes, nodeClientTrafficWrite{stats: stats, deltaUp: int64(index), deltaDown: 7})
	}
	writes[5].stats.Email = rows[3].Email
	writes[8].frozen = true
	writes[11].stats.Enable = false
	writes[15].renewed = true
	writes[15].canon = nodeTrafficCounter{Up: 150, Down: 90}
	writes[106].stats.Email = rows[105].Email
	writes[107].stats.Email = "missing@x"
	if err := db.CreateInBatches(rows, 40).Error; err != nil {
		t.Fatal(err)
	}
	read := func(tx *gorm.DB) []xray.ClientTraffic {
		t.Helper()
		var result []xray.ClientTraffic
		if err := tx.Order("id").Find(&result).Error; err != nil {
			t.Fatal(err)
		}
		return result
	}
	tx := db.Begin()
	defer tx.Rollback()
	for _, write := range writes {
		if err := write.apply(tx, 1500); err != nil {
			t.Fatal(err)
		}
	}
	want := read(tx)
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(tx *gorm.DB) error { return applyNodeTrafficWrites(tx, writes, 1500) }); err != nil {
		t.Fatal(err)
	}
	got := read(db)
	if len(got) != len(want) {
		t.Fatalf("batch changed row count: %d vs %d", len(got), len(want))
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("batch differs for row %d: %+v, want %+v", index, got[index], want[index])
		}
	}
	for _, index := range []int{1, 2, 9, 10, 12, 105, 106, 107} {
		row := got[index]
		if row.LastSubFetch != 1234 || row.ResetCount != 2 || row.Enable != rows[index].Enable {
			t.Fatalf("unrelated state changed for row %d: %+v", index, row)
		}
	}
	if got[9].Up != database.TrafficMax-1 || got[10].Up != database.TrafficMax || got[12].Up != database.TrafficMax ||
		got[1].ExpiryTime != 2000 || got[2].ExpiryTime != 1000 || got[12].ExpiryTime != 2000 ||
		got[1].LastOnline != 50 || got[105].LastOnline != 106 || got[105].Down != 17 || got[106].Down != 3 || got[107].Down != 3 {
		t.Fatal("clamp, expiry, timestamp or duplicate at batch boundary changed")
	}
}

func TestNodeTrafficBatchLockOrderPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "batch-locks.db"))
	const count = 180
	rows := make([]xray.ClientTraffic, count)
	writes := make([]nodeClientTrafficWrite, count)
	for index := range rows {
		rows[index] = xray.ClientTraffic{Email: fmt.Sprintf("lock-%03d@x", index), Enable: true}
		writes[count-1-index] = nodeClientTrafficWrite{stats: rows[index], deltaUp: 7, deltaDown: 11}
	}
	if err := db.CreateInBatches(rows, 40).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	blocker := db.WithContext(ctx).Begin()
	defer blocker.Rollback()
	var pid int
	if err := blocker.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		t.Fatal(err)
	}
	const middle = 45
	if err := blocker.Exec("UPDATE client_traffics SET last_sub_fetch = 1234 WHERE email = ?", writes[middle].stats.Email).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	workers.Go(func() {
		done <- db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL lock_timeout = '10s'").Error; err != nil {
				return err
			}
			return applyNodeTrafficWrites(tx, writes, 1000)
		})
	})
	if finished, _, err := waitForHeartbeatCommitOrBlock(t, ctx, db, pid, done); finished {
		t.Fatalf("batch exited before middle row was released: %v", err)
	}
	lock := func(index int) error {
		return db.WithContext(ctx).Exec("SELECT id FROM client_traffics WHERE email = ? FOR UPDATE NOWAIT", writes[index].stats.Email).Error
	}
	var state interface{ SQLState() string }
	if err := lock(middle - 1); !errors.As(err, &state) || state.SQLState() != "55P03" {
		t.Fatalf("preceding row was not locked by batch: %v", err)
	}
	if err := lock(middle + 1); err != nil {
		t.Fatalf("later row already locked: %v", err)
	}
	if err := blocker.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := awaitOrphanResult(t, done); err != nil {
		t.Fatal(err)
	}
	var updated int64
	if err := db.Model(&xray.ClientTraffic{}).Where("up = 7 AND down = 11").Count(&updated).Error; err != nil || updated != count {
		t.Fatalf("exact updates = %d, want %d: %v", updated, count, err)
	}
	if got := readTraffic(t, db, writes[middle].stats.Email).LastSubFetch; got != 1234 {
		t.Fatalf("concurrent subscription timestamp = %d, want 1234", got)
	}
}

func TestNodeMergeRollsBackConfigTrafficAndBaselineOnLateWriteFailure(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "rollback.db"))
	startSerializedWriter(t)
	node := &model.Node{Name: "late-traffic-rollback", Guid: "late-peer", Enable: true, Status: "online", InboundsAdoptedAt: 1}
	seedNodeRow(t, db, node)
	svc, fence := &InboundService{}, &NodeConfigFence{}
	const email = "late-traffic@x"
	const count = 184
	published := 0
	merge := func(up, quota int64) error {
		clients := make([]model.Client, count)
		stats := make([]xray.ClientTraffic, count)
		for index := range clients {
			key := fmt.Sprintf("early-%03d@x", index)
			if index == count-1 {
				key = email
			}
			clients[index] = model.Client{Email: key, Enable: true, TotalGB: quota}
			stats[index] = xray.ClientTraffic{Email: key, Up: up, Enable: true, Total: quota}
		}
		clients[180].Enable, stats[180].Enable = false, false
		clients[180].ExpiryTime, stats[180].ExpiryTime = 1, 1
		snap := snapshotWithClients(t, "late-write", clientsSettings(t, clients), stats...)
		snap.StructuralRevision = fmt.Sprint(quota)
		snap.Inbounds[0].Id = 1
		return runScheduledAccounting(t, svc, fence, node, snap, func(*runtime.TrafficSnapshot) { published++ })
	}
	if err := merge(100, 1000); err != nil {
		t.Fatal(err)
	}
	trigger := `CREATE TRIGGER fail_late_traffic BEFORE UPDATE OF up ON client_traffics
		WHEN NEW.email = 'late-traffic@x' AND NEW.up > OLD.up
		BEGIN
			SELECT RAISE(ABORT, 'earlier batches missing') WHERE (SELECT count(*) FROM client_traffics WHERE up = 130) < 180;
			SELECT RAISE(ABORT, 'injected late traffic failure');
		END`
	drop := "DROP TRIGGER fail_late_traffic"
	if db.Name() == database.DialectPostgres {
		if err := db.Exec(`CREATE FUNCTION fail_late_write() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF (SELECT count(*) FROM client_traffics WHERE up = 130) < 180 THEN
					RAISE EXCEPTION 'earlier batches missing';
				END IF;
				RAISE EXCEPTION 'injected late traffic failure';
			END $$`).Error; err != nil {
			t.Fatal(err)
		}
		trigger = `CREATE TRIGGER fail_late_traffic BEFORE UPDATE OF up ON client_traffics
			FOR EACH ROW WHEN (NEW.email = 'late-traffic@x' AND NEW.up > OLD.up) EXECUTE FUNCTION fail_late_write()`
		drop += " ON client_traffics"
	}
	if err := db.Exec(trigger).Error; err != nil {
		t.Fatal(err)
	}
	if err := merge(130, 2000); err == nil || !strings.Contains(err.Error(), "injected late traffic failure") {
		t.Fatalf("merge failure=%v, want triggered write failure", err)
	}
	if published != 1 {
		t.Fatalf("publication count after failed merge = %d, want 1", published)
	}
	assertState := func(up, quota int64) {
		t.Helper()
		var baseline model.NodeClientTraffic
		if err := db.Where("node_id = ? AND email = ?", node.Id, email).Take(&baseline).Error; err != nil {
			t.Fatal(err)
		}
		traffic := readTraffic(t, db, email)
		record := lookupClientRecord(t, email)
		if baseline.Up != up || traffic.Up != up || traffic.Total != quota || record.TotalGB != quota {
			t.Fatalf("inconsistent merge: baseline=%d up=%d traffic quota=%d record quota=%d", baseline.Up, traffic.Up, traffic.Total, record.TotalGB)
		}
		var matched int64
		err := db.Table("client_traffics AS ct").
			Joins("JOIN clients AS c ON c.email = ct.email").
			Joins("JOIN node_client_traffics AS base ON base.email = ct.email AND base.node_id = ?", node.Id).
			Where("ct.up = ? AND base.up = ? AND ct.total = ? AND c.total_gb = ?", up, up, quota, quota).
			Count(&matched).Error
		if err != nil || matched != count {
			t.Fatalf("consistent rows = %d, want %d: %v", matched, count, err)
		}
	}
	assertState(100, 1000)
	if err := db.Exec(drop).Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := merge(130, 2000); err != nil {
			t.Fatal(err)
		}
	}
	assertState(130, 2000)
	if published != 3 {
		t.Fatalf("publication count after fresh polls = %d, want 3", published)
	}
}

// restrictedSettingsCache has pinned nothing a test parses, so each blob takes the
// fallback a merge takes for settings it rewrote after pinning the snapshot's own.
func restrictedSettingsCache() *nodeSettingsCache {
	cache := &nodeSettingsCache{}
	cache.pin("")
	return cache
}

func TestNodeSettingsCacheExplicitFixtures(t *testing.T) {
	tombstoneClientEmails([]string{"gone@x"})
	t.Cleanup(func() { withdrawClientTombstones("gone@x") })

	rich := `{"clients":[{"email":"a@x","id":"u1","subId":"s1","enable":true,"expiryTime":0},{"email":"b@x","id":"u2","subId":"s2","enable":true},{"email":"gone@x","enable":true},{"email":"A@x","enable":true},{"email":" spaced@x ","subId":"s3","enable":true},{"email":"shared@x","id":"node-id","subId":"node-sub","enable":true,"expiryTime":5000},{"email":"usage@x","enable":true,"expiryTime":100}],"decryption":"none"}`
	claims := &nodeClientClaims{
		refused:     map[string]string{"usage@x": "outside only"},
		shared:      map[string]*model.ClientRecord{"shared@x": {Email: "shared@x", UUID: "master-id", SubID: "master-sub", Enable: true, ExpiryTime: 5000}},
		storedSubID: map[string]string{"a@x": "kept-sub"},
		usageOnly:   map[string]struct{}{"usage@x": {}},
	}
	traffic := map[string]*xray.ClientTraffic{
		"a@x":      {Email: "a@x", Enable: false, ExpiryTime: 9000},
		"b@x":      {Email: "b@x", Enable: false, ExpiryTime: 9000},
		"shared@x": {Email: "shared@x", Enable: true, ExpiryTime: 8000},
	}

	for _, mode := range []string{"unpinned", "cached"} {
		t.Run(mode, func(t *testing.T) {
			cache := restrictedSettingsCache()
			if mode == "cached" {
				cache.pin(rich)
			}

			ci := readNodeClaimInputsCached(&runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: rich}}}, cache)
			if ci.subIDByEmail["a@x"] != "s1" || ci.subIDByEmail["shared@x"] != "node-sub" {
				t.Fatalf("claim subIDs=%v", ci.subIDByEmail)
			}
			if _, refused := ci.refused[" spaced@x "]; !refused {
				t.Fatalf("expected whitespace email refused, got %v", ci.refused)
			}
			// Mutating returned claim maps must never leak into subsequent reads.
			ci.refused["poison@x"] = "injected"
			ci2 := readNodeClaimInputsCached(&runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: rich}}}, cache)
			if _, leaked := ci2.refused["poison@x"]; leaked {
				t.Fatal("mutated refused map leaked across reads")
			}

			applied := claims.applyCached(&model.Inbound{Settings: rich}, nil, cache)
			if strings.Contains(applied, `"usage@x"`) || !strings.Contains(applied, `"master-id"`) || !strings.Contains(applied, `"kept-sub"`) {
				t.Fatalf("unexpected applyCached output: %s", applied)
			}
			var obj map[string]json.RawMessage
			if err := json.Unmarshal([]byte(applied), &obj); err != nil {
				t.Fatalf("re-encoded claims JSON invalid: %v", err)
			}

			usage := claims.usageOnlyInCached(rich, cache)
			if !maps.Equal(usage, map[string]struct{}{"usage@x": {}}) {
				t.Fatalf("usageOnlyIn=%v, want usage@x", usage)
			}

			stripped, stripChg := stripTombstonedClientsCached(rich, cache)
			if !stripChg || strings.Contains(stripped, `"gone@x"`) {
				t.Fatalf("stripTombstoned: changed=%t out=%s", stripChg, stripped)
			}

			dedup, dedupChg := dedupeSettingsClientsCached(rich, cache)
			if !dedupChg || strings.Contains(dedup, `"A@x"`) || !strings.Contains(dedup, `"a@x"`) {
				t.Fatalf("dedupeClients: changed=%t out=%s", dedupChg, dedup)
			}

			// Explicit expiryTime:0 on a@x is lifted; omitted expiryTime on b@x is skipped.
			lifted, liftChg := liftClientLifecycleInSettingsCached(rich, traffic, cache)
			if !liftChg || !strings.Contains(lifted, `"expiryTime":9000`) || !strings.Contains(lifted, `"expiryTime":8000`) {
				t.Fatalf("liftLifecycle: changed=%t out=%s", liftChg, lifted)
			}
			liftedClients, err := ParseInboundSettingsClients(lifted)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range liftedClients {
				if c.Email == "b@x" && (c.ExpiryTime != 0 || !c.Enable) {
					t.Fatalf("omitted expiryTime entry b@x should not be lifted: %+v", c)
				}
				if c.Email == "a@x" && (c.ExpiryTime != 9000 || c.Enable) {
					t.Fatalf("explicit expiryTime:0 entry a@x not lifted: %+v", c)
				}
			}

			exp := settingsClientAbsoluteExpiriesCached(rich, cache)
			if !maps.Equal(exp, map[string]int64{"shared@x": 5000, "usage@x": 100}) {
				t.Fatalf("absoluteExpiries=%v", exp)
			}

			if mode == "cached" {
				// Mutating returned client slice must not corrupt cached entries.
				got, err := cache.clients(rich)
				if err != nil || len(got) != 7 {
					t.Fatalf("clients=%d err=%v", len(got), err)
				}
				got[0].Email = "corrupted@x"
				recheck, _ := cache.clients(rich)
				if recheck[0].Email == "corrupted@x" {
					t.Fatal("cached client slice was mutated")
				}
				// compactForPostCommit drops heavy views while retaining attached email set.
				cache.compactForPostCommit(true)
				att, ok := snapshotAttachedEmailsCached(rich, cache)
				if !ok || len(att) != 6 {
					t.Fatalf("post-compact attachedEmails=(%v,%t), want 6 unique lowercased emails", att, ok)
				}
			}
		})
	}
}

func TestNodeSettingsCacheSeparatesCollidingBlobs(t *testing.T) {
	prefix := `{"padding":"` + strings.Repeat("x", 140) + `","clients":[{"email":"`
	suffix := `","enable":true}],"trailer":"` + strings.Repeat("z", 70) + `"}`
	a, b := prefix+"a@x"+suffix, prefix+"b@x"+suffix
	if a == b || makeSettingsCacheKey(a) != makeSettingsCacheKey(b) {
		t.Fatal("fixture must use different strings with equal bounded keys")
	}

	cache := &nodeSettingsCache{}
	assertAttached := func(raw, email string) {
		t.Helper()
		want := map[string]struct{}{email: {}}
		first, ok := cache.attachedEmails(raw)
		if !ok || !maps.Equal(first, want) {
			t.Fatalf("attached emails=(%v,%t), want %v", first, ok, want)
		}
		delete(first, email)
		first["mutated@x"] = struct{}{}
		second, ok := cache.attachedEmails(raw)
		if !ok || !maps.Equal(second, want) {
			t.Fatalf("modified result contaminated next read: (%v,%t), want %v", second, ok, want)
		}
	}

	cache.pin(a)
	assertAttached(a, "a@x")
	assertAttached(b, "b@x")
	if cache.entry(b) != nil {
		t.Fatal("unpinned colliding blob acquired a cache entry")
	}
	cache.pin(b)
	aEntry, bEntry := cache.entry(a), cache.entry(b)
	if aEntry == nil || bEntry == nil || aEntry == bEntry {
		t.Fatal("distinct pinned blobs reused one cache entry")
	}
	assertAttached(b, "b@x")
	assertAttached(a, "a@x")

	cache.retainInbounds([]*model.Inbound{{Settings: b}, {Settings: b}})
	if cache.entry(a) != nil || cache.entry(b) != bEntry {
		t.Fatal("retain kept the unreferenced collision or lost the retained parse")
	}
	cache.compactForPostCommit(true)
	assertAttached(a, "a@x")
	assertAttached(b, "b@x")
}

func TestNodeSettingsParserLegacyEdgeCases(t *testing.T) {
	// Mixed clients/Clients key orders preserve ParseInboundSettingsClients vs splitSettingsClients divergence.
	mixedCases := []struct {
		name           string
		raw            string
		wantTyped      []string
		wantClaimEmail []string
	}{
		{
			name:           "lowercase_nonempty_then_uppercase_empty",
			raw:            `{"clients":[{"email":"a@x","subId":"s1"}],"Clients":[]}`,
			wantTyped:      nil,
			wantClaimEmail: []string{"a@x"},
		},
		{
			name:           "uppercase_nonempty_then_lowercase_empty",
			raw:            `{"Clients":[{"email":"a@x","subId":"s1"}],"clients":[]}`,
			wantTyped:      nil,
			wantClaimEmail: nil,
		},
		{
			name:           "lowercase_empty_then_uppercase_nonempty",
			raw:            `{"clients":[],"Clients":[{"email":"b@x","subId":"s2"}]}`,
			wantTyped:      []string{"b@x"},
			wantClaimEmail: nil,
		},
		{
			name:           "uppercase_empty_then_lowercase_nonempty",
			raw:            `{"Clients":[],"clients":[{"email":"b@x","subId":"s2"}]}`,
			wantTyped:      []string{"b@x"},
			wantClaimEmail: []string{"b@x"},
		},
	}

	for _, mode := range []string{"unpinned", "cached"} {
		for _, tc := range mixedCases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				cache := restrictedSettingsCache()
				if mode == "cached" {
					cache.pin(tc.raw)
				}
				gotClients, err := cache.clients(tc.raw)
				if err != nil {
					t.Fatalf("unexpected typed error: %v", err)
				}
				var gotTyped []string
				for _, c := range gotClients {
					gotTyped = append(gotTyped, c.Email)
				}
				if !reflect.DeepEqual(gotTyped, tc.wantTyped) {
					t.Fatalf("typed clients=%v, want %v", gotTyped, tc.wantTyped)
				}
				has, err := cache.hasClients(tc.raw)
				if err != nil || has != (len(tc.wantTyped) > 0) {
					t.Fatalf("hasClients=(%t,%v), want (%t,nil)", has, err, len(tc.wantTyped) > 0)
				}
				att, ok := snapshotAttachedEmailsCached(tc.raw, cache)
				if !ok || len(att) != len(tc.wantTyped) {
					t.Fatalf("attachedEmails=(%v,%t), want len %d", att, ok, len(tc.wantTyped))
				}
				ci := readNodeClaimInputsCached(&runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: tc.raw}}}, cache)
				if len(ci.subIDByEmail) != len(tc.wantClaimEmail) {
					t.Fatalf("claimInputs emails=%v, want %v", ci.subIDByEmail, tc.wantClaimEmail)
				}
				for _, em := range tc.wantClaimEmail {
					if _, ok := ci.subIDByEmail[em]; !ok {
						t.Fatalf("claimInputs missing %q in %v", em, ci.subIDByEmail)
					}
				}
			})
		}
	}

	// Repeated keys with null, case aliases, 2^53+1 float precision, fractions, exponents, malformed entries, and WG fields.
	for _, mode := range []string{"unpinned", "cached"} {
		t.Run(mode+"/repeated_null_precision_and_malformed", func(t *testing.T) {
			rawNullAfter := `{"clients":[{"email":"a@x","subId":"old","subId":null,"expiryTime":5000,"expiryTime":null,"enable":true,"enable":null,"unknownField":{"nested":[1,2]},"wireguardDevices":[{"name":"dev1","publicKey":"pk1"}]}]}`
			rawValAfterNull := `{"clients":[{"email":"b@x","subId":null,"SubId":"final-sub","expiryTime":null,"ExpiryTime":7000,"enable":null,"Enable":true}]}`
			rawPrecision := `{"clients":[{"email":"p@x","expiryTime":9007199254740993,"enable":true},{"email":"f@x","expiryTime":123.5,"enable":true},{"email":"e@x","expiryTime":1e5,"enable":true},{"email":"neg@x","expiryTime":-86400000,"enable":true},null,123]}`
			rawEmptyNull := `{"clients":null}`
			rawOmittedExpiry := `{"clients":[{"email":"omitted@x","enable":true,"subId":"s0"}]}`
			rawBad := `{invalid`

			cache := restrictedSettingsCache()
			if mode == "cached" {
				for _, s := range []string{rawNullAfter, rawValAfterNull, rawPrecision, rawEmptyNull, rawOmittedExpiry, rawBad} {
					cache.pin(s)
				}
			}

			ci := readNodeClaimInputsCached(&runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: rawNullAfter}}}, cache)
			if got := ci.subIDByEmail["a@x"]; got != "" {
				t.Fatalf("subId after trailing null=%q, want empty", got)
			}
			if exp := settingsClientAbsoluteExpiriesCached(rawNullAfter, cache); len(exp) != 0 {
				t.Fatalf("absoluteExpiries after trailing null=%v, want empty", exp)
			}
			lifted, changed := liftClientLifecycleInSettingsCached(rawNullAfter, map[string]*xray.ClientTraffic{
				"a@x": {Email: "a@x", ExpiryTime: 9000, Enable: false},
			}, cache)
			if !changed || !strings.Contains(lifted, `"expiryTime":9000`) || !strings.Contains(lifted, `"enable":false`) ||
				!strings.Contains(lifted, `"unknownField":{"nested":[1,2]}`) ||
				!strings.Contains(lifted, `"wireguardDevices":[{"name":"dev1","publicKey":"pk1"}]`) {
				t.Fatalf("lift after trailing null: changed=%t out=%s", changed, lifted)
			}

			ci2 := readNodeClaimInputsCached(&runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: rawValAfterNull}}}, cache)
			if got := ci2.subIDByEmail["b@x"]; got != "final-sub" {
				t.Fatalf("subId after case-alias value=%q, want final-sub", got)
			}
			if exp2 := settingsClientAbsoluteExpiriesCached(rawValAfterNull, cache); exp2["b@x"] != 7000 {
				t.Fatalf("absoluteExpiries after case-alias=%v, want 7000", exp2)
			}

			// 2^53+1 (9007199254740993) via jsonClientInt64 float64 rounds to 9007199254740992.
			exp3 := settingsClientAbsoluteExpiriesCached(rawPrecision, cache)
			if exp3["p@x"] != 9007199254740992 || exp3["f@x"] != 123 || exp3["e@x"] != 100000 || exp3["neg@x"] != 0 {
				t.Fatalf("numeric expiries=%v", exp3)
			}
			if _, chg := liftClientLifecycleInSettingsCached(rawPrecision, map[string]*xray.ClientTraffic{
				"p@x": {Email: "p@x", ExpiryTime: 9007199254740992, Enable: true},
			}, cache); chg {
				t.Fatal("liftLifecycle diverged on 2^53+1 float64 precision boundary")
			}
			if _, err := cache.clients(rawPrecision); err == nil {
				t.Fatal("expected ParseInboundSettingsClients error for float/non-object entries")
			}
			if has, err := cache.hasClients(rawEmptyNull); err != nil || has {
				t.Fatalf("clients:null hasClients=(%t,%v), want (false,nil)", has, err)
			}
			if out, chg := liftClientLifecycleInSettingsCached(rawOmittedExpiry, map[string]*xray.ClientTraffic{
				"omitted@x": {Email: "omitted@x", ExpiryTime: 9000, Enable: false},
			}, cache); chg || out != rawOmittedExpiry {
				t.Fatalf("omitted expiryTime should not lift: changed=%t out=%s", chg, out)
			}
			if _, ok := snapshotAttachedEmailsCached(rawBad, cache); ok {
				t.Fatal("invalid JSON reported attachedEmails ok=true")
			}
		})
	}
}

func TestNodeMergeLegacyMixedClientsKeyDegradedAndRepeatedNullLifecycle(t *testing.T) {
	t.Run("mixed_key_degraded_preserves_hub_links", func(t *testing.T) {
		db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "mixed-degraded.db"))
		node := &model.Node{Name: "mixed-key-node", Enable: true}
		seedNodeRow(t, db, node)
		svc := &InboundService{}

		initial := snapshotWithClients(t, "mixed-ib", `{"clients":[{"email":"keep@x","id":"u1","enable":true}]}`,
			xray.ClientTraffic{Email: "keep@x", Up: 100, Enable: true})
		if _, err := svc.SetRemoteTraffic(node.Id, initial, false, false); err != nil {
			t.Fatal(err)
		}

		// Lowercase clients is nonempty while trailing Clients is empty -> typed parse sees 0 clients (degraded).
		degraded := snapshotWithClients(t, "mixed-ib", `{"clients":[{"email":"keep@x","id":"u1","enable":true}],"Clients":[]}`,
			xray.ClientTraffic{Email: "keep@x", Up: 120, Enable: true})
		if _, err := svc.SetRemoteTraffic(node.Id, degraded, false, false); err != nil {
			t.Fatal(err)
		}

		var links int64
		if err := db.Model(&model.ClientInbound{}).Count(&links).Error; err != nil || links != 1 {
			t.Fatalf("hub client links=%d err=%v, want 1 preserved", links, err)
		}
		var row model.Node
		if err := db.First(&row, node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if !row.ConfigDirty {
			t.Fatal("expected mixed-key empty Clients report to trigger degraded guard and mark node dirty")
		}
		// Typed parse reports zero attached clients, so the stat row is skipped and prior traffic stays intact.
		assertUpDown(t, readTraffic(t, db, "keep@x"), 100, 0, "degraded mixed-key merge kept prior traffic")
	})

	t.Run("repeated_null_new_client_and_lifecycle_matches_legacy", func(t *testing.T) {
		db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "repeat-null.db"))
		node := &model.Node{Name: "repeat-null-node", Enable: true}
		seedNodeRow(t, db, node)
		// Another client holds "taken-sub"; a new client with trailing "subId":null must NOT be refused.
		if err := db.Create(&model.ClientRecord{Email: "holder@x", UUID: "holder-u", SubID: "taken-sub", Enable: true}).Error; err != nil {
			t.Fatal(err)
		}
		svc := &InboundService{}

		seed := snapshotWithClients(t, "repeat-ib", `{"clients":[{"email":"repeat@x","id":"u-rep","enable":true,"expiryTime":9000}]}`,
			xray.ClientTraffic{Email: "repeat@x", Up: 50, Enable: true, ExpiryTime: 9000})
		if _, err := svc.SetRemoteTraffic(node.Id, seed, false, false); err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "repeat@x").Updates(map[string]any{"enable": false, "expiry_time": 9000}).Error; err != nil {
			t.Fatal(err)
		}

		raw := `{"clients":[{"email":"repeat@x","id":"u-rep","subId":"taken-sub","subId":null,"expiryTime":5000,"expiryTime":null,"enable":true,"enable":null},{"email":"fresh-null@x","id":"u-fresh","subId":"taken-sub","subId":null,"enable":true}]}`
		snap := snapshotWithClients(t, "repeat-ib", raw,
			xray.ClientTraffic{Email: "repeat@x", Up: 80, Enable: true, ExpiryTime: 5000},
			xray.ClientTraffic{Email: "fresh-null@x", Up: 40, Enable: true},
		)
		if _, err := svc.SetRemoteTraffic(node.Id, snap, false, false); err != nil {
			t.Fatal(err)
		}

		var ib model.Inbound
		if err := db.Where("node_id = ?", node.Id).First(&ib).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(ib.Settings, `"fresh-null@x"`) {
			t.Fatalf("new client fresh-null@x was wrongly refused under trailing subId:null: settings=%s", ib.Settings)
		}
		// The deadline is an edit there, being off here is not.
		if !strings.Contains(ib.Settings, `"expiryTime":5000`) || !strings.Contains(ib.Settings, `"enable":false`) {
			t.Fatalf("repeat@x lifecycle was not lifted from trailing null: settings=%s", ib.Settings)
		}
		assertUpDown(t, readTraffic(t, db, "repeat@x"), 80, 0, "repeat@x traffic delta preserved")
		var freshRec model.ClientRecord
		if err := db.Where("email = ?", "fresh-null@x").First(&freshRec).Error; err != nil {
			t.Fatalf("fresh-null@x record missing: %v", err)
		}
	})
}

func TestNodeMergeWarmNoopSQLAndCounters(t *testing.T) {
	db, svc, snap, centralID := cachedAliasFixture(t)
	startSerializedWriter(t)

	// 1. Homed-only warm hit with unchanged inbound counters skips inbound UPDATE and email-IN query.
	trace := &snapshotReadLog{Interface: logger.Discard}
	oldLogger := db.Logger
	db.Logger = trace
	t.Cleanup(func() { db.Logger = oldLogger })

	snap.Inbounds[0].ClientStats[0].Up = 150
	snap.Inbounds[0].ClientStats[0].Down = 250
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}

	countQueries := func(stmts []string) (inboundUpdates, emailInQueries int) {
		for _, stmt := range stmts {
			upper := strings.ToUpper(stmt)
			if strings.HasPrefix(upper, "UPDATE") && strings.Contains(strings.ToLower(stmt), "inbounds") {
				inboundUpdates++
			}
			if strings.HasPrefix(upper, "SELECT") && strings.Contains(strings.ToLower(stmt), "client_traffics") && strings.Contains(upper, "EMAIL IN") {
				emailInQueries++
			}
		}
		return inboundUpdates, emailInQueries
	}
	if upds, q := countQueries(trace.statements); upds != 0 || q != 0 {
		t.Fatalf("homed unchanged warm merge: inboundUpdates=%d emailInQueries=%d, want 0/0", upds, q)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 150, 250, "warm homed deltas")

	// 2. Changed inbound Up/Down on warm hit still commits the UPDATE.
	trace.statements = nil
	snap.Inbounds[0].Up = 400
	snap.Inbounds[0].Down = 600
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if upds, _ := countQueries(trace.statements); upds != 1 {
		t.Fatalf("changed warm inbound totals issued %d inbound UPDATEs, want 1", upds)
	}
	var ib model.Inbound
	if err := db.First(&ib, centralID).Error; err != nil {
		t.Fatal(err)
	}
	if ib.Up != 400 || ib.Down != 600 {
		t.Fatalf("warm inbound totals=(%d,%d), want (400,600)", ib.Up, ib.Down)
	}

	// 3. Reset grace on warm hit skips an old node's rising totals but writes lower-or-equal totals.
	resetAt := time.Now().UnixMilli()
	snap.Inbounds[0].LastTrafficResetTime, snap.Inbounds[0].CounterEpoch = resetAt, 0
	if err := db.Model(&model.Inbound{}).Where("id = ?", centralID).Update("last_traffic_reset_time", resetAt).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.RetainNodeSnapshotCaches(nil); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if svc.snapshotMerges[1] == nil {
		t.Fatal("expected warm cache after syncing LastTrafficResetTime")
	}
	trace.statements = nil
	snap.Inbounds[0].Up = 500
	snap.Inbounds[0].Down = 700
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if upds, _ := countQueries(trace.statements); upds != 0 {
		t.Fatalf("rising totals during reset grace issued %d inbound UPDATEs, want 0", upds)
	}
	snap.Inbounds[0].Up = 50
	snap.Inbounds[0].Down = 60
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&ib, centralID).Error; err != nil || ib.Up != 50 || ib.Down != 60 {
		t.Fatalf("post-reset lower totals=(%d,%d) err=%v, want (50,60)", ib.Up, ib.Down, err)
	}

	// 4. Outside-homed shared client still queries client_traffics by email and updates shared accumulator.
	db2, svc2, snap2, _ := sharedHomedSnapshotFixture(t, true)
	convergeSharedSnapshot(t, svc2, snap2)
	trace2 := &snapshotReadLog{Interface: logger.Discard}
	oldLogger2 := db2.Logger
	db2.Logger = trace2
	t.Cleanup(func() { db2.Logger = oldLogger2 })
	beforeOut := readTraffic(t, db2, "alias-client")
	snap2.Inbounds[0].ClientStats[0].Up += 75
	snap2.Inbounds[0].ClientStats[0].Down += 125
	if _, err := svc2.SetRemoteTraffic(1, snap2, false, false); err != nil {
		t.Fatal(err)
	}
	if _, q := countQueries(trace2.statements); q == 0 {
		t.Fatal("outside-homed shared warm merge skipped required email-IN client_traffics query")
	}
	assertUpDown(t, readTraffic(t, db2, "alias-client"), beforeOut.Up+75, beforeOut.Down+125, "outside-homed warm deltas")

	// 5. Legacy no-token duplicate counter copies across sibling inbounds fold field-wise max.
	ib2 := *snap2.Inbounds[0]
	ib2.Id = 9002
	ib2.Tag = "alias-sib"
	ib2.Port = 18443
	curUp, curDown := snap2.Inbounds[0].ClientStats[0].Up, snap2.Inbounds[0].ClientStats[0].Down
	ib2.ClientStats = []xray.ClientTraffic{{Email: "alias-client", Enable: true, Up: curUp + 40, Down: curDown + 10}}
	snap2.Inbounds[0].ClientStats[0] = xray.ClientTraffic{Email: "alias-client", Enable: true, Up: curUp + 15, Down: curDown + 60}
	snap2.Inbounds = append(snap2.Inbounds, &ib2)
	snap2.StructuralRevision = ""
	if _, err := svc2.SetRemoteTraffic(1, snap2, false, false); err != nil {
		t.Fatal(err)
	}
	assertUpDown(t, readTraffic(t, db2, "alias-client"), beforeOut.Up+75+40, beforeOut.Down+125+60, "legacy field-wise max across siblings")
}

func TestNodeMergeStructuralConflictRetryPreservesClaimsAndUsagePostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL repeatable-read 40001 conflict")
	}
	db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
	outsideOnly := model.ClientRecord{Email: "outside-only@x", UUID: "out-u1", SubID: "out-sub", Enable: true}
	if err := db.Create(&outsideOnly).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: home, Email: outsideOnly.Email, Enable: true, Up: 50, Down: 60}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: outsideOnly.Id, InboundId: home}).Error; err != nil {
		t.Fatal(err)
	}
	const refusedEmail = " bad@x "
	rawSettings := `{"clients":[{"email":"alias-client","id":"33333333-3333-4333-8333-333333333333","subId":"node-sub","enable":true},{"email":"outside-only@x","id":"fake","enable":true},{"email":" bad@x ","enable":true}]}`
	snap.Inbounds[0].Settings = rawSettings
	snap.Inbounds[0].ClientStats = append(snap.Inbounds[0].ClientStats,
		xray.ClientTraffic{Email: outsideOnly.Email, Enable: true, Up: 50, Down: 60},
		xray.ClientTraffic{Email: refusedEmail, Enable: true, Up: 400, Down: 600},
	)
	snap.StructuralRevision = "retry-rev-1"
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}

	beforeRecord := lookupClientRecord(t, "alias-client")
	beforeShared := readTraffic(t, db, "alias-client")
	beforeOutside := readTraffic(t, db, outsideOnly.Email)
	snap.Inbounds[0].Settings = rawSettings
	snap.Inbounds[0].ClientStats[0].Up += 100
	snap.Inbounds[0].ClientStats[0].Down += 200
	snap.Inbounds[0].ClientStats[1].Up += 30
	snap.Inbounds[0].ClientStats[1].Down += 40
	snap.StructuralRevision = "retry-rev-2"

	stamp := time.Now().UnixMilli()
	attempts := 0
	const hook = "test:settings_cache_retry_40001"
	if err := db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "node_client_traffics" {
			return
		}
		attempts++
		if attempts == 1 {
			result := db.WithContext(tx.Statement.Context).Exec("UPDATE client_traffics SET last_sub_fetch = ? WHERE email IN (SELECT email FROM clients WHERE sub_id = ?)", stamp, "master-sub")
			if result.Error != nil {
				tx.AddError(result.Error)
			} else if result.RowsAffected != 1 {
				tx.AddError(fmt.Errorf("retry barrier updated %d traffic rows, want 1", result.RowsAffected))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Create().Remove(hook)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx, diagnostic := snapshotdiag.New(ctx)
	if _, err := svc.mergeNodeTraffic(ctx, 1, snap, false, false, nil, nil, time.Now(), nil); err != nil {
		t.Fatalf("retry merge failed: %v", err)
	}
	if attempts != 2 || diagnostic.AccountingConflicts != 1 || diagnostic.AccountingRetries != 1 {
		t.Fatalf("attempts=%d conflicts=%d retries=%d, want 2/1/1", attempts, diagnostic.AccountingConflicts, diagnostic.AccountingRetries)
	}
	gotShared := readTraffic(t, db, "alias-client")
	if gotShared.Up != beforeShared.Up+100 || gotShared.Down != beforeShared.Down+200 || gotShared.LastSubFetch != stamp {
		t.Fatalf("shared client mismatch after retry: got=%+v before=%+v", gotShared, beforeShared)
	}
	gotOutside := readTraffic(t, db, outsideOnly.Email)
	if gotOutside.Up != beforeOutside.Up+30 || gotOutside.Down != beforeOutside.Down+40 {
		t.Fatalf("outside usage-only client mismatch after retry: got=%+v before=%+v", gotOutside, beforeOutside)
	}
	var links int64
	if err := db.Table("client_inbounds").Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
		Where("client_inbounds.client_id = ? AND inbounds.node_id = ?", outsideOnly.Id, 1).Count(&links).Error; err != nil || links != 0 {
		t.Fatalf("refused outside client leaked onto node 1: links=%d err=%v", links, err)
	}

	assertSharedSnapshotIdentity(t, db)
	if got := lookupClientRecord(t, "alias-client"); got.Id != beforeRecord.Id {
		t.Fatalf("retry recreated the shared record: id=%d, want %d", got.Id, beforeRecord.Id)
	}
	var settings model.Inbound
	if err := db.Where("node_id = ?", 1).First(&settings).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := ParseInboundSettingsClients(settings.Settings)
	if err != nil || len(clients) != 1 || clients[0].Email != beforeRecord.Email ||
		clients[0].ID != beforeRecord.UUID || clients[0].SubID != beforeRecord.SubID {
		t.Fatalf("retry published settings clients=%+v err=%v, want only the authorized shared client", clients, err)
	}
	var refused int64
	if err := db.Model(&model.ClientRecord{}).Where("email IN ?", []string{refusedEmail, strings.TrimSpace(refusedEmail)}).Count(&refused).Error; err != nil || refused != 0 {
		t.Fatalf("whitespace claim created a record: count=%d err=%v", refused, err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email IN ?", []string{refusedEmail, strings.TrimSpace(refusedEmail)}).Count(&refused).Error; err != nil || refused != 0 {
		t.Fatalf("whitespace claim created traffic: count=%d err=%v", refused, err)
	}

	var rows []model.NodeClientTraffic
	if err := db.Where("node_id = ?", 1).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	wantBaselines := map[string][2]int64{
		"alias-client":    {snap.Inbounds[0].ClientStats[0].Up, snap.Inbounds[0].ClientStats[0].Down},
		outsideOnly.Email: {80, 100},
	}
	if len(rows) != len(wantBaselines) {
		t.Fatalf("unexpected baselines after retry: %+v", rows)
	}
	for _, row := range rows {
		if want, ok := wantBaselines[row.Email]; !ok || [2]int64{row.Up, row.Down} != want || row.DippedWhileFrozen {
			t.Fatalf("baseline mismatch after retry: %+v, want %v", row, wantBaselines)
		}
	}

	// A replay of the same snapshot has no outstanding delta.
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), gotShared.Up, gotShared.Down, "replay after conflict")
	assertUpDown(t, readTraffic(t, db, outsideOnly.Email), gotOutside.Up, gotOutside.Down, "usage-only replay after conflict")
}

func TestNodeMergeWriterOrderingReleasesQueuedForegroundAndPresence(t *testing.T) {
	db, svc, snap, _ := cachedAliasFixture(t)
	startSerializedWriter(t)
	if err := db.Model(&model.Node{}).Where("id = ?", 1).Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	var node model.Node
	if err := db.First(&node, 1).Error; err != nil {
		t.Fatal(err)
	}
	decryptToken(&node)
	p := useOnlineTestProcess(t)

	const fgEmail = "fg-barrier@x"
	client := model.ClientRecord{Email: fgEmail, Enable: true, SubID: "fg-barrier"}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&client, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: fgEmail, Enable: true, Up: 900, Down: 800}).Error; err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	type peerSample struct {
		node   model.Node
		report *xray.NodeOnlineReport
		poll   NodePresencePoll
	}
	var peers [2]peerSample
	prior := time.Now().Add(-time.Second)
	for index := range peers {
		peer := &peers[index]
		guid := fmt.Sprintf("quiet-%d", index)
		peer.node = model.Node{Id: index + 2, Name: guid, Guid: guid, Address: "127.0.0.1", Port: 2097 + index, Enable: true, Status: "online"}
		seedNodeRow(t, db, &peer.node)
		createNodeInboundWithClient(t, db, peer.node.Id, guid, 42501+index, guid)
		peer.report = &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			guid: {AgeMs: 100, Emails: []string{guid}, Active: []string{guid}},
		}}
		initial, err := svc.BeginNodePresencePoll(ctx, peer.node.Id)
		if err != nil {
			t.Fatal(err)
		}
		if attempt, err := svc.PublishNodePresence(ctx, &peer.node, initial, guid, peer.report, prior); err != nil || attempt.Outcome != xray.PresenceComplete {
			t.Fatalf("initial presence: %+v, err=%v", attempt, err)
		}
		peer.poll, err = svc.BeginNodePresencePoll(ctx, peer.node.Id)
		if err != nil {
			t.Fatal(err)
		}
	}
	poll, err := svc.BeginNodePresencePoll(ctx, node.Id)
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	unlock := sync.OnceFunc(func() { close(release) })
	var workers sync.WaitGroup
	defer func() {
		unlock()
		cancel()
		workers.Wait()
	}()

	var hookOnce sync.Once
	const hook = "test:writer_ordering_barrier"
	if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "node_client_traffics" {
			return
		}
		hookOnce.Do(func() {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				tx.AddError(ctx.Err())
			}
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

	snap.Inbounds[0].ClientStats[0].Up = 200
	snap.Inbounds[0].ClientStats[0].Down = 300
	authority, err := (&NodeConfigFence{}).Capture(ctx, &node)
	if err != nil {
		t.Fatal(err)
	}
	move, err := ReadNodeMovePollStamp(ctx, node.Id)
	if err != nil {
		t.Fatal(err)
	}
	online := svc.BeginNodeOnlinePoll(node.Id)
	mergeErrCh := make(chan error, 1)
	workers.Go(func() {
		_, err := svc.MergeScheduledNodeTraffic(ctx, &node, snap, online, time.Now(), move, authority, false, nil)
		mergeErrCh <- err
	})

	waitTrafficWriterSignal(t, entered, "merge did not enter the accounting query")
	if depth := trafficWriterQueueLen(); depth != 0 {
		t.Fatalf("writer queue initially contains %d requests", depth)
	}
	fgDone := make(chan error, 1)
	workers.Go(func() {
		fgDone <- runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
			_, err := zeroClientTraffics(tx, []string{fgEmail}, nil)
			return err
		}, nil)
	})
	// The held merge and this mutation are the only writer submissions so far.
	awaitOrphanQueue(t, 1)
	select {
	case err := <-fgDone:
		t.Fatalf("foreground write completed before merge release: %v", err)
	default:
	}

	sent := time.Now()
	expired := make(chan NodePresenceAttempt, 1)
	workers.Go(func() {
		short, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer stop()
		peer := &peers[0]
		attempt, _ := svc.PublishNodePresence(short, &peer.node, peer.poll, peer.node.Guid, peer.report, sent)
		expired <- attempt
	})
	awaitOrphanQueue(t, 2)
	if attempt := awaitOrphanResult(t, expired); attempt.Phase != "writer_wait" || attempt.Outcome != "deadline" || attempt.Matched != 1 || attempt.Recheck != 0 || attempt.Publish != 0 {
		t.Fatalf("expected expiry before recheck: %+v", attempt)
	}
	live := make(chan NodePresenceAttempt, 1)
	workers.Go(func() {
		budget, stop := context.WithTimeout(ctx, 4*time.Second)
		defer stop()
		peer := &peers[1]
		attempt, _ := svc.PublishNodePresence(budget, &peer.node, peer.poll, peer.node.Guid, peer.report, sent)
		live <- attempt
	})
	awaitOrphanQueue(t, 3)
	presDone := make(chan error, 1)
	workers.Go(func() {
		report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			node.Guid: {AgeMs: 100, Emails: []string{"alias-client"}, Active: []string{}},
		}}
		a, err := svc.PublishNodePresence(ctx, &node, poll, node.Guid, report, time.Now())
		if err == nil && (a.Outcome != xray.PresenceComplete || a.SampleAt.IsZero()) {
			err = fmt.Errorf("unexpected presence outcome: %+v", a)
		}
		presDone <- err
	})

	awaitOrphanQueue(t, 4)
	observedAt := time.Now().UnixMilli()
	identity := SubscriptionFetchIdentity{ClientID: client.Id, Revision: client.SnapshotRevision, SubID: client.SubID, Email: client.Email}
	if QueueSubscriptionFetch(ctx, database.ConnectionGeneration(), []SubscriptionFetchIdentity{identity}, observedAt, 0) != client.Id {
		t.Fatal("subscription touch rejected")
	}
	unlock()
	if err := awaitOrphanResult(t, mergeErrCh); err != nil {
		t.Fatalf("merge failed: %v", err)
	}
	if err := awaitOrphanResult(t, fgDone); err != nil {
		t.Fatalf("foreground reset failed: %v", err)
	}
	if err := awaitOrphanResult(t, presDone); err != nil {
		t.Fatalf("presence publication failed: %v", err)
	}
	if attempt := awaitOrphanResult(t, live); attempt.Outcome != xray.PresenceComplete || !attempt.SampleAt.Equal(sent.Add(-100*time.Millisecond)) {
		t.Fatalf("healthy peer missed publication: %+v", attempt)
	}
	observations := p.GetNodeOnlineObservations(prior.Add(xray.NodeOnlineMaxAge))
	if old := observations[peers[0].node.Id]; old.Status != "stale" || old.ObservedAt != prior.Add(-100*time.Millisecond).UnixMilli() {
		t.Fatalf("expired queued report refreshed prior sample: %+v", old)
	}
	if fresh := observations[peers[1].node.Id]; fresh.Status != "fresh" || fresh.ObservedAt != sent.Add(-100*time.Millisecond).UnixMilli() {
		t.Fatalf("independent peer lost original sample: %+v", fresh)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 200, 300, "merge committed after barrier")
	assertUpDown(t, readTraffic(t, db, fgEmail), 0, 0, "foreground reset committed after merge")
	if got := readTraffic(t, db, fgEmail).LastSubFetch; got != observedAt {
		t.Fatalf("last subscription fetch = %d, want %d", got, observedAt)
	}
	var baseline model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", node.Id, "alias-client").First(&baseline).Error; err != nil || baseline.Up != 200 || baseline.Down != 300 {
		t.Fatalf("unexpected baseline: %+v, err=%v", baseline, err)
	}
	if obs := p.GetNodeOnlineObservations(time.Now())[node.Id]; obs.Status != "fresh" || obs.Synced != 1 || obs.Total != 1 {
		t.Fatalf("expected fresh presence observation after merge release, got %+v", obs)
	}
}

// PostgreSQL gives up a transaction at its first failed statement. One inbound it cannot store then took the
// usage of the whole node with it, on every sync.
func TestAnInboundThatCannotBeStoredDoesNotStopTheNode(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	if db.Name() != database.DialectPostgres {
		t.Skip("SQLite stores a zero byte and goes on after a failed statement")
	}
	node := &model.Node{Name: "edge", Address: "192.0.2.1", Port: 2053, Enable: true, ApiToken: "t"}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{
		{Id: 1, Tag: "refused", Remark: "zero\x00byte", Protocol: model.VLESS, Port: 4431, Enable: true, Settings: `{"clients":[]}`},
		{Id: 2, Tag: "sound", Protocol: model.VLESS, Port: 4432, Enable: true, Settings: `{"clients":[]}`, Up: 7},
	}}
	if _, err := (&InboundService{}).SetRemoteTraffic(node.Id, snap, false, false); err != nil {
		t.Fatalf("the merge was lost: %v", err)
	}
	var stored []model.Inbound
	if err := db.Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Tag != "sound" || stored[0].Up != 7 {
		t.Fatalf("stored inbounds = %+v, want only sound with its usage", stored)
	}
}
