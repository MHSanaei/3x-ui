package service

import (
	"context"
	"encoding/json"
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
	writes := 0
	for _, sql := range trace.statements {
		if strings.HasPrefix(strings.ToUpper(sql), "INSERT INTO") && strings.Contains(sql, "node_client_traffics") {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("baseline upserts=%d for %d changed clients, want one", writes, clients)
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

func TestNodeMergeRollsBackConfigTrafficAndBaselineOnLateWriteFailure(t *testing.T) {
	if config.GetDBKind() == database.DialectPostgres {
		t.Skip("uses a SQLite trigger to fail the final traffic update")
	}
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "rollback.db"))
	node := &model.Node{Name: "late-traffic-rollback", Enable: true}
	seedNodeRow(t, db, node)
	svc := &InboundService{}
	const email = "late-traffic@x"
	snapshot := func(up, quota int64) *runtime.TrafficSnapshot {
		settings := fmt.Sprintf(`{"clients":[{"email":%q,"enable":true,"totalGB":%d}]}`, email, quota)
		return snapshotWithClients(t, "late-write", settings, xray.ClientTraffic{Email: email, Up: up, Enable: true, Total: quota})
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(100, 1000), false, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE TRIGGER fail_late_traffic BEFORE UPDATE OF up ON client_traffics
		WHEN NEW.email = 'late-traffic@x' AND NEW.up > OLD.up
		BEGIN SELECT RAISE(ABORT, 'injected late traffic failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snapshot(130, 2000), false, false); err == nil || !strings.Contains(err.Error(), "injected late traffic failure") {
		t.Fatalf("merge failure=%v, want triggered write failure", err)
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
	}
	assertState(100, 1000)
	if err := db.Exec("DROP TRIGGER fail_late_traffic").Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.SetRemoteTraffic(node.Id, snapshot(130, 2000), false, false); err != nil {
			t.Fatal(err)
		}
	}
	assertState(130, 2000)
}

func TestNodeSettingsCacheParityWithDirectParsers(t *testing.T) {
	tombstoneClientEmails([]string{"gone@x"})
	t.Cleanup(func() { withdrawClientTombstones("gone@x") })

	blobs := []string{
		"",
		"   ",
		"null",
		"{}",
		`{"clients":null}`,
		`{"clients":[]}`,
		`{"Clients":[{"email":"upper@x","enable":true}]}`,
		`{"clients":[{"email":"a@x","id":"u1","subId":"s1","enable":true,"expiryTime":0},{"email":"b@x","id":"u2","subId":"s2","enable":true},{"email":"gone@x","enable":true},{"email":"A@x","enable":true},{"email":" spaced@x ","subId":"s3","enable":true},{"email":"shared@x","id":"node-id","subId":"node-sub","enable":true,"expiryTime":5000},{"email":"usage@x","enable":true,"expiryTime":100}],"decryption":"none"}`,
		`{"clients":[{"email":"ok@x","enable":true,"expiryTime":100},null]}`,
		`{"clients":[{"email":"float@x","expiryTime":123.5,"enable":true},{"email":"badsub@x","subId":999,"enable":false},123]}`,
		`{invalid`,
	}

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
		"float@x":  {Email: "float@x", Enable: false, ExpiryTime: 500},
	}

	cache := &nodeSettingsCache{}
	if cache.byRaw != nil {
		t.Fatal("fresh cache allocated map eagerly")
	}

	for idx, raw := range blobs {
		wantClients, wantErr := ParseInboundSettingsClients(raw)
		gotClients, gotErr := cache.clients(raw)
		if (wantErr != nil) != (gotErr != nil) {
			t.Fatalf("blob %d clients err mismatch: got=%v want=%v", idx, gotErr, wantErr)
		}
		if wantErr == nil {
			if len(gotClients) != len(wantClients) || (len(wantClients) > 0 && !reflect.DeepEqual(gotClients, wantClients)) {
				t.Fatalf("blob %d clients mismatch: got=%+v want=%+v", idx, gotClients, wantClients)
			}
		}
		gotHas, gotHasErr := cache.hasClients(raw)
		if (wantErr != nil) != (gotHasErr != nil) || (wantErr == nil && gotHas != (len(wantClients) > 0)) {
			t.Fatalf("blob %d hasClients mismatch: got=(%t,%v) want=(%t,%v)", idx, gotHas, gotHasErr, len(wantClients) > 0, wantErr)
		}

		wantAtt, wantAttOK := snapshotAttachedEmails(raw)
		gotAtt, gotAttOK := cache.attachedEmails(raw)
		if gotAttOK != wantAttOK || !maps.Equal(gotAtt, wantAtt) {
			t.Fatalf("blob %d attachedEmails mismatch: got=(%v,%t) want=(%v,%t)", idx, gotAtt, gotAttOK, wantAtt, wantAttOK)
		}

		snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Settings: raw}}}
		wantCI := readNodeClaimInputs(snap)
		gotCI := cache.readClaimInputs(snap)
		if !maps.Equal(gotCI.subIDByEmail, wantCI.subIDByEmail) || !maps.Equal(gotCI.refused, wantCI.refused) || !maps.Equal(gotCI.sharesSubID, wantCI.sharesSubID) {
			t.Fatalf("blob %d claimInputs mismatch: got=%+v want=%+v", idx, gotCI, wantCI)
		}
		// Mutating returned claim maps must never leak into subsequent reads.
		gotCI.refused["mutated@x"] = "poison"
		gotCI2 := cache.readClaimInputs(snap)
		if _, leaked := gotCI2.refused["mutated@x"]; leaked {
			t.Fatalf("blob %d mutated refused map leaked across reads", idx)
		}

		wantApplied := claims.apply(raw)
		gotApplied := cache.applyClaims(claims, raw)
		if gotApplied != wantApplied {
			t.Fatalf("blob %d applyClaims mismatch:\ngot:  %s\nwant: %s", idx, gotApplied, wantApplied)
		}

		wantUsage := claims.usageOnlyIn(raw)
		gotUsage := cache.usageOnlyIn(claims, raw)
		if !maps.Equal(gotUsage, wantUsage) {
			t.Fatalf("blob %d usageOnlyIn mismatch: got=%v want=%v", idx, gotUsage, wantUsage)
		}

		wantStripped, wantStripChg := stripTombstonedClients(raw)
		gotStripped, gotStripChg := cache.stripTombstoned(raw)
		if gotStripChg != wantStripChg || gotStripped != wantStripped {
			t.Fatalf("blob %d stripTombstoned mismatch: got=(%t,%s) want=(%t,%s)", idx, gotStripChg, gotStripped, wantStripChg, wantStripped)
		}

		wantDedup, wantDedupChg := dedupeSettingsClients(raw)
		gotDedup, gotDedupChg := cache.dedupeClients(raw)
		if gotDedupChg != wantDedupChg || gotDedup != wantDedup {
			t.Fatalf("blob %d dedupeClients mismatch: got=(%t,%s) want=(%t,%s)", idx, gotDedupChg, gotDedup, wantDedupChg, wantDedup)
		}

		wantLifted, wantLiftChg := liftClientLifecycleInSettings(raw, traffic)
		gotLifted, gotLiftChg := cache.liftLifecycle(raw, traffic)
		if gotLiftChg != wantLiftChg || gotLifted != wantLifted {
			t.Fatalf("blob %d liftLifecycle mismatch: got=(%t,%s) want=(%t,%s)", idx, gotLiftChg, gotLifted, wantLiftChg, wantLifted)
		}

		wantExp := settingsClientAbsoluteExpiries(raw)
		gotExp := cache.absoluteExpiries(raw)
		if !maps.Equal(gotExp, wantExp) {
			t.Fatalf("blob %d absoluteExpiries mismatch: got=%v want=%v", idx, gotExp, wantExp)
		}

		// Mutating returned client slice must not corrupt cached entries.
		if len(gotClients) > 0 {
			gotClients[0].Email = "corrupted@x"
			recheck, _ := cache.clients(raw)
			if recheck[0].Email == "corrupted@x" {
				t.Fatalf("blob %d cached client slice was mutated", idx)
			}
		}
	}

	// Verify cached entries survived all rewrites without mutating p.members or p.rawEntries.
	if len(cache.byRaw) != len(blobs) {
		t.Fatalf("cached %d raw entries, want %d", len(cache.byRaw), len(blobs))
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(cache.applyClaims(claims, blobs[7])), &obj); err != nil {
		t.Fatalf("re-encoded claims JSON invalid: %v", err)
	}
}

func TestNodeMergeSettingsCacheWarmHitAndRetryParity(t *testing.T) {
	db, svc, snap, centralID := cachedAliasFixture(t)
	startSerializedWriter(t)

	// Warm hit with unchanged inbound counters skips both homed client_traffics re-query and no-op inbound UPDATE.
	trace := &snapshotReadLog{Interface: logger.Discard}
	oldLogger := db.Logger
	db.Logger = trace
	t.Cleanup(func() { db.Logger = oldLogger })

	snap.Inbounds[0].ClientStats[0].Up = 150
	snap.Inbounds[0].ClientStats[0].Down = 250
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}

	var inboundUpdates, emailInQueries int
	for _, stmt := range trace.statements {
		upper := strings.ToUpper(stmt)
		if strings.HasPrefix(upper, "UPDATE") && strings.Contains(strings.ToLower(stmt), "inbounds") {
			inboundUpdates++
		}
		if strings.HasPrefix(upper, "SELECT") && strings.Contains(strings.ToLower(stmt), "client_traffics") && strings.Contains(upper, "EMAIL IN") {
			emailInQueries++
		}
	}
	if inboundUpdates != 0 {
		t.Fatalf("unchanged warm merge issued %d inbound UPDATEs, want 0", inboundUpdates)
	}
	if emailInQueries != 0 {
		t.Fatalf("homed-only warm merge issued %d client_traffics email-IN queries, want 0", emailInQueries)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 150, 250, "warm merge preserved client deltas")

	// When inbound Up/Down actually advance on a warm hit, the UPDATE still commits.
	snap.Inbounds[0].Up = 400
	snap.Inbounds[0].Down = 600
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	var ib model.Inbound
	if err := db.First(&ib, centralID).Error; err != nil {
		t.Fatal(err)
	}
	if ib.Up != 400 || ib.Down != 600 {
		t.Fatalf("warm inbound totals=(%d,%d), want (400,600)", ib.Up, ib.Down)
	}

	// Duplicate counter copies across sibling inbounds still fold field-wise max on legacy no-token path.
	ib2 := *snap.Inbounds[0]
	ib2.Id = 9002
	ib2.Tag = "alias-sib"
	ib2.Port = 18443
	ib2.ClientStats = []xray.ClientTraffic{{Email: "alias-client", Enable: true, Up: 220, Down: 210}}
	snap.Inbounds[0].ClientStats[0] = xray.ClientTraffic{Email: "alias-client", Enable: true, Up: 180, Down: 310}
	snap.Inbounds = append(snap.Inbounds, &ib2)
	snap.StructuralRevision = ""
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	// Prior baseline was (150,250); field-wise max is (220,310), delta=(+70,+60) => (220,310).
	assertUpDown(t, readTraffic(t, db, "alias-client"), 220, 310, "legacy field-wise max across sibling inbounds")
}

func TestNodeMergeSettingsCacheRetryRefreshesRefusedMapPostgres(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL repeatable-read 40001 conflict")
	}
	db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
	// Include a refused outside-only email and a whitespace-refused email alongside the shared client.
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
	rawSettings := `{"clients":[{"email":"alias-client","id":"alias-uuid","subId":"master-sub","enable":true},{"email":"outside-only@x","id":"fake","enable":true},{"email":" bad@x ","enable":true}]}`
	snap.Inbounds[0].Settings = rawSettings
	snap.Inbounds[0].ClientStats = append(snap.Inbounds[0].ClientStats, xray.ClientTraffic{Email: outsideOnly.Email, Enable: true, Up: 50, Down: 60})
	// Force a structural miss so readClaimInputs, loadNodeClientClaims, and applyClaims run on every attempt.
	snap.StructuralRevision = "retry-rev-1"
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}

	beforeShared := readTraffic(t, db, "alias-client")
	beforeOutside := readTraffic(t, db, outsideOnly.Email)
	// Simulate the next fresh poll from the node still reporting the refused and whitespace entries.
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
			if err := db.Exec("UPDATE client_traffics SET last_sub_fetch = ? WHERE email IN (SELECT email FROM clients WHERE sub_id = ?)", stamp, "master-sub").Error; err != nil {
				tx.AddError(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Create().Remove(hook)

	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatalf("retry merge failed: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("expected 2 attempts (1 conflict + 1 retry), got %d", attempts)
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
}

func TestNodeMergeActiveHoldBarrierForegroundAndPresence(t *testing.T) {
	db, svc, snap, _ := cachedAliasFixture(t)
	startSerializedWriter(t)

	const fgEmail = "fg-barrier@x"
	if err := db.Create(&model.ClientRecord{Email: fgEmail, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{Email: fgEmail, Enable: true, Up: 900, Down: 800}).Error; err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	const hook = "test:active_hold_barrier"
	if err := db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table != "node_client_traffics" {
			return
		}
		once.Do(func() {
			close(entered)
			<-release
		})
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove(hook)

	snap.Inbounds[0].ClientStats[0].Up = 200
	snap.Inbounds[0].ClientStats[0].Down = 300
	mergeErrCh := make(chan error, 1)
	go func() {
		_, err := svc.SetRemoteTraffic(1, snap, false, false)
		mergeErrCh <- err
	}()

	<-entered
	fgDone := make(chan error, 1)
	go func() {
		_, err := (&ClientService{}).ResetTrafficByEmail(svc, fgEmail)
		fgDone <- err
	}()
	presenceDone := make(chan error, 1)
	go func() {
		presenceDone <- submitTrafficWriteOnLane(context.Background(), func() error {
			return nil
		}, writerPresence)
	}()

	// While the merge holds the active writer, queued foreground and presence work wait cleanly.
	select {
	case err := <-fgDone:
		t.Fatalf("foreground completed before active merge released writer: err=%v", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)

	if err := <-mergeErrCh; err != nil {
		t.Fatalf("merge failed: %v", err)
	}
	if err := <-fgDone; err != nil {
		t.Fatalf("foreground reset failed: %v", err)
	}
	if err := <-presenceDone; err != nil {
		t.Fatalf("presence write failed: %v", err)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 200, 300, "merge committed after barrier")
	assertUpDown(t, readTraffic(t, db, fgEmail), 0, 0, "foreground reset committed after merge")
}
