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

	createInbound := func(inbound *model.Inbound) *model.Inbound {
		t.Helper()
		if err := db.Create(inbound).Error; err != nil {
			t.Fatalf("create inbound %s: %v", inbound.Tag, err)
		}
		clients, err := ibSvc.GetClients(inbound)
		if err != nil {
			t.Fatalf("parse clients for %s: %v", inbound.Tag, err)
		}
		if err := cs.SyncInbound(nil, inbound.Id, clients); err != nil {
			t.Fatalf("sync clients for %s: %v", inbound.Tag, err)
		}
		return inbound
	}
	flowOf := func(inboundID int, email string) string {
		t.Helper()
		list, err := cs.ListForInbound(nil, inboundID)
		if err != nil {
			t.Fatalf("ListForInbound(%d): %v", inboundID, err)
		}
		if len(list) != 1 {
			t.Fatalf("ListForInbound(%d) returned %d clients, want 1", inboundID, len(list))
		}
		if list[0].Email != email {
			t.Fatalf("ListForInbound(%d) client = %q, want %q", inboundID, list[0].Email, email)
		}
		return list[0].Flow
	}
	embeddedFlow := func(settings, email string) string {
		t.Helper()
		flows := clientFlowsInSettings(t, settings)
		if _, ok := flows[email]; !ok {
			t.Fatalf("settings missing client %q: %#v", email, flows)
		}
		return flows[email]
	}

	// Scenario A: eligible RAW inbound, empty target flow, sibling has intended Vision.
	const emailA = "migrate-a@x"
	const uidA = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d101"
	siblingA := createInbound(&model.Inbound{
		Tag: "sib-a", Enable: true, Port: 53101, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"reality"}`,
		Settings:       `{"clients":[{"id":"` + uidA + `","email":"` + emailA + `","flow":"` + visionTest + `","subId":"s1","enable":true}]}`,
	})
	targetA := createInbound(&model.Inbound{
		Tag: "tgt-a", Enable: true, Port: 53102, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"tls","tlsSettings":{}}`,
		Settings:       `{"clients":[{"id":"` + uidA + `","email":"` + emailA + `","flow":"","subId":"s1","enable":true}]}`,
	})

	// Scenario B: eligible RAW inbound with no Vision evidence anywhere.
	const emailB = "migrate-b@x"
	const uidB = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d102"
	targetB := createInbound(&model.Inbound{
		Tag: "tgt-b", Enable: true, Port: 53103, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"tls","tlsSettings":{}}`,
		Settings:       `{"clients":[{"id":"` + uidB + `","email":"` + emailB + `","flow":"","subId":"s2","enable":true}]}`,
	})

	// Scenario C: explicit DisableFlow on an otherwise eligible RAW REALITY inbound.
	const emailC = "migrate-c@x"
	const uidC = "ce8d33df-3a64-4f10-8f9b-91c3a8e0d103"
	siblingC := createInbound(&model.Inbound{
		Tag: "sib-c", Enable: true, Port: 53104, Protocol: model.VLESS,
		StreamSettings: `{"network":"raw","security":"reality"}`,
		Settings:       `{"clients":[{"id":"` + uidC + `","email":"` + emailC + `","flow":"` + visionTest + `","subId":"s3","enable":true}]}`,
	})
	targetC := createInbound(&model.Inbound{
		Tag: "tgt-c", Enable: true, Port: 53105, Protocol: model.VLESS, DisableFlow: true,
		StreamSettings: `{"network":"raw","security":"reality"}`,
		Settings:       `{"clients":[{"id":"` + uidC + `","email":"` + emailC + `","flow":"","subId":"s3","enable":true}]}`,
	})

	ibSvc.MigrationRestoreVisionFlow()

	reloadedA, err := ibSvc.GetInbound(targetA.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := embeddedFlow(reloadedA.Settings, emailA); got != visionTest {
		t.Fatalf("Scenario A embedded flow = %q, want %q", got, visionTest)
	}
	if got := flowOf(targetA.Id, emailA); got != visionTest {
		t.Fatalf("Scenario A normalized flow_override = %q, want %q", got, visionTest)
	}
	if got := flowOf(siblingA.Id, emailA); got != visionTest {
		t.Fatalf("sibling A flow_override = %q, want %q", got, visionTest)
	}

	reloadedB, err := ibSvc.GetInbound(targetB.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got := embeddedFlow(reloadedB.Settings, emailB); got != "" {
		t.Fatalf("Scenario B embedded flow = %q, want empty", got)
	}
	if got := flowOf(targetB.Id, emailB); got != "" {
		t.Fatalf("Scenario B normalized flow_override = %q, want empty", got)
	}

	reloadedC, err := ibSvc.GetInbound(targetC.Id)
	if err != nil {
		t.Fatal(err)
	}
	if !reloadedC.DisableFlow {
		t.Fatal("Scenario C DisableFlow did not remain true")
	}
	if got := embeddedFlow(reloadedC.Settings, emailC); got != "" {
		t.Fatalf("Scenario C embedded flow = %q, want empty", got)
	}
	if got := flowOf(targetC.Id, emailC); got != "" {
		t.Fatalf("Scenario C normalized flow_override = %q, want empty", got)
	}
	if got := embeddedFlow(siblingC.Settings, emailC); got != visionTest {
		t.Fatalf("sibling C embedded flow = %q, want %q", got, visionTest)
	}
	if got := flowOf(siblingC.Id, emailC); got != visionTest {
		t.Fatalf("sibling C flow_override = %q, want %q", got, visionTest)
	}

	// Scenario D: a second migration writes nothing and leaves every inbound unchanged.
	snapshot := map[int]string{}
	for _, id := range []int{targetA.Id, targetB.Id, targetC.Id, siblingA.Id, siblingC.Id} {
		var ib model.Inbound
		if err := db.First(&ib, id).Error; err != nil {
			t.Fatal(err)
		}
		snapshot[id] = ib.Settings
	}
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
	if updates != 0 {
		t.Fatalf("repeated migration wrote %d inbound updates, want 0", updates)
	}
	for id, want := range snapshot {
		var ib model.Inbound
		if err := db.First(&ib, id).Error; err != nil {
			t.Fatal(err)
		}
		if ib.Settings != want {
			t.Fatalf("repeated migration changed inbound %d settings", id)
		}
	}
	if got := flowOf(targetA.Id, emailA); got != visionTest {
		t.Fatalf("Scenario A flow_override after repeat = %q, want %q", got, visionTest)
	}
	if got := flowOf(targetB.Id, emailB); got != "" {
		t.Fatalf("Scenario B flow_override after repeat = %q, want empty", got)
	}
	if got := flowOf(targetC.Id, emailC); got != "" {
		t.Fatalf("Scenario C flow_override after repeat = %q, want empty", got)
	}
}
