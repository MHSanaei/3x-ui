package service

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

// restoreVisionFlowForEligibleInbound must re-add Vision to a client whose flow
// was stripped while the XHTTP inbound was not yet vlessenc-encrypted, but only
// when the client's intended flow (its flow_override on a sibling) is Vision,
// only on now-eligible inbounds, and never overwriting an explicit flow.
func TestRestoreVisionFlowForEligibleInbound(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	db := database.GetDB()

	const vision = "xtls-rprx-vision"
	const realityStream = `{"network":"tcp","security":"reality"}`
	const xhttpEnc = `{"network":"xhttp","security":"reality"}`
	const encSettings = `"decryption":"mlkem768x25519plus.native.0rtt.KEY","encryption":"mlkem768x25519plus.native.0rtt.KEY"`

	cs := &ClientService{}
	ibSvc := &InboundService{}

	// Sibling reality inbound where the client legitimately has Vision.
	sibling := &model.Inbound{
		Tag: "sib", Enable: true, Port: 51001, Protocol: model.VLESS, StreamSettings: realityStream,
		Settings: `{"clients":[{"id":"u1","email":"keep@x","flow":"` + vision + `","subId":"s1","enable":true}]}`,
	}
	if err := db.Create(sibling).Error; err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	keep, _ := ibSvc.GetClients(sibling)
	if err := cs.SyncInbound(nil, sibling.Id, keep); err != nil {
		t.Fatalf("sync sibling: %v", err)
	}

	// A client with no intended Vision anywhere — must NOT be touched.
	other := &model.Inbound{
		Tag: "oth", Enable: true, Port: 51002, Protocol: model.VLESS, StreamSettings: realityStream,
		Settings: `{"clients":[{"id":"u2","email":"none@x","subId":"s2","enable":true}]}`,
	}
	if err := db.Create(other).Error; err != nil {
		t.Fatalf("create other: %v", err)
	}
	oc, _ := ibSvc.GetClients(other)
	if err := cs.SyncInbound(nil, other.Id, oc); err != nil {
		t.Fatalf("sync other: %v", err)
	}

	// The now-eligible XHTTP inbound: keep@x has empty flow (was stripped),
	// none@x has empty flow (no Vision anywhere), set@x has an explicit empty
	// stays empty unless intended Vision.
	target := `{` + encSettings + `,"clients":[` +
		`{"id":"u1","email":"keep@x","flow":"","subId":"s1","enable":true},` +
		`{"id":"u2","email":"none@x","flow":"","subId":"s2","enable":true}` +
		`]}`

	out, changed := ibSvc.restoreVisionFlowForEligibleInbound(nil, target, xhttpEnc, model.VLESS)
	if !changed {
		t.Fatal("expected changed=true")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		t.Fatalf("parse out: %v", err)
	}
	flows := map[string]string{}
	for _, c := range parsed["clients"].([]any) {
		cm := c.(map[string]any)
		flows[cm["email"].(string)], _ = cm["flow"].(string)
	}
	if flows["keep@x"] != vision {
		t.Errorf("keep@x flow = %q, want Vision (intended on sibling)", flows["keep@x"])
	}
	if flows["none@x"] != "" {
		t.Errorf("none@x flow = %q, want empty (no Vision intent)", flows["none@x"])
	}

	// Ineligible inbound (xhttp without encryption) must be a no-op.
	noenc := `{"clients":[{"id":"u1","email":"keep@x","flow":"","subId":"s1","enable":true}]}`
	if _, ch := ibSvc.restoreVisionFlowForEligibleInbound(nil, noenc, `{"network":"xhttp","security":"reality"}`, model.VLESS); ch {
		t.Error("ineligible xhttp (no vlessenc) must not change")
	}
	// Non-VLESS must be a no-op.
	if _, ch := ibSvc.restoreVisionFlowForEligibleInbound(nil, target, xhttpEnc, model.VMESS); ch {
		t.Error("non-VLESS must not change")
	}
	// A repeated pass over already-restored settings must be byte-idempotent.
	if again, ch := ibSvc.restoreVisionFlowForEligibleInbound(nil, out, xhttpEnc, model.VLESS); ch || again != out {
		t.Errorf("repeated restore changed settings: changed=%v", ch)
	}

	// RAW/TCP aliases (including uppercase) are eligible for the same restore.
	for _, stream := range []string{`{"network":"raw","security":"reality"}`, `{"network":"RAW","security":"tls"}`} {
		outRaw, changedRaw := ibSvc.restoreVisionFlowForEligibleInbound(nil, target, stream, model.VLESS)
		if !changedRaw {
			t.Fatalf("%s did not restore intended Vision", stream)
		}
		rawFlows := clientFlowsInSettings(t, outRaw)
		if rawFlows["keep@x"] != vision || rawFlows["none@x"] != "" {
			t.Fatalf("%s flows = %#v, want keep@x Vision and none@x empty", stream, rawFlows)
		}
		if again, ch := ibSvc.restoreVisionFlowForEligibleInbound(nil, outRaw, stream, model.VLESS); ch || again != outRaw {
			t.Fatalf("%s repeated restore changed settings", stream)
		}
	}
	// RAW without TLS/REALITY/encryption stays ineligible.
	if _, ch := ibSvc.restoreVisionFlowForEligibleInbound(nil, noenc, `{"network":"raw","security":"none"}`, model.VLESS); ch {
		t.Error("raw without security or encryption must not restore")
	}
}

func TestMigrationRestoreVisionFlowRawIsIdempotent(t *testing.T) {
	db := initFlowTestDB(t)
	ibSvc := &InboundService{}
	cs := &ClientService{}
	const email = "migrate@x"
	const uid = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d101"

	sibling := &model.Inbound{
		Tag: "sib-raw", Enable: true, Port: 53101, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"reality"}`,
		Settings:       `{"clients":[{"id":"` + uid + `","email":"` + email + `","flow":"` + visionTest + `","subId":"s1","enable":true}]}`,
	}
	if err := db.Create(sibling).Error; err != nil {
		t.Fatal(err)
	}
	sc, _ := ibSvc.GetClients(sibling)
	if err := cs.SyncInbound(nil, sibling.Id, sc); err != nil {
		t.Fatal(err)
	}

	target := &model.Inbound{
		Tag: "tgt-raw", Enable: false, Port: 53102, Protocol: model.VLESS,
		StreamSettings: `{"network":"RAW","security":"tls","tlsSettings":{}}`,
		Settings:       `{"clients":[{"id":"` + uid + `","email":"` + email + `","flow":"","subId":"s1","enable":true}]}`,
	}
	if err := db.Create(target).Error; err != nil {
		t.Fatal(err)
	}
	tc, _ := ibSvc.GetClients(target)
	if err := cs.SyncInbound(nil, target.Id, tc); err != nil {
		t.Fatal(err)
	}

	// A second disabled inbound with no Vision intent anywhere must stay untouched.
	const plainEmail = "plain@x"
	const plainUID = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d102"
	plain := &model.Inbound{
		Tag: "plain-raw", Enable: false, Port: 53103, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"none"}`,
		Settings:       `{"clients":[{"id":"` + plainUID + `","email":"` + plainEmail + `","flow":"","subId":"s2","enable":true}]}`,
	}
	if err := db.Create(plain).Error; err != nil {
		t.Fatal(err)
	}
	pc, _ := ibSvc.GetClients(plain)
	if err := cs.SyncInbound(nil, plain.Id, pc); err != nil {
		t.Fatal(err)
	}
	var plainBefore string
	if err := db.Model(&model.Inbound{}).Select("settings").Where("id = ?", plain.Id).Scan(&plainBefore).Error; err != nil {
		t.Fatal(err)
	}

	ibSvc.MigrationRestoreVisionFlow()
	reloaded, err := ibSvc.GetInbound(target.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := clientFlowsInSettings(t, reloaded.Settings)[email]; got != visionTest {
		t.Fatalf("target flow after migration = %q, want %q", got, visionTest)
	}
	var plainAfter string
	if err := db.Model(&model.Inbound{}).Select("settings").Where("id = ?", plain.Id).Scan(&plainAfter).Error; err != nil {
		t.Fatal(err)
	}
	if plainAfter != plainBefore {
		t.Fatalf("inbound without intended flow changed during migration: %q -> %q", plainBefore, plainAfter)
	}

	targetBefore := reloaded.Settings
	var updates int
	cb := "test:count_flow_migration_updates"
	if err := db.Callback().Update().Before("gorm:update").Register(cb, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "inbounds" {
			updates++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })
	ibSvc.MigrationRestoreVisionFlow()
	reloaded2, err := ibSvc.GetInbound(target.Id)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded2.Settings != targetBefore || updates != 0 {
		t.Fatalf("repeated migration wrote %d inbound updates or changed settings", updates)
	}
}
