package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func seedConfirmedRemoteInbound(t *testing.T, nodeID, port int, clients []model.Client) *model.Inbound {
	t.Helper()
	ib := nodeInbound(t, nodeID, port, clients)
	db := database.GetDB()
	var fresh model.Inbound
	if err := db.Take(&fresh, ib.Id).Error; err != nil {
		t.Fatalf("reload inbound %d: %v", ib.Id, err)
	}
	built, err := (&InboundService{}).buildInboundForNodePush(db, &fresh)
	if err != nil {
		t.Fatalf("buildInboundForNodePush %d: %v", ib.Id, err)
	}
	fp := runtime.InboundWireFingerprint(built, nodeID)
	if err := setInboundDeliveredFingerprintTx(db, ib.Id, nodeID, fp); err != nil {
		t.Fatalf("setInboundDeliveredFingerprintTx %d: %v", ib.Id, err)
	}
	fresh.NodeDeliveredFp = fp
	return &fresh
}

func seedOfflineNode(t *testing.T, name, guid string) *model.Node {
	t.Helper()
	node := &model.Node{
		Name: name, Scheme: "http", Address: "127.0.0.1", Port: 2096, BasePath: "/",
		ApiToken: "tok-" + name, Enable: true, Status: "offline", Guid: guid, AllowPrivateAddress: true,
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create node %s: %v", name, err)
	}
	return node
}

func requirePendingDeleteIdentities(t *testing.T, nodeID int, email, wantIdentity, wantFallback string) model.NodePendingClientDelete {
	t.Helper()
	var row model.NodePendingClientDelete
	if err := database.GetDB().Where("node_id = ? AND email = ?", nodeID, email).Take(&row).Error; err != nil {
		t.Fatalf("load pending delete node=%d email=%q: %v", nodeID, email, err)
	}
	if row.Identity != wantIdentity {
		t.Fatalf("pending delete node=%d email=%q identity=%q, want %q", nodeID, email, row.Identity, wantIdentity)
	}
	if row.FallbackIdentity != wantFallback {
		t.Fatalf("pending delete node=%d email=%q fallback_identity=%q, want %q", nodeID, email, row.FallbackIdentity, wantFallback)
	}
	return row
}

type boundDeleteStubPeer struct {
	srv       *httptest.Server
	node      *model.Node
	remote    *runtime.Remote
	bindCalls atomic.Int32
}

func startBoundDeleteStubPeer(t *testing.T, stored map[string]model.ClientRecord) *boundDeleteStubPeer {
	t.Helper()
	peer := &boundDeleteStubPeer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete+","+wirecodec.CapClientDeleteOutcome)
		email := r.URL.Query().Get("email")
		switch {
		case r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/catalog") || strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/list") || strings.HasPrefix(r.URL.Path, "/panel/api/server/status")):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": []any{}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/panel/api/clients/get"):
			peer.bindCalls.Add(1)
			wantID := r.URL.Query().Get("deleteBinding")
			rec, ok := stored[email]
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{"deleteRecordId": 0, "deleteVersion": ""}})
				return
			}
			if wantID == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": "original unknown", "obj": map[string]any{"deleteBindingState": "original_identity_unavailable"}})
				return
			}
			if rec.ClientDeleteIdentity() != wantID {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": "identity mismatch", "obj": map[string]any{"deleteBindingState": "receiver_identity_mismatch"}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"obj":     map[string]any{"deleteRecordId": rec.Id, "deleteVersion": rec.ClientDeleteVersion()},
			})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/panel/api/clients/del"):
			version := r.URL.Query().Get("identity")
			recID, _ := strconv.Atoi(r.URL.Query().Get("recordId"))
			rec, ok := stored[email]
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{"deleteOutcome": "verified_absent"}})
				return
			}
			if rec.Id != recID || rec.ClientDeleteVersion() != version {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": "incarnation changed"})
				return
			}
			delete(stored, email)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]any{"deleteOutcome": "applied"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{
		Name: "stub-peer-" + strconv.Itoa(port), Scheme: "http", Address: u.Hostname(), Port: port, BasePath: "/",
		ApiToken: "stub-tok", Enable: true, Status: "offline", Guid: "guid-stub-" + strconv.Itoa(port), AllowPrivateAddress: true,
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("create stub node: %v", err)
	}
	peer.srv = srv
	peer.node = node
	peer.remote = runtime.NewRemote(node, nil)
	return peer
}

func TestNodeDeleteHistoricalEarlierCreatedAtDrift(t *testing.T) {
	const (
		laterTS   = int64(1750000000000)
		earlierTS = int64(1700000000000)
		newerTS   = int64(1760000000000)
	)

	t.Run("single_and_bulk_delete_use_confirmed_node_fallback_and_deliver", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		peerAStored := map[string]model.ClientRecord{
			"drift-import@x":  {Id: 101, Email: "drift-import@x", CreatedAt: laterTS, SubID: "sub-import", UUID: "11111111-1111-4111-8111-111111111111"},
			"drift-readd@x":   {Id: 102, Email: "drift-readd@x", CreatedAt: laterTS, SubID: "sub-readd", UUID: "22222222-2222-4222-8222-222222222222"},
			"drift-bulk@x":    {Id: 103, Email: "drift-bulk@x", CreatedAt: laterTS, SubID: "sub-bulk", UUID: "33333333-3333-4333-8333-333333333333"},
			"drift-upd-ib@x":  {Id: 104, Email: "drift-upd-ib@x", CreatedAt: laterTS, SubID: "sub-updib", UUID: "44444444-4444-4444-8444-444444444444"},
			"drift-bulkdel@x": {Id: 105, Email: "drift-bulkdel@x", CreatedAt: laterTS, SubID: "sub-bulkdel", UUID: "55555555-5555-4555-8555-555555555555"},
		}
		peerA := startBoundDeleteStubPeer(t, peerAStored)
		nodeB := seedOfflineNode(t, "drift-node-b", "guid-drift-b")

		seedA := make([]model.Client, 0, len(peerAStored))
		for _, rec := range peerAStored {
			seedA = append(seedA, model.Client{
				ID: rec.UUID, Email: rec.Email, SubID: rec.SubID, Enable: true, CreatedAt: laterTS,
			})
		}
		seedConfirmedRemoteInbound(t, peerA.node.Id, 34101, seedA)
		ibB := seedConfirmedRemoteInbound(t, nodeB.Id, 34102, nil)

		cs := &ClientService{}
		is := &InboundService{}

		// Producer 1: historical inbound import onto node B with earlier CreatedAt.
		importSettingsBytes, mErr := json.Marshal(map[string]any{
			"decryption": "none",
			"clients": []model.Client{
				{ID: peerAStored["drift-import@x"].UUID, Email: "drift-import@x", SubID: "sub-import", Enable: true, CreatedAt: earlierTS},
				{ID: peerAStored["drift-bulkdel@x"].UUID, Email: "drift-bulkdel@x", SubID: "sub-bulkdel", Enable: true, CreatedAt: earlierTS},
			},
		})
		if mErr != nil {
			t.Fatal(mErr)
		}
		if _, _, err := is.AddInbound(&model.Inbound{
			UserId: 1, NodeID: &nodeB.Id, Tag: "import-b-hist", Enable: true, Listen: "127.0.0.1",
			Port: 34103, Protocol: model.VLESS, Settings: string(importSettingsBytes),
			StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":false}`,
		}); err != nil {
			t.Fatalf("AddInbound import: %v", err)
		}

		// Producer 2: permitted re-add via Create with explicit earlier CreatedAt.
		if _, err := cs.Create(is, &ClientCreatePayload{
			Client:     model.Client{Email: "drift-readd@x", SubID: "sub-readd", Enable: true, CreatedAt: earlierTS},
			InboundIds: []int{ibB.Id},
		}); err != nil {
			t.Fatalf("Create re-add: %v", err)
		}

		// Producer 3: permitted re-add via BulkCreate with explicit earlier CreatedAt.
		bulkRes, _, err := cs.BulkCreate(is, []ClientCreatePayload{{
			Client:     model.Client{Email: "drift-bulk@x", SubID: "sub-bulk", Enable: true, CreatedAt: earlierTS},
			InboundIds: []int{ibB.Id},
		}})
		if err != nil || bulkRes.Created != 1 {
			t.Fatalf("BulkCreate re-add: res=%+v err=%v", bulkRes, err)
		}

		// Producer 4: node-synced UpdateInbound saving settings with earlier CreatedAt.
		ibB2 := nodeInbound(t, nodeB.Id, 34104, nil)
		updSettingsBytes, uErr := json.Marshal(map[string]any{
			"decryption": "none",
			"clients": []model.Client{{
				ID: peerAStored["drift-upd-ib@x"].UUID, Email: "drift-upd-ib@x", SubID: "sub-updib", Enable: true, CreatedAt: earlierTS,
			}},
		})
		if uErr != nil {
			t.Fatal(uErr)
		}
		ibB2.Listen = "127.0.0.1"
		ibB2.StreamSettings = `{"network":"tcp","security":"none"}`
		ibB2.Sniffing = `{"enabled":false}`
		ibB2.Settings = string(updSettingsBytes)
		if _, _, err := (&InboundService{FromNodeSync: true}).UpdateInbound(ibB2); err != nil {
			t.Fatalf("UpdateInbound: %v", err)
		}

		// Earliest-positive canonical merge policy must remain intact.
		for email := range peerAStored {
			rec, rErr := cs.GetRecordByEmail(nil, email)
			if rErr != nil || rec.CreatedAt != earlierTS {
				t.Fatalf("canonical %s CreatedAt=%d err=%v, want %d", email, rec.CreatedAt, rErr, earlierTS)
			}
		}

		for _, email := range []string{"drift-import@x", "drift-readd@x", "drift-bulk@x", "drift-upd-ib@x"} {
			if _, err := cs.DeleteByEmail(is, email, false); err != nil {
				t.Fatalf("DeleteByEmail %s: %v", email, err)
			}
		}
		delRes, _, err := cs.BulkDelete(is, []string{"drift-bulkdel@x"}, false)
		if err != nil || delRes.Deleted != 1 {
			t.Fatalf("BulkDelete: res=%+v err=%v", delRes, err)
		}

		for email, peerRec := range peerAStored {
			wantCanonical := (&model.ClientRecord{Email: email, CreatedAt: earlierTS, SubID: peerRec.SubID}).ClientDeleteIdentity()
			wantFallbackA := peerRec.ClientDeleteIdentity()
			requirePendingDeleteIdentities(t, peerA.node.Id, email, wantCanonical, wantFallbackA)
			requirePendingDeleteIdentities(t, nodeB.Id, email, wantCanonical, "")
		}

		if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err != nil {
			t.Fatalf("deliverNodeClientDeletes nodeA: %v", err)
		}
		if len(peerAStored) != 0 {
			t.Fatalf("peer A retained clients after bound delete: %v", peerAStored)
		}
	})

	t.Run("detached_sibling_that_lowered_receiver_still_deletes_on_primary_canonical_identity", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		// Receiver A already lowered its ClientRecord to earlierTS via inbound X before X was detached.
		peerAStored := map[string]model.ClientRecord{
			"detached-x@x": {Id: 110, Email: "detached-x@x", CreatedAt: earlierTS, SubID: "sub-detx", UUID: "10101010-1010-4010-8010-101010101010"},
		}
		peerA := startBoundDeleteStubPeer(t, peerAStored)
		nodeB := seedOfflineNode(t, "detx-node-b", "guid-detx-b")

		cLater := model.Client{ID: peerAStored["detached-x@x"].UUID, Email: "detached-x@x", SubID: "sub-detx", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		seedConfirmedRemoteInbound(t, peerA.node.Id, 34151, []model.Client{cLater})
		ibX := seedConfirmedRemoteInbound(t, peerA.node.Id, 34152, nil)
		seedConfirmedRemoteInbound(t, nodeB.Id, 34153, []model.Client{cEarlier})

		cs := &ClientService{}
		is := &InboundService{}
		rec, err := cs.GetRecordByEmail(nil, cLater.Email)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cs.Attach(is, rec.Id, []int{ibX.Id}); err != nil {
			t.Fatalf("Attach ibX: %v", err)
		}
		if _, err := cs.Detach(is, rec.Id, []int{ibX.Id}); err != nil {
			t.Fatalf("Detach ibX: %v", err)
		}
		if _, err := cs.Delete(is, rec.Id, false); err != nil {
			t.Fatalf("Delete: %v", err)
		}

		wantPrimary := (&model.ClientRecord{Email: cLater.Email, CreatedAt: earlierTS, SubID: "sub-detx"}).ClientDeleteIdentity()
		wantFallback := (&model.ClientRecord{Email: cLater.Email, CreatedAt: laterTS, SubID: "sub-detx"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, peerA.node.Id, cLater.Email, wantPrimary, wantFallback)

		if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err != nil {
			t.Fatalf("deliverNodeClientDeletes: %v", err)
		}
		if len(peerAStored) != 0 {
			t.Fatalf("peer A retained client after primary canonical bind: %v", peerAStored)
		}
		if got := peerA.bindCalls.Load(); got != 1 {
			t.Fatalf("bind calls = %d, want 1 (primary canonical matched immediately)", got)
		}
	})

	t.Run("unconfirmed_sibling_lost_reply_deletes_whether_receiver_kept_old_or_new_timestamp", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			receiverTS int64
			wantBinds  int32
		}{
			{"receiver_got_unconfirmed_sibling", earlierTS, 1},
			{"receiver_missed_unconfirmed_sibling", laterTS, 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupClientNodeOrderDB(t)
				useTestRuntimeManager(t)

				uid := uuid.NewString()
				peerAStored := map[string]model.ClientRecord{
					"lost-sib@x": {Id: 120, Email: "lost-sib@x", CreatedAt: tc.receiverTS, SubID: "sub-lostsib", UUID: uid},
				}
				peerA := startBoundDeleteStubPeer(t, peerAStored)
				nodeB := seedOfflineNode(t, "lostsib-b", "guid-lostsib-b")

				cLater := model.Client{ID: uid, Email: "lost-sib@x", SubID: "sub-lostsib", Enable: true, CreatedAt: laterTS}
				cNewer := cLater
				cNewer.CreatedAt = newerTS
				cEarlier := cLater
				cEarlier.CreatedAt = earlierTS

				seedConfirmedRemoteInbound(t, peerA.node.Id, 34201, []model.Client{cNewer})
				seedConfirmedRemoteInbound(t, peerA.node.Id, 34202, []model.Client{cLater})
				nodeInbound(t, peerA.node.Id, 34203, []model.Client{cEarlier}) // unconfirmed (NodeDeliveredFp == "")
				seedConfirmedRemoteInbound(t, nodeB.Id, 34204, []model.Client{cEarlier})

				if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, "lost-sib@x", false); err != nil {
					t.Fatalf("DeleteByEmail: %v", err)
				}
				wantPrimary := (&model.ClientRecord{Email: "lost-sib@x", CreatedAt: earlierTS, SubID: "sub-lostsib"}).ClientDeleteIdentity()
				wantFallback := (&model.ClientRecord{Email: "lost-sib@x", CreatedAt: laterTS, SubID: "sub-lostsib"}).ClientDeleteIdentity()
				requirePendingDeleteIdentities(t, peerA.node.Id, "lost-sib@x", wantPrimary, wantFallback)

				if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err != nil {
					t.Fatalf("deliverNodeClientDeletes: %v", err)
				}
				if len(peerAStored) != 0 {
					t.Fatalf("peer A retained client: %v", peerAStored)
				}
				if got := peerA.bindCalls.Load(); got != tc.wantBinds {
					t.Fatalf("bind calls = %d, want %d", got, tc.wantBinds)
				}
			})
		}
	})

	t.Run("multi_inbound_both_confirmed_with_earlier_needs_no_fallback", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "multi-both-a", "guid-multi-both-a")
		cLater := model.Client{ID: uuid.NewString(), Email: "multi-both@x", SubID: "sub-both", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		seedConfirmedRemoteInbound(t, nodeA.Id, 34211, []model.Client{cLater})
		seedConfirmedRemoteInbound(t, nodeA.Id, 34212, []model.Client{cEarlier})

		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, "multi-both@x", false); err != nil {
			t.Fatalf("DeleteByEmail multi-both: %v", err)
		}
		want := (&model.ClientRecord{Email: "multi-both@x", CreatedAt: earlierTS, SubID: "sub-both"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, "multi-both@x", want, "")
	})

	t.Run("exact_confirmed_inbound_outranks_dirty_sibling_attached_offline", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "tier-prec-a", "guid-tier-prec-a")
		nodeB := seedOfflineNode(t, "tier-prec-b", "guid-tier-prec-b")
		cLater := model.Client{ID: uuid.NewString(), Email: "tier-prec@x", SubID: "sub-tier", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		seedConfirmedRemoteInbound(t, nodeA.Id, 34221, []model.Client{cLater})
		ibA2 := seedConfirmedRemoteInbound(t, nodeA.Id, 34222, nil)
		seedConfirmedRemoteInbound(t, nodeB.Id, 34223, []model.Client{cEarlier})
		if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{
			Client:     cEarlier,
			InboundIds: []int{ibA2.Id},
		}); err != nil {
			t.Fatalf("Create offline attach on ibA2: %v", err)
		}
		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, "tier-prec@x", false); err != nil {
			t.Fatalf("DeleteByEmail tier-prec: %v", err)
		}
		wantPrimary := (&model.ClientRecord{Email: "tier-prec@x", CreatedAt: earlierTS, SubID: "sub-tier"}).ClientDeleteIdentity()
		wantFallback := (&model.ClientRecord{Email: "tier-prec@x", CreatedAt: laterTS, SubID: "sub-tier"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, "tier-prec@x", wantPrimary, wantFallback)
	})
}

func TestNodeDeleteProvenIdentityGuardsFailClosed(t *testing.T) {
	const (
		laterTS   = int64(1750000000000)
		earlierTS = int64(1700000000000)
		olderTS   = int64(1600000000000)
	)

	t.Run("unconfirmed_projection_alone_never_proves_delivery", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "unconf-a", "guid-unconf-a")
		nodeB := seedOfflineNode(t, "unconf-b", "guid-unconf-b")
		cLater := model.Client{ID: uuid.NewString(), Email: "unconf@x", SubID: "sub-unconf", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		nodeInbound(t, nodeA.Id, 34301, []model.Client{cLater})
		seedConfirmedRemoteInbound(t, nodeB.Id, 34302, []model.Client{cEarlier})

		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, "unconf@x", false); err != nil {
			t.Fatalf("DeleteByEmail: %v", err)
		}
		wantCanonical := (&model.ClientRecord{Email: "unconf@x", CreatedAt: earlierTS, SubID: "sub-unconf"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, "unconf@x", wantCanonical, "")
	})

	t.Run("address_change_preserves_delivered_fp_while_guid_swap_clears_it", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "rebind-a", "guid-rebind-a")
		nodeB := seedOfflineNode(t, "rebind-b", "guid-rebind-b")
		cLater := model.Client{ID: uuid.NewString(), Email: "rebind@x", SubID: "sub-rebind", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		ibA := seedConfirmedRemoteInbound(t, nodeA.Id, 34311, []model.Client{cLater})
		seedConfirmedRemoteInbound(t, nodeB.Id, 34312, []model.Client{cEarlier})

		// Address/port updates on the same node must preserve node_delivered_fp (#7762/#7764).
		editedNode := *nodeA
		editedNode.Port = 2099
		if err := (&NodeService{}).Update(nodeA.Id, &editedNode); err != nil {
			t.Fatalf("NodeService.Update port: %v", err)
		}
		var fp string
		if err := database.GetDB().Table("inbounds").Select("node_delivered_fp").Where("id = ?", ibA.Id).Scan(&fp).Error; err != nil {
			t.Fatal(err)
		}
		if fp != ibA.NodeDeliveredFp {
			t.Fatalf("address/port edit cleared node_delivered_fp: got %q want %q", fp, ibA.NodeDeliveredFp)
		}

		// A genuine peer GUID swap clears node_delivered_fp so delete produces no fallback.
		if _, err := (&NodeService{}).updateHeartbeat(t.Context(), nodeA.Id, nil, false, HeartbeatPatch{
			Status: "online", Guid: "guid-rebind-swapped", UptimeSecs: 10,
		}); err != nil {
			t.Fatalf("updateHeartbeat swap: %v", err)
		}
		if err := database.GetDB().Table("inbounds").Select("node_delivered_fp").Where("id = ?", ibA.Id).Scan(&fp).Error; err != nil {
			t.Fatal(err)
		}
		if fp != "" {
			t.Fatalf("peer GUID swap kept node_delivered_fp=%q, want empty", fp)
		}

		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, "rebind@x", false); err != nil {
			t.Fatalf("DeleteByEmail: %v", err)
		}
		wantCanonical := (&model.ClientRecord{Email: "rebind@x", CreatedAt: earlierTS, SubID: "sub-rebind"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, "rebind@x", wantCanonical, "")
	})

	t.Run("move_fenced_sibling_inbound_is_not_trusted_on_real_delete_path", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "fence-a", "guid-fence-a")
		nodeB := seedOfflineNode(t, "fence-b", "guid-fence-b")
		cLater := model.Client{ID: uuid.NewString(), Email: "fenced@x", SubID: "sub-fenced", Enable: true, CreatedAt: laterTS}
		cEarlier := cLater
		cEarlier.CreatedAt = earlierTS

		ibA := seedConfirmedRemoteInbound(t, nodeA.Id, 34321, []model.Client{cLater})
		nodeInbound(t, nodeA.Id, 34322, []model.Client{cEarlier})
		seedConfirmedRemoteInbound(t, nodeB.Id, 34323, []model.Client{cEarlier})

		job, err := inboundmove.Reserve(t.Context(), database.GetDB(), inboundmove.Plan{
			OperationID: "22222222-2222-4222-8222-222222227856", InboundID: ibA.Id,
			SourceNodeID: nodeA.Id, DestinationNodeID: nodeB.Id, SnapshotDigest: strings.Repeat("b", 64),
		})
		if err != nil {
			t.Fatalf("reserve move fence: %v", err)
		}
		t.Cleanup(func() {
			_ = inboundmove.CancelBeforeExecution(t.Context(), database.GetDB(), job.OperationID, job.Epoch)
		})

		// DeleteByEmail fails on fenced ibA while committing unfenced sibling ibA2 on nodeA.
		_, _ = (&ClientService{}).DeleteByEmail(&InboundService{}, "fenced@x", false)
		wantCanonical := (&model.ClientRecord{Email: "fenced@x", CreatedAt: earlierTS, SubID: "sub-fenced"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, "fenced@x", wantCanonical, "")
	})

	t.Run("stale_enrollment_or_canonical_mutation_rejects_pre_detach_proof_and_requeue_clears_fallback", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "stale-guard-a", "guid-stale-a")
		c := model.Client{ID: uuid.NewString(), Email: "stale-guard@x", SubID: "sub-stale", Enable: true, CreatedAt: earlierTS}
		seedConfirmedRemoteInbound(t, nodeA.Id, 34331, []model.Client{c})

		rec, err := (&ClientService{}).GetRecordByEmail(nil, c.Email)
		if err != nil {
			t.Fatal(err)
		}
		provenID := (&model.ClientRecord{Email: c.Email, CreatedAt: laterTS, SubID: c.SubID}).ClientDeleteIdentity()
		wantCanonical := rec.ClientDeleteIdentity()

		// Seed a valid fallback first, then verify every stale mutation overwrites and clears it.
		validProof := nodeDeleteProvenMap{{nodeID: nodeA.Id, email: c.Email}: {
			clientID: rec.Id, canonicalTS: rec.CreatedAt, canonicalSub: rec.SubID,
			nodeGuid: nodeA.Guid, nodeCreatedAt: nodeA.CreatedAt, identity: provenID,
		}}
		if _, err := queueNodeClientDeletes(database.GetDB(), &nodeA.Id, []string{c.Email}, validProof); err != nil {
			t.Fatalf("seed fallback: %v", err)
		}
		requirePendingDeleteIdentities(t, nodeA.Id, c.Email, wantCanonical, provenID)

		cases := []struct {
			name  string
			proof nodeDeleteProvenIdentity
		}{
			{"node_guid_changed", nodeDeleteProvenIdentity{clientID: rec.Id, canonicalTS: rec.CreatedAt, canonicalSub: rec.SubID, nodeGuid: "other-guid", nodeCreatedAt: nodeA.CreatedAt, identity: provenID}},
			{"node_created_at_changed", nodeDeleteProvenIdentity{clientID: rec.Id, canonicalTS: rec.CreatedAt, canonicalSub: rec.SubID, nodeGuid: nodeA.Guid, nodeCreatedAt: nodeA.CreatedAt + 1, identity: provenID}},
			{"client_id_changed", nodeDeleteProvenIdentity{clientID: rec.Id + 99, canonicalTS: rec.CreatedAt, canonicalSub: rec.SubID, nodeGuid: nodeA.Guid, nodeCreatedAt: nodeA.CreatedAt, identity: provenID}},
			{"canonical_ts_changed", nodeDeleteProvenIdentity{clientID: rec.Id, canonicalTS: rec.CreatedAt - 1, canonicalSub: rec.SubID, nodeGuid: nodeA.Guid, nodeCreatedAt: nodeA.CreatedAt, identity: provenID}},
			{"canonical_sub_changed", nodeDeleteProvenIdentity{clientID: rec.Id, canonicalTS: rec.CreatedAt, canonicalSub: "other-sub", nodeGuid: nodeA.Guid, nodeCreatedAt: nodeA.CreatedAt, identity: provenID}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pm := nodeDeleteProvenMap{{nodeID: nodeA.Id, email: c.Email}: tc.proof}
				if _, err := queueNodeClientDeletes(database.GetDB(), &nodeA.Id, []string{c.Email}, pm); err != nil {
					t.Fatalf("queueNodeClientDeletes: %v", err)
				}
				requirePendingDeleteIdentities(t, nodeA.Id, c.Email, wantCanonical, "")
			})
		}
	})

	t.Run("lower_than_canonical_inbound_timestamp_and_independent_older_receiver_stay_protected", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		uid := uuid.NewString()
		peerAStored := map[string]model.ClientRecord{
			"corrupt@x": {Id: 130, Email: "corrupt@x", CreatedAt: olderTS, SubID: "sub-corrupt", UUID: uid},
		}
		peerA := startBoundDeleteStubPeer(t, peerAStored)
		c := model.Client{ID: uid, Email: "corrupt@x", SubID: "sub-corrupt", Enable: true, CreatedAt: earlierTS}
		seedConfirmedRemoteInbound(t, peerA.node.Id, 34341, []model.Client{c})
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", c.Email).Update("created_at", laterTS).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, c.Email, false); err != nil {
			t.Fatalf("DeleteByEmail: %v", err)
		}
		wantCanonical := (&model.ClientRecord{Email: c.Email, CreatedAt: laterTS, SubID: c.SubID}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, peerA.node.Id, c.Email, wantCanonical, "")

		// Independent older receiver record (olderTS) must still fail closed with mismatch.
		if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err == nil {
			t.Fatal("expected receiver_identity_mismatch on independent older receiver record")
		}
		if _, kept := peerAStored[c.Email]; !kept {
			t.Fatal("independent older receiver record was deleted")
		}
	})
}

func TestNodeDeleteSubIDEditScopeAndOfflineBoundary(t *testing.T) {
	const ts = int64(1750000000000)

	t.Run("single_inbound_subid_edit_deletes_both_unmodified_and_detached_updated_peer", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			receiverSub string
			detachX     bool
			wantBinds   int32
		}{
			{"other_node_edited_peer_a_kept_old_subid", "sub-v1", false, 2},
			{"same_node_x_edited_and_detached_peer_a_holds_new_subid", "sub-v2", true, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupClientNodeOrderDB(t)
				useTestRuntimeManager(t)

				uid := uuid.NewString()
				peerAStored := map[string]model.ClientRecord{
					"sub-single@x": {Id: 201, Email: "sub-single@x", CreatedAt: ts, SubID: tc.receiverSub, UUID: uid},
				}
				peerA := startBoundDeleteStubPeer(t, peerAStored)
				nodeB := seedOfflineNode(t, "sub-single-b", "guid-sub-single-b")

				c := model.Client{ID: uid, Email: "sub-single@x", SubID: "sub-v1", Enable: true, CreatedAt: ts}
				seedConfirmedRemoteInbound(t, peerA.node.Id, 34401, []model.Client{c})
				var editTarget *model.Inbound
				if tc.detachX {
					editTarget = seedConfirmedRemoteInbound(t, peerA.node.Id, 34402, []model.Client{c})
				} else {
					editTarget = seedConfirmedRemoteInbound(t, nodeB.Id, 34402, []model.Client{c})
				}

				cs := &ClientService{}
				is := &InboundService{}
				edited := c
				edited.SubID = "sub-v2"
				if _, err := cs.UpdateInboundClient(is, &model.Inbound{Id: editTarget.Id, Settings: clientsSettings(t, []model.Client{edited})}, c.Email); err != nil {
					t.Fatalf("UpdateInboundClient: %v", err)
				}
				if tc.detachX {
					if _, err := cs.DetachByEmail(is, editTarget.Id, c.Email); err != nil {
						t.Fatalf("DetachByEmail: %v", err)
					}
				}
				if _, err := cs.DeleteByEmail(is, c.Email, false); err != nil {
					t.Fatalf("DeleteByEmail: %v", err)
				}
				wantPrimary := (&model.ClientRecord{Email: c.Email, CreatedAt: ts, SubID: "sub-v2"}).ClientDeleteIdentity()
				wantFallback := (&model.ClientRecord{Email: c.Email, CreatedAt: ts, SubID: "sub-v1"}).ClientDeleteIdentity()
				requirePendingDeleteIdentities(t, peerA.node.Id, c.Email, wantPrimary, wantFallback)

				if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err != nil {
					t.Fatalf("deliverNodeClientDeletes: %v", err)
				}
				if len(peerAStored) != 0 {
					t.Fatalf("peer A retained client: %v", peerAStored)
				}
				if got := peerA.bindCalls.Load(); got != tc.wantBinds {
					t.Fatalf("bind calls = %d, want %d", got, tc.wantBinds)
				}
			})
		}
	})

	t.Run("conflicting_confirmed_subids_on_same_node_fail_closed", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		nodeA := seedOfflineNode(t, "sub-conflict-a", "guid-sub-conflict-a")
		c1 := model.Client{ID: uuid.NewString(), Email: "sub-conflict@x", SubID: "sub-v1", Enable: true, CreatedAt: ts}
		c2 := c1
		c2.SubID = "sub-v2"
		seedConfirmedRemoteInbound(t, nodeA.Id, 34405, []model.Client{c1})
		seedConfirmedRemoteInbound(t, nodeA.Id, 34406, []model.Client{c2})

		if _, err := (&ClientService{}).DeleteByEmail(&InboundService{}, c1.Email, false); err != nil {
			t.Fatalf("DeleteByEmail: %v", err)
		}
		wantCanonical := (&model.ClientRecord{Email: c1.Email, CreatedAt: ts, SubID: "sub-v2"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, nodeA.Id, c1.Email, wantCanonical, "")
	})

	t.Run("global_offline_subid_edit_before_delete_stays_fail_closed_in_quarantine", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		useTestRuntimeManager(t)

		peerAStored := map[string]model.ClientRecord{
			"sub-offline@x": {Id: 202, Email: "sub-offline@x", CreatedAt: ts, SubID: "sub-old", UUID: "77777777-7777-4777-8777-777777777777"},
		}
		peerA := startBoundDeleteStubPeer(t, peerAStored)
		nodeB := seedOfflineNode(t, "sub-off-b", "guid-sub-off-b")

		c := model.Client{ID: peerAStored["sub-offline@x"].UUID, Email: "sub-offline@x", SubID: "sub-old", Enable: true, CreatedAt: ts}
		seedConfirmedRemoteInbound(t, peerA.node.Id, 34411, []model.Client{c})
		seedConfirmedRemoteInbound(t, nodeB.Id, 34412, []model.Client{c})

		cs := &ClientService{}
		is := &InboundService{}
		rec, err := cs.GetRecordByEmail(nil, c.Email)
		if err != nil {
			t.Fatalf("GetRecordByEmail: %v", err)
		}
		edited := c
		edited.SubID = "sub-new"
		if _, err := cs.Update(is, rec.Id, edited, 0); err != nil {
			t.Fatalf("Update subId while peer A offline: %v", err)
		}
		if _, err := cs.Delete(is, rec.Id, false); err != nil {
			t.Fatalf("Delete before peer A reconnect: %v", err)
		}
		wantNew := (&model.ClientRecord{Email: c.Email, CreatedAt: ts, SubID: "sub-new"}).ClientDeleteIdentity()
		requirePendingDeleteIdentities(t, peerA.node.Id, c.Email, wantNew, "")
		if err := deliverNodeClientDeletes(t.Context(), peerA.node.Id, peerA.remote, nodeMoveFences{}); err == nil {
			t.Fatal("expected receiver_identity_mismatch on offline global subId edit")
		}
		row := requirePendingDeleteIdentities(t, peerA.node.Id, c.Email, wantNew, "")
		if row.RecoveryState != "receiver_identity_mismatch" {
			t.Fatalf("recovery_state = %q, want receiver_identity_mismatch", row.RecoveryState)
		}
		if _, kept := peerAStored[c.Email]; !kept {
			t.Fatal("receiver deleted client despite identity mismatch")
		}
	})
}
