package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type aliasNodeRecord struct {
	mu              sync.Mutex
	inbound         model.Inbound
	adds            int
	updates         []int
	deletes         int
	failClientOp    bool
	clientAdds      int
	beforeClientAck func()
}

func startAliasBaselineNode(t *testing.T, initial model.Inbound) (*httptest.Server, *aliasNodeRecord) {
	t.Helper()
	rec := &aliasNodeRecord{inbound: initial}
	writeOK := func(w http.ResponseWriter, obj any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "msg": "", "obj": obj})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/panel/api/inbounds/catalog", func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		ib := rec.inbound
		rec.mu.Unlock()
		writeOK(w, []map[string]any{{
			"id":       ib.Id,
			"tag":      ib.Tag,
			"remark":   ib.Remark,
			"listen":   ib.Listen,
			"port":     ib.Port,
			"protocol": ib.Protocol,
		}})
	})
	mux.HandleFunc("/panel/api/inbounds/list", func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		ib := rec.inbound
		rec.mu.Unlock()
		writeOK(w, []*model.Inbound{&ib})
	})
	mux.HandleFunc("/panel/api/inbounds/add", func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		rec.adds++
		rec.mu.Unlock()
		writeOK(w, map[string]any{"id": 999, "tag": "unexpected-add"})
	})
	mux.HandleFunc("/panel/api/inbounds/update/", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		idStr := strings.TrimPrefix(r.URL.Path, "/panel/api/inbounds/update/")
		id, _ := strconv.Atoi(idStr)
		rec.mu.Lock()
		rec.updates = append(rec.updates, id)
		rec.inbound.Remark = r.PostForm.Get("remark")
		if tag := r.PostForm.Get("tag"); tag != "" {
			rec.inbound.Tag = tag
		}
		if settings := r.PostForm.Get("settings"); settings != "" {
			rec.inbound.Settings = settings
		}
		if stream := r.PostForm.Get("streamSettings"); stream != "" {
			rec.inbound.StreamSettings = stream
		}
		rec.mu.Unlock()
		writeOK(w, nil)
	})
	mux.HandleFunc("/panel/api/inbounds/del/", func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		rec.deletes++
		rec.mu.Unlock()
		writeOK(w, nil)
	})
	addClient := func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		fail, beforeAck := rec.failClientOp, rec.beforeClientAck
		rec.clientAdds++
		rec.mu.Unlock()
		if beforeAck != nil {
			beforeAck()
		}
		if fail {
			http.Error(w, `{"success":false,"msg":"not found"}`, http.StatusNotFound)
			return
		}
		writeOK(w, nil)
	}
	mux.HandleFunc("/panel/api/inbounds/addClient", addClient)
	mux.HandleFunc("/panel/api/clients/add", addClient)
	mux.HandleFunc("/panel/api/inbounds/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/delClientByEmail/") {
			rec.mu.Lock()
			fail := rec.failClientOp
			rec.mu.Unlock()
			if fail {
				http.Error(w, `{"success":false,"msg":"not found"}`, http.StatusNotFound)
				return
			}
			writeOK(w, nil)
			return
		}
		http.NotFound(w, r)
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return ts, rec
}

func setupDeliveredBaselineDB(t *testing.T) {
	t.Helper()
	setupConflictDB(t)
	db := database.GetDB()
	if db.Name() == database.DialectPostgres {
		resetScaleTables(t, db, "inbounds", "clients", "client_inbounds", "client_traffics", "nodes", "node_client_traffics", "inbound_move_jobs")
	}
}

func TestAliasDeliveredBaselineImportRenameRestartAndEdit(t *testing.T) {
	for _, syncMode := range []string{"all", "selected"} {
		t.Run("mode_"+syncMode, func(t *testing.T) {
			setupDeliveredBaselineDB(t)
			initial := model.Inbound{
				Id:             41,
				Tag:            "inbound-8443",
				Remark:         "original-remark",
				Listen:         "",
				Port:           8443,
				Protocol:       model.VLESS,
				Enable:         true,
				Settings:       `{"clients":[{"id":"11111111-1111-4111-8111-111111111111","email":"c1@example.test","enable":true}]}`,
				StreamSettings: `{"network":"tcp","security":"none","tcpSettings":{}}`,
				Sniffing:       `{"enabled":false}`,
			}
			ts, rec := startAliasBaselineNode(t, initial)
			var selectedTags []string
			if syncMode == "selected" {
				selectedTags = []string{"inbound-8443"}
			}
			node := reconcileTestNode(t, ts, "import-repro-"+syncMode, syncMode, selectedTags)
			node.Guid = "peer-guid-7762"
			if err := database.GetDB().Model(node).Update("guid", node.Guid).Error; err != nil {
				t.Fatal(err)
			}

			// 1. Clean import with zero prior master pushes seeds durable node_delivered_fp.
			svc := &InboundService{}
			snapIb := initial
			snapIb.OriginNodeGuid = node.Guid
			snapIb.ClientStats = []xray.ClientTraffic{{Email: "c1@example.test", Enable: true}}
			if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{
				Inbounds: []*model.Inbound{&snapIb},
			}, false, false); err != nil {
				t.Fatalf("clean import SetRemoteTraffic: %v", err)
			}
			var imported model.Inbound
			if err := database.GetDB().Where("node_id = ? AND port = ?", node.Id, 8443).First(&imported).Error; err != nil {
				t.Fatalf("load imported inbound: %v", err)
			}
			if len(imported.NodeDeliveredFp) != 64 {
				t.Fatalf("imported inbound node_delivered_fp = %q, want 64-char SHA-256", imported.NodeDeliveredFp)
			}
			initialFP := imported.NodeDeliveredFp

			// 2. Rename inbound tag on node, simulate master restart (fresh Remote), edit remark on master.
			rec.mu.Lock()
			rec.inbound.Tag = "renamed-on-node"
			rec.mu.Unlock()

			freshRemote := runtime.NewRemote(node, nil)
			editReq := imported
			editReq.Remark = "master-edited-remark"
			editReq.NodeDeliveredFp = ""
			if _, _, err := svc.UpdateInbound(&editReq); err != nil {
				t.Fatalf("UpdateInbound remark edit: %v", err)
			}
			var afterEdit model.Inbound
			if err := database.GetDB().First(&afterEdit, imported.Id).Error; err != nil {
				t.Fatal(err)
			}
			if afterEdit.NodeDeliveredFp != initialFP {
				t.Fatalf("UpdateInbound Save altered node_delivered_fp: got %q want %q", afterEdit.NodeDeliveredFp, initialFP)
			}

			// 3. Reconcile pushes exactly one update to original remote ID 41, zero adds/deletes.
			if err := svc.ReconcileNode(t.Context(), freshRemote, node); err != nil {
				t.Fatalf("ReconcileNode after restart+edit: %v", err)
			}
			rec.mu.Lock()
			updates := slices.Clone(rec.updates)
			adds, deletes := rec.adds, rec.deletes
			remoteAfter := rec.inbound
			rec.mu.Unlock()
			if !slices.Equal(updates, []int{41}) || adds != 0 || deletes != 0 {
				t.Fatalf("remote mutations: updates=%v adds=%d deletes=%d, want updates=[41] adds=0 deletes=0", updates, adds, deletes)
			}
			if remoteAfter.Remark != "master-edited-remark" {
				t.Fatalf("node remark = %q, want master-edited-remark", remoteAfter.Remark)
			}
			var afterPush model.Inbound
			if err := database.GetDB().First(&afterPush, imported.Id).Error; err != nil {
				t.Fatal(err)
			}
			if afterPush.NodeDeliveredFp == "" || afterPush.NodeDeliveredFp == initialFP {
				t.Fatalf("node_delivered_fp did not advance after push: before=%q after=%q", initialFP, afterPush.NodeDeliveredFp)
			}

			// 4. Subsequent reconcile skips, and later clean merge retains the edit.
			if err := svc.ReconcileNode(t.Context(), freshRemote, node); err != nil {
				t.Fatalf("second ReconcileNode: %v", err)
			}
			rec.mu.Lock()
			if len(rec.updates) != 1 {
				rec.mu.Unlock()
				t.Fatalf("converged row re-pushed: updates=%v", rec.updates)
			}
			mergedSnap := rec.inbound
			rec.mu.Unlock()
			mergedSnap.OriginNodeGuid = node.Guid
			mergedSnap.ClientStats = []xray.ClientTraffic{{Email: "c1@example.test", Enable: true}}
			if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{
				Inbounds: []*model.Inbound{&mergedSnap},
			}, false, false); err != nil {
				t.Fatalf("post-push clean merge: %v", err)
			}
			var reloaded model.Inbound
			if err := database.GetDB().First(&reloaded, imported.Id).Error; err != nil {
				t.Fatal(err)
			}
			if reloaded.Remark != "master-edited-remark" {
				t.Fatalf("later clean merge reverted remark to %q", reloaded.Remark)
			}

			// 5. Same-process default-tag TCP->mKCP edit regenerates tag and updates ID 41 in place.
			kcpEdit := reloaded
			kcpEdit.StreamSettings = `{"network":"kcp","security":"none","kcpSettings":{}}`
			if _, _, err := svc.UpdateInbound(&kcpEdit); err != nil {
				t.Fatalf("UpdateInbound TCP->mKCP: %v", err)
			}
			if err := svc.ReconcileNode(t.Context(), freshRemote, node); err != nil {
				t.Fatalf("ReconcileNode TCP->mKCP: %v", err)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if !slices.Equal(rec.updates, []int{41, 41}) || rec.adds != 0 || rec.deletes != 0 {
				t.Fatalf("TCP->mKCP mutations: updates=%v adds=%d deletes=%d", rec.updates, rec.adds, rec.deletes)
			}
			if !strings.Contains(rec.inbound.StreamSettings, `"kcp"`) {
				t.Fatalf("TCP->mKCP streamSettings not delivered: %s", rec.inbound.StreamSettings)
			}
		})
	}
}

func TestAliasDeliveredBaselineUnchangedAndUpgradedRows(t *testing.T) {
	setupDeliveredBaselineDB(t)
	initial := model.Inbound{
		Id:             52,
		Tag:            "node-orig-52",
		Remark:         "node-remark",
		Listen:         "",
		Port:           8444,
		Protocol:       model.VLESS,
		Enable:         true,
		Settings:       `{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"keep@example.test","enable":true}]}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Sniffing:       `{"enabled":false}`,
	}
	ts, rec := startAliasBaselineNode(t, initial)
	node := reconcileTestNode(t, ts, "unchanged-node", "all", nil)
	node.Guid = "peer-guid-unchanged"
	if err := database.GetDB().Model(node).Update("guid", node.Guid).Error; err != nil {
		t.Fatal(err)
	}

	svc := &InboundService{}
	snapIb := initial
	snapIb.OriginNodeGuid = node.Guid
	snapIb.ClientStats = []xray.ClientTraffic{{Email: "keep@example.test", Enable: true}}
	if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&snapIb}}, false, false); err != nil {
		t.Fatal(err)
	}
	var central model.Inbound
	if err := database.GetDB().Where("node_id = ? AND port = ?", node.Id, 8444).First(&central).Error; err != nil {
		t.Fatal(err)
	}

	// Node-side rename + node-only client/remark while master is unchanged: zero remote mutations on rediscovery.
	rec.mu.Lock()
	rec.inbound.Tag = "node-renamed-52"
	rec.inbound.Remark = "node-only-remark"
	rec.inbound.Settings = `{"clients":[{"id":"22222222-2222-4222-8222-222222222222","email":"keep@example.test","enable":true},{"id":"33333333-3333-4333-8333-333333333333","email":"nodeonly@example.test","enable":true}]}`
	nodeOnlySnap := rec.inbound
	rec.mu.Unlock()

	freshRemote := runtime.NewRemote(node, nil)
	if err := svc.ReconcileNode(t.Context(), freshRemote, node); err != nil {
		t.Fatalf("ReconcileNode unchanged master: %v", err)
	}
	rec.mu.Lock()
	if len(rec.updates) != 0 || rec.adds != 0 || rec.deletes != 0 {
		rec.mu.Unlock()
		t.Fatalf("unchanged master mutated node: updates=%v adds=%d deletes=%d", rec.updates, rec.adds, rec.deletes)
	}
	rec.mu.Unlock()

	nodeOnlySnap.OriginNodeGuid = node.Guid
	nodeOnlySnap.ClientStats = []xray.ClientTraffic{
		{Email: "keep@example.test", Enable: true},
		{Email: "nodeonly@example.test", Enable: true},
	}
	if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&nodeOnlySnap}}, false, false); err != nil {
		t.Fatalf("clean adoption of node-only edit: %v", err)
	}
	var adopted model.Inbound
	if err := database.GetDB().First(&adopted, central.Id).Error; err != nil {
		t.Fatal(err)
	}
	if adopted.Remark != "node-only-remark" || !strings.Contains(adopted.Settings, "nodeonly@example.test") {
		t.Fatalf("node-only changes not adopted: remark=%q settings=%s", adopted.Remark, adopted.Settings)
	}

	// Simulate an upgraded row (empty baseline): AdoptInboundAlias must not fabricate DB baseline.
	if err := database.GetDB().Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE id = ?", central.Id).Error; err != nil {
		t.Fatal(err)
	}
	var revBefore string
	if err := database.GetDB().Table("inbounds").Select("snapshot_revision").Where("id = ?", central.Id).Scan(&revBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileNode(t.Context(), runtime.NewRemote(node, nil), node); err != nil {
		t.Fatalf("ReconcileNode upgraded empty row: %v", err)
	}
	var afterAdopt model.Inbound
	if err := database.GetDB().First(&afterAdopt, central.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterAdopt.NodeDeliveredFp != "" {
		t.Fatalf("AdoptInboundAlias persisted fabricated baseline %q for empty upgraded row", afterAdopt.NodeDeliveredFp)
	}

	// First authoritative clean observation seeds node_delivered_fp without changing snapshot_revision.
	if _, err := svc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{
		Inbounds:           []*model.Inbound{&nodeOnlySnap},
		StructuralRevision: "clean-seed-rev",
	}, false, false); err != nil {
		t.Fatalf("clean observation seeding upgraded row: %v", err)
	}
	var seeded model.Inbound
	if err := database.GetDB().First(&seeded, central.Id).Error; err != nil {
		t.Fatal(err)
	}
	if len(seeded.NodeDeliveredFp) != 64 {
		t.Fatalf("clean observation did not seed baseline: %q", seeded.NodeDeliveredFp)
	}
	if seeded.SnapshotRevision != revBefore {
		t.Fatalf("seeding node_delivered_fp changed snapshot_revision: %q -> %q", revBefore, seeded.SnapshotRevision)
	}
}

func TestAliasDeliveredBaselineSurvivesFailedClientPushAndAdvancesProvenDelta(t *testing.T) {
	setupDeliveredBaselineDB(t)
	initial := model.Inbound{
		Id:             63,
		Tag:            "node-orig-63",
		Remark:         "client-repro",
		Listen:         "",
		Port:           8445,
		Protocol:       model.VLESS,
		Enable:         true,
		Settings:       `{"clients":[{"id":"44444444-4444-4444-8444-444444444444","email":"stay@example.test","enable":true},{"id":"55555555-5555-4555-8555-555555555555","email":"detach@example.test","enable":true}]}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
		Sniffing:       `{"enabled":false}`,
	}
	ts, rec := startAliasBaselineNode(t, initial)
	node := reconcileTestNode(t, ts, "client-push-node", "all", nil)
	node.Guid = "peer-guid-clients"
	if err := database.GetDB().Model(node).Update("guid", node.Guid).Error; err != nil {
		t.Fatal(err)
	}

	inboundSvc := &InboundService{}
	clientSvc := &ClientService{}
	snapIb := initial
	snapIb.OriginNodeGuid = node.Guid
	snapIb.ClientStats = []xray.ClientTraffic{
		{Email: "stay@example.test", Enable: true},
		{Email: "detach@example.test", Enable: true},
	}
	if _, err := inboundSvc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&snapIb}}, false, false); err != nil {
		t.Fatal(err)
	}
	var central model.Inbound
	if err := database.GetDB().Where("node_id = ? AND port = ?", node.Id, 8445).First(&central).Error; err != nil {
		t.Fatal(err)
	}
	confirmedFP := central.NodeDeliveredFp
	if len(confirmedFP) != 64 {
		t.Fatalf("expected seeded baseline, got %q", confirmedFP)
	}

	// Node renames tag; master restarts with fresh Remote (alias unknown).
	rec.mu.Lock()
	rec.inbound.Tag = "renamed-client-alias"
	rec.mu.Unlock()
	mgr := runtime.NewManager(runtime.LocalDeps{})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })
	freshRemote := runtime.NewRemote(node, nil)
	mgr.SetRuntimeOverride(node.Id, freshRemote)
	t.Cleanup(func() { mgr.SetRuntimeOverride(node.Id, nil) })

	// 1. Add a client via grouped Create while alias is unknown -> live push fails and calls ForgetPushedInbound.
	added := model.Client{
		ID:     "66666666-6666-4666-8666-666666666666",
		Email:  "added-after-restart@example.test",
		Enable: true,
	}
	if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{Client: added, InboundIds: []int{central.Id}}); err != nil {
		t.Fatalf("ClientService.Create: %v", err)
	}
	// 2. Detach an existing client while alias is still unknown -> DeleteUser fails and calls ForgetPushedInbound.
	if _, err := clientSvc.DelInboundClientByEmail(inboundSvc, central.Id, "detach@example.test", true, false); err != nil {
		t.Fatalf("DelInboundClientByEmail: %v", err)
	}

	// Durable baseline must survive both failed pushes, and node stays dirty.
	var afterClientOps model.Inbound
	if err := database.GetDB().First(&afterClientOps, central.Id).Error; err != nil {
		t.Fatal(err)
	}
	if afterClientOps.NodeDeliveredFp != confirmedFP {
		t.Fatalf("failed client push erased durable baseline: got %q want %q", afterClientOps.NodeDeliveredFp, confirmedFP)
	}
	var nodeState model.Node
	if err := database.GetDB().Select("config_dirty").First(&nodeState, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !nodeState.ConfigDirty {
		t.Fatal("expected node to remain config_dirty after failed live client pushes")
	}

	// Reconcile adopts alias, sees row differs from surviving baseline, pushes update to ID 63.
	if err := inboundSvc.ReconcileNode(t.Context(), freshRemote, node); err != nil {
		t.Fatalf("ReconcileNode after failed client pushes: %v", err)
	}
	rec.mu.Lock()
	deliveredSettings := rec.inbound.Settings
	updates := slices.Clone(rec.updates)
	rec.mu.Unlock()
	if !slices.Equal(updates, []int{63}) {
		t.Fatalf("updates = %v, want [63]", updates)
	}
	if !strings.Contains(deliveredSettings, "added-after-restart@example.test") || strings.Contains(deliveredSettings, "detach@example.test") {
		t.Fatalf("reconciled settings mismatch: %s", deliveredSettings)
	}

	// Clean merge preserves added client and does not resurrect detached client.
	rec.mu.Lock()
	cleanSnap := rec.inbound
	rec.mu.Unlock()
	cleanSnap.OriginNodeGuid = node.Guid
	cleanSnap.ClientStats = []xray.ClientTraffic{
		{Email: "stay@example.test", Enable: true},
		{Email: "added-after-restart@example.test", Enable: true},
	}
	if _, err := inboundSvc.SetRemoteTraffic(node.Id, &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{&cleanSnap}}, false, false); err != nil {
		t.Fatalf("post-reconcile clean merge: %v", err)
	}
	var finalIb model.Inbound
	if err := database.GetDB().First(&finalIb, central.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(finalIb.Settings, "added-after-restart@example.test") || strings.Contains(finalIb.Settings, "detach@example.test") {
		t.Fatalf("clean merge lost client edits: %s", finalIb.Settings)
	}

	// Partial ack + proven delta advance on grouped Create with 2 inbounds.
	peer, gNode, gInbounds, gRemote := setupGroupedCreatePeer(t)
	first, second := gInbounds[0], gInbounds[1]
	fp1 := runtime.InboundWireFingerprint(first, gNode.Id)
	fp2 := runtime.InboundWireFingerprint(second, gNode.Id)
	if err := database.GetDB().Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ?", fp1, first.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ?", fp2, second.Id).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate partial ack: remove second tag from peer so first succeeds and second fails.
	peer.mu.Lock()
	delete(peer.tags, second.Tag)
	peer.mu.Unlock()
	partialClient := groupedRecoveryClient("partial-delta@example.test")
	if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{Client: partialClient, InboundIds: []int{first.Id, second.Id}}); err != nil {
		t.Fatalf("grouped Create partial ack: %v", err)
	}
	var firstAfter, secondAfter model.Inbound
	if err := database.GetDB().First(&firstAfter, first.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&secondAfter, second.Id).Error; err != nil {
		t.Fatal(err)
	}
	if firstAfter.NodeDeliveredFp == fp1 || firstAfter.NodeDeliveredFp != runtime.InboundWireFingerprint(&firstAfter, gNode.Id) {
		t.Fatalf("acknowledged inbound did not advance durable baseline: before=%q after=%q", fp1, firstAfter.NodeDeliveredFp)
	}
	if secondAfter.NodeDeliveredFp != fp2 {
		t.Fatalf("unacknowledged inbound lost old durable baseline: got %q want %q", secondAfter.NodeDeliveredFp, fp2)
	}
	// Restore second tag on peer; two reconciles converge second once, then zero pushes.
	peer.mu.Lock()
	peer.tags[second.Tag] = 102
	peer.mu.Unlock()
	if err := inboundSvc.ReconcileNode(t.Context(), gRemote, gNode); err != nil {
		t.Fatalf("converging ReconcileNode: %v", err)
	}
	peer.mu.Lock()
	updatesAfterFirst := slices.Clone(peer.updates)
	peer.mu.Unlock()
	if !slices.Equal(updatesAfterFirst, []int{102}) {
		t.Fatalf("expected only unacknowledged inbound 102 pushed, got updates=%v", updatesAfterFirst)
	}
	if err := inboundSvc.ReconcileNode(t.Context(), gRemote, gNode); err != nil {
		t.Fatalf("converged ReconcileNode: %v", err)
	}
	peer.mu.Lock()
	if len(peer.updates) != 1 {
		peer.mu.Unlock()
		t.Fatalf("converged inbounds re-pushed: updates=%v", peer.updates)
	}
	peer.mu.Unlock()
}

func TestDeliveredBaselineCrossNodeIsolationOwnershipAndGuards(t *testing.T) {
	setupDeliveredBaselineDB(t)
	db := database.GetDB()

	// 1. Bare/prefixed tag collision across node 1, node 2, and local inbound.
	n1 := &model.Node{Name: "iso-n1", Address: "127.0.0.1", Port: 2096, ApiToken: "t1", Enable: true, Guid: "guid-n1"}
	n2 := &model.Node{Name: "iso-n2", Address: "127.0.0.1", Port: 2097, ApiToken: "t2", Enable: true, Guid: "guid-n2"}
	if err := db.Create(n1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(n2).Error; err != nil {
		t.Fatal(err)
	}
	tagN1 := "n" + strconv.Itoa(n1.Id) + "-in-443-tcp"
	seedInboundConflictNode(t, tagN1, "", 14431, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, &n1.Id)
	seedInboundConflictNode(t, "in-443-tcp", "", 14432, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, &n2.Id)
	seedInboundConflictNode(t, "local-443", "", 14433, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, nil)
	loadByTag := func(tag string) model.Inbound {
		var row model.Inbound
		if err := db.Where("tag = ?", tag).First(&row).Error; err != nil {
			t.Fatalf("load %s: %v", tag, err)
		}
		return row
	}
	ibN1 := loadByTag(tagN1)
	ibN2 := loadByTag("in-443-tcp")
	ibLocal := loadByTag("local-443")

	fp1 := strings.Repeat("1", 64)
	fp2 := strings.Repeat("2", 64)
	fpLocal := strings.Repeat("3", 64)
	for _, pair := range []struct {
		id int
		fp string
	}{{ibN1.Id, fp1}, {ibN2.Id, fp2}, {ibLocal.Id, fpLocal}} {
		if err := db.Exec("UPDATE inbounds SET node_delivered_fp = ? WHERE id = ?", pair.fp, pair.id).Error; err != nil {
			t.Fatal(err)
		}
	}

	rem1 := runtime.NewRemote(n1, nil)
	readFP := func(id int) string {
		var fp string
		if err := db.Table("inbounds").Select("node_delivered_fp").Where("id = ?", id).Scan(&fp).Error; err != nil {
			t.Fatal(err)
		}
		return fp
	}
	// 2. Ownership transfer via inboundmove clears old baseline; stale late ack from node 1 is rejected.
	dbGen := database.ConnectionGeneration()
	if err := db.Model(&model.Inbound{}).Where("id = ?", ibN1.Id).Updates(map[string]any{"node_id": n2.Id, "origin_node_guid": n2.Guid}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE id = ?", ibN1.Id).Error; err != nil {
		t.Fatal(err)
	}
	staleErr := persistInboundDeliveredFingerprint(t.Context(), deliveredFingerprintGuard{
		inboundID:  ibN1.Id,
		nodeID:     n1.Id,
		generation: dbGen,
		remote:     rem1,
	}, strings.Repeat("9", 64))
	if !errors.Is(staleErr, errDeliveredFingerprintStale) {
		t.Fatalf("stale owner write err = %v, want errDeliveredFingerprintStale", staleErr)
	}
	if got := readFP(ibN1.Id); got != "" {
		t.Fatalf("stale owner write mutated new owner's baseline: %q", got)
	}

	// 3. Generation fencing blocks stale writes after DB replacement.
	genErr := persistInboundDeliveredFingerprint(t.Context(), deliveredFingerprintGuard{
		inboundID:  ibN2.Id,
		nodeID:     n2.Id,
		generation: dbGen + 99,
		remote:     runtime.NewRemote(n2, nil),
	}, strings.Repeat("8", 64))
	if !errors.Is(genErr, context.Canceled) {
		t.Fatalf("stale generation err = %v, want context.Canceled", genErr)
	}
	if got := readFP(ibN2.Id); got != fp2 {
		t.Fatalf("stale generation write mutated baseline: got %q want %q", got, fp2)
	}

	// 4. Active move fence blocks post-RPC baseline persistence.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ibN2.Id).Update("origin_node_guid", n2.Guid).Error; err != nil {
		t.Fatal(err)
	}
	job, err := inboundmove.Reserve(t.Context(), db, inboundmove.Plan{
		OperationID:       "11111111-1111-4111-8111-111111117762",
		InboundID:         ibN2.Id,
		SourceNodeID:      n2.Id,
		DestinationNodeID: n1.Id,
		SnapshotDigest:    strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatalf("reserve move fence: %v", err)
	}
	fenceErr := persistInboundDeliveredFingerprint(t.Context(), deliveredFingerprintGuard{
		inboundID:  ibN2.Id,
		nodeID:     n2.Id,
		generation: dbGen,
		remote:     runtime.NewRemote(n2, nil),
	}, strings.Repeat("7", 64))
	if !errors.Is(fenceErr, inboundmove.ErrReserved) {
		t.Fatalf("move-fenced persist err = %v, want ErrReserved", fenceErr)
	}
	if err := inboundmove.CancelBeforeExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatalf("cancel move fence: %v", err)
	}

	// 5. Same-peer restart retains baseline; genuine peer GUID swap clears it atomically.
	nodeSvc := &NodeService{}
	if _, err := nodeSvc.updateHeartbeat(t.Context(), n2.Id, nil, false, HeartbeatPatch{Status: "online", Guid: n2.Guid, UptimeSecs: 5}); err != nil {
		t.Fatalf("same-peer updateHeartbeat: %v", err)
	}
	if got := readFP(ibN2.Id); got != fp2 {
		t.Fatalf("same-peer restart cleared baseline: got %q want %q", got, fp2)
	}
	if _, err := nodeSvc.updateHeartbeat(t.Context(), n2.Id, nil, false, HeartbeatPatch{Status: "online", Guid: "brand-new-peer-guid", UptimeSecs: 10}); err != nil {
		t.Fatalf("peer-swap updateHeartbeat: %v", err)
	}
	if got := readFP(ibN2.Id); got != "" {
		t.Fatalf("peer GUID swap left stale baseline %q", got)
	}

	// 6. Clean adoption rollback after savepoint write leaves no durable baseline.
	if err := db.Model(&model.Node{}).Where("id = ?", n2.Id).Update("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE inbounds SET node_delivered_fp = '' WHERE id = ?", ibN2.Id).Error; err != nil {
		t.Fatal(err)
	}
	rollbackErr := errors.New("injected late merge rollback")
	rollbackCb := "test_delivered_fp_rollback_7762"
	if err := db.Callback().Create().Before("gorm:create").Register(rollbackCb, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "node_client_traffics" {
			_ = tx.AddError(rollbackErr)
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Callback().Create().Remove(rollbackCb) }()
	rollbackSnap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{{
			Id:             88,
			Tag:            ibN2.Tag,
			Port:           ibN2.Port,
			Protocol:       ibN2.Protocol,
			Listen:         ibN2.Listen,
			Enable:         true,
			Settings:       `{"clients":[{"id":"77777777-7777-4777-8777-777777777777","email":"rb@example.test","enable":true}]}`,
			StreamSettings: `{"network":"tcp"}`,
			OriginNodeGuid: "brand-new-peer-guid",
			ClientStats:    []xray.ClientTraffic{{Email: "rb@example.test", Enable: true, Up: 100}},
		}},
	}
	svc := &InboundService{}
	if _, err := svc.SetRemoteTraffic(n2.Id, rollbackSnap, false, false); !errors.Is(err, rollbackErr) {
		t.Fatalf("late rollback merge err = %v, want %v", err, rollbackErr)
	}
	if got := readFP(ibN2.Id); got != "" {
		t.Fatalf("rolled-back adoption left durable baseline %q", got)
	}
	_ = db.Callback().Create().Remove(rollbackCb)

	// 7. Stale peer GUID fails persistence; failed persist during ReconcileNode returns error and drops volatile skip.
	ts, rec := startAliasBaselineNode(t, model.Inbound{
		Id: 77, Tag: "fail-persist", Port: 14439, Protocol: model.VLESS, Enable: true,
		Settings: `{"clients":[]}`, StreamSettings: `{"network":"tcp"}`,
	})
	nodeFail := reconcileTestNode(t, ts, "fail-persist-node", "all", nil)
	if err := db.Model(&model.Node{}).Where("id = ?", nodeFail.Id).Update("guid", "guid-after-swap").Error; err != nil {
		t.Fatal(err)
	}
	nodeFail.Guid = "guid-before-swap"
	seedInboundConflictNode(t, "fail-persist", "", 14439, model.VLESS, `{"network":"tcp"}`, `{"clients":[]}`, &nodeFail.Id)
	rtFail := runtime.NewRemote(nodeFail, nil)
	if err := svc.ReconcileNode(t.Context(), rtFail, nodeFail); err == nil {
		t.Fatal("ReconcileNode with stale peer GUID succeeded, want observable persistence error")
	}
	// Retry with the actual current enrollment; the stale Remote must not push.
	currentNode, err := (&NodeService{}).GetById(nodeFail.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileNode(t.Context(), runtime.NewRemote(currentNode, nil), currentNode); err != nil {
		t.Fatalf("retry ReconcileNode with current GUID: %v", err)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if !slices.Equal(rec.updates, []int{77}) {
		t.Fatalf("expected one push on the current enrollment, updates=%v", rec.updates)
	}
}

func TestAliasDeliveredBaselineRejectsSupersededClientDelivery(t *testing.T) {
	const emptySettings = "{\"clients\":[]}"
	for _, mode := range []string{"queued binding change", "in-flight guid change", "failed identity read", "stale generation", "same enrollment with empty guid"} {
		t.Run(mode, func(t *testing.T) {
			setupDeliveredBaselineDB(t)
			db := database.GetDB()
			initial := model.Inbound{
				Id: 77, Tag: "delivery", Port: 14439, Protocol: model.VLESS, Enable: true,
				Settings: emptySettings, StreamSettings: "{}",
			}
			oldServer, oldPeer := startAliasBaselineNode(t, initial)
			newServer, newPeer := startAliasBaselineNode(t, initial)
			node := reconcileTestNode(t, oldServer, "delivery", "all", nil)
			other := reconcileTestNode(t, newServer, "replacement-fixture", "all", nil)
			if mode != "same enrollment with empty guid" {
				if err := db.Model(node).Update("guid", "old-guid").Error; err != nil {
					t.Fatal(err)
				}
				node.Guid = "old-guid"
			}
			seedInboundConflictNode(t, initial.Tag, "", initial.Port, model.VLESS, "{}", emptySettings, &node.Id)
			var row model.Inbound
			if err := db.Where("node_id = ? AND tag = ?", node.Id, initial.Tag).Take(&row).Error; err != nil {
				t.Fatal(err)
			}
			originalFP := runtime.InboundWireFingerprint(&row, node.Id)
			if err := setInboundDeliveredFingerprintTx(db, row.Id, node.Id, originalFP); err != nil {
				t.Fatal(err)
			}
			mgr := runtime.NewManager(runtime.LocalDeps{})
			previousMgr := runtime.GetManager()
			runtime.SetManager(mgr)
			t.Cleanup(func() { runtime.SetManager(previousMgr) })
			remote := runtime.NewRemote(node, nil)
			mgr.SetRuntimeOverride(node.Id, remote)
			remote.RecordAdoptedInbound(&row)

			// A lane-local turn allows the desired edit to commit before delivery.
			hold := reserveNodeConfigTurn(node.Id, row.Id, nodeClientDelta)
			started := make(chan struct{})
			releaseAck := make(chan struct{})
			unblockAck := sync.OnceFunc(func() { close(releaseAck) })
			if mode == "in-flight guid change" {
				oldPeer.beforeClientAck = func() { close(started); <-releaseAck }
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			done := make(chan error, 1)
			exited := make(chan struct{})
			defer func() {
				hold.release()
				unblockAck()
				<-exited
			}()
			clientSvc, svc := (&ClientService{}).TrackNodeApplies(), &InboundService{}
			client := groupedRecoveryClient("queued-alias@x")
			readErr := errors.New("injected delivery identity read failure")
			const readHook = "test:delivery_identity_read"
			removeReadHook := sync.OnceFunc(func() { _ = db.Callback().Query().Remove(readHook) })
			if mode == "failed identity read" {
				if err := db.Callback().Query().Before("gorm:query").Register(readHook, func(tx *gorm.DB) {
					if tx.Statement.Table == "nodes" && slices.Contains(tx.Statement.Selects, "pinned_cert_sha256") {
						_ = tx.AddError(readErr)
					}
				}); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(removeReadHook)
			}
			go func() {
				defer close(exited)
				_, err := clientSvc.CreateWithContext(ctx, svc, &ClientCreatePayload{Client: client, InboundIds: []int{row.Id}})
				done <- err
			}()
			waitInboundDeliveryQueue(t, ctx, hold, 2)
			if mode == "stale generation" {
				// Simulate the queued payload's pre-restore generation.
				nodeConfigDispatchMu.Lock()
				queued := hold.group.inbounds[row.Id].Back().Value.(*nodeConfigTurn)
				queued.generation--
				nodeConfigDispatchMu.Unlock()
			}
			if mode == "in-flight guid change" {
				hold.release()
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("old peer did not receive the request")
				}
			}
			if mode == "in-flight guid change" || mode == "queued binding change" {
				if mode == "in-flight guid change" {
					sampled, err := (&NodeService{}).GetById(node.Id)
					if err != nil {
						t.Fatal(err)
					}
					if updated, err := (&NodeService{}).UpdateHeartbeatForEnrollment(ctx, sampled, HeartbeatPatch{
						Status: "online", Guid: "replacement-guid", LastHeartbeat: time.Now().Unix(),
					}); err != nil || !updated {
						t.Fatalf("peer swap: updated=%t err=%v", updated, err)
					}
				}
				if err := db.Model(node).Update("port", other.Port).Error; err != nil {
					t.Fatal(err)
				}
			}
			hold.release()
			unblockAck()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("client commit did not finish")
			}
			if mode == "failed identity read" {
				removeReadHook()
			}
			var after model.Inbound
			if err := db.Take(&after, row.Id).Error; err != nil {
				t.Fatal(err)
			}
			oldPeer.mu.Lock()
			requests := oldPeer.clientAdds
			oldPeer.mu.Unlock()
			if mode == "same enrollment with empty guid" {
				if requests != 1 || after.NodeDeliveredFp != runtime.InboundWireFingerprint(&after, node.Id) || after.NodeDeliveredFp == originalFP {
					t.Fatalf("legacy enrollment did not advance the acknowledged delta: requests=%d", requests)
				}
				return
			}
			wantFP, wantRequests := originalFP, 0
			if mode == "in-flight guid change" {
				wantFP, wantRequests = "", 1
			}
			if requests != wantRequests || after.NodeDeliveredFp != wantFP || !strings.Contains(after.Settings, client.Email) {
				t.Fatalf("superseded delivery recorded: requests=%d, preserved baseline=%t", requests, after.NodeDeliveredFp == wantFP)
			}
			if status := clientSvc.NodeApplyResponse(); status == nil || !status.NodePending {
				t.Fatal("committed client edit did not remain pending")
			}
			current, err := (&NodeService{}).GetById(node.Id)
			if err != nil {
				t.Fatal(err)
			}
			currentRemote := runtime.NewRemote(current, nil)
			if err := svc.ReconcileNode(ctx, currentRemote, current); err != nil {
				t.Fatal(err)
			}
			peer := newPeer
			if mode == "failed identity read" || mode == "stale generation" {
				peer = oldPeer
			}
			peer.mu.Lock()
			got := peer.inbound.Settings
			peer.mu.Unlock()
			if !strings.Contains(got, client.Email) {
				t.Fatal("current peer did not receive the pending edit")
			}
			if err := db.Take(&after, row.Id).Error; err != nil || after.NodeDeliveredFp != runtime.InboundWireFingerprint(&after, node.Id) {
				t.Fatalf("current peer's acknowledgement did not establish baseline: %v", err)
			}
		})
	}
}

func waitInboundDeliveryQueue(t *testing.T, ctx context.Context, hold *nodeConfigTurn, size int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		nodeConfigDispatchMu.Lock()
		queued := hold.group.inbounds[hold.inboundID].Len()
		nodeConfigDispatchMu.Unlock()
		if queued == size {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("node delivery queue length = %d, want %d", queued, size)
		case <-ticker.C:
		}
	}
}
