package service

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Cover the negotiated serving, decoding and durable merge path together. The
// same client is attached twice on the source and also has a sibling home.
func TestServingSnapshotNegotiatedLifecycleAccounting(t *testing.T) {
	for _, useProtobuf := range []bool{false, true} {
		name := "json"
		if useProtobuf {
			name = "protobuf"
		}
		t.Run(name, func(t *testing.T) {
			runServingSnapshotNegotiatedLifecycleAccounting(t, useProtobuf)
		})
	}
}

func runServingSnapshotNegotiatedLifecycleAccounting(t *testing.T, useProtobuf bool) {
	const nodeID, siblingID, email, guid = 1, 2, "alias-client", "node-guid"
	// The client is also hosted elsewhere, so the quota this node reports must not replace the panel's.
	const panelQuota, nodeQuota = int64(1000), int64(1050)
	expiry := time.Now().Add(24 * time.Hour).UnixMilli()
	renewedExpiry := expiry + int64((30*24*time.Hour)/time.Millisecond)
	client := model.Client{Email: email, ID: "11111111-1111-4111-8111-111111111111", SubID: "master-sub", Enable: true, TotalGB: panelQuota, ExpiryTime: expiry, Reset: 30}
	settings := clientsSettings(t, []model.Client{client})

	source := openSnapshotTestReader(t, initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "slave.db")))
	sourceClient := client.ToRecord()
	if err := source.Create(sourceClient).Error; err != nil {
		t.Fatal(err)
	}
	inbounds := []model.Inbound{
		{UserId: 1, Tag: "already-deployed", Enable: true, Port: 8443, Protocol: model.VLESS, Settings: settings, TrafficResetDay: 1, StreamSettings: `{ "network": "tcp", "opaque": 9007199254740993 }`, Sniffing: `{ "enabled": false }`},
		{UserId: 1, Tag: "second-deployed", Enable: true, Port: 8444, Protocol: model.VLESS, Settings: settings, TrafficResetDay: 1},
	}
	if err := source.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	for _, ib := range inbounds {
		if err := source.Create(&model.ClientInbound{ClientId: sourceClient.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatal(err)
		}
	}
	stats := xray.ClientTraffic{Email: email, InboundId: inbounds[0].Id, Enable: true, Total: panelQuota, ExpiryTime: expiry, Reset: 30, Up: 100, Down: 40}
	if err := source.Create(&stats).Error; err != nil {
		t.Fatal(err)
	}

	db, svc, _, home := sharedHomedSnapshotFixture(t, true)
	second := inbounds[1]
	second.Id, second.NodeID, second.OriginNodeGuid = 0, new(nodeID), guid
	if err := db.Create(&second).Error; err != nil {
		t.Fatal(err)
	}
	var masterClient model.ClientRecord
	if err := db.Where("email = ?", email).First(&masterClient).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: masterClient.Id, InboundId: second.Id}).Error; err != nil {
		t.Fatal(err)
	}
	sibling := model.NodeClientTraffic{NodeId: siblingID, Email: email, Up: 31, Down: 47}
	if err := db.Create(&sibling).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Updates(map[string]any{
		"up": sibling.Up, "down": sibling.Down, "expiry_time": expiry, "reset": 30,
	}).Error; err != nil {
		t.Fatal(err)
	}

	var protoSnapshots atomic.Int32
	var offerProtobuf atomic.Bool
	offerProtobuf.Store(useProtobuf)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		caps := wirecodec.CapTrafficSnapshot
		if offerProtobuf.Load() {
			caps += "," + wirecodec.CapProtobuf
		}
		w.Header().Set(wirecodec.CapsHeader, caps)
		var payload any
		var pbEnv *nodepb.Envelope
		switch req.URL.Path {
		case "/panel/api/inbounds/catalog":
			opts := []runtime.RemoteInboundOption{}
			payload = opts
			if offerProtobuf.Load() && wirecodec.AcceptsProtobuf(req.Header.Get("Accept")) {
				pbEnv = &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_InboundCatalog{InboundCatalog: runtime.RemoteInboundOptionsToProto(opts)},
				}
			}
		case "/panel/api/inbounds/trafficSnapshot":
			params := req.URL.Query()
			snap, err := nodeTrafficSnapshot(source.WithContext(req.Context()), 1, params.Get("revision"), guid, nodeSnapshotOptions{
				knownStructureRevision: params.Get("structureRevision"), omitLastOnline: true,
			})
			if err != nil {
				t.Errorf("serve snapshot: %v", err)
				http.Error(w, "snapshot failed", http.StatusInternalServerError)
				return
			}
			payload = snap
			if offerProtobuf.Load() && wirecodec.AcceptsProtobuf(req.Header.Get("Accept")) {
				protoSnapshots.Add(1)
				pbEnv = &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: runtime.TrafficSnapshotToProto(snap)},
				}
			}
		default:
			http.NotFound(w, req)
			return
		}
		if pbEnv != nil {
			wire, err := proto.Marshal(pbEnv)
			if err != nil {
				t.Errorf("marshal protobuf snapshot: %v", err)
				return
			}
			w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
			_, _ = w.Write(wire)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": payload}); err != nil {
			t.Errorf("encode snapshot: %v", err)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		if useProtobuf && protoSnapshots.Load() == 0 {
			t.Error("expected negotiated Protobuf traffic snapshots to be served")
		}
	})
	addr := server.Listener.Addr().(*net.TCPAddr)
	remoteNode := &model.Node{
		Id: nodeID, Scheme: "http", Address: addr.IP.String(), Port: addr.Port,
		BasePath: "/", ApiToken: "token", AllowPrivateAddress: true,
	}
	remote := runtime.NewRemote(remoteNode, nil)
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	fetch := func(kind string) *runtime.TrafficSnapshot {
		t.Helper()
		ctx, diag := snapshotdiag.New(t.Context())
		snap, err := remote.FetchTrafficSnapshot(ctx)
		if err != nil || diag.Response != kind {
			t.Fatalf("snapshot response=%s err=%v, want %s", diag.Response, err, kind)
		}
		for _, ib := range snap.Inbounds {
			if len(ib.ClientStats) != 1 || ib.ClientStats[0].Email != email {
				t.Fatalf("shared traffic missing on %s: %+v", ib.Tag, ib.ClientStats)
			}
		}
		if len(snap.Inbounds) != 2 {
			t.Fatalf("got %d inbounds, want 2", len(snap.Inbounds))
		}
		return snap
	}
	merge := func(snap *runtime.TrafficSnapshot) {
		t.Helper()
		if _, err := svc.SetRemoteTraffic(nodeID, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	// Set while the node's settings lag behind a renewal its counters show.
	renewalPending := false
	assertAccounting := func(want xray.ClientTraffic, baseUp, baseDown int64) {
		t.Helper()
		got := readTraffic(t, db, email)
		if got.Up != want.Up || got.Down != want.Down || got.Enable != want.Enable || got.Total != want.Total ||
			got.ExpiryTime != want.ExpiryTime || got.Reset != 30 || got.ResetCount != want.ResetCount || got.InboundId != home {
			t.Fatalf("traffic=%+v, want up/down=%d/%d enable=%t quota=%d expiry=%d reset count=%d home=%d",
				got, want.Up, want.Down, want.Enable, want.Total, want.ExpiryTime, want.ResetCount, home)
		}
		var bases []model.NodeClientTraffic
		if err := db.Where("email = ?", email).Order("node_id").Find(&bases).Error; err != nil {
			t.Fatal(err)
		}
		if len(bases) != 2 || bases[0].NodeId != nodeID || bases[0].Up != baseUp || bases[0].Down != baseDown ||
			bases[0].DippedWhileFrozen != renewalPending || bases[1] != sibling {
			t.Fatalf("baselines=%+v, want node 1=%d/%d, a pending renewal %t and unchanged sibling", bases, baseUp, baseDown, renewalPending)
		}
	}

	// The real producer sends one row for the shared email and the master
	// applies that node's cumulative usage once across both inbounds.
	first := fetch("full")

	// Force another full fetch after switching codecs. The unchanged peer config
	// must compare equal at the same boundary used to decide configuration writes.
	originalRemote := remote
	offerProtobuf.Store(!useProtobuf)
	remote = runtime.NewRemote(remoteNode, nil)
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	switched := fetch("full")
	for i, inbound := range first.Inbounds {
		if inbound.Tag != switched.Inbounds[i].Tag || inbound.Settings != switched.Inbounds[i].Settings ||
			adoptedWireConfigChanged(inbound, switched.Inbounds[i]) {
			t.Fatalf("codec switch appeared to change inbound %q configuration", inbound.Tag)
		}
	}
	remote = originalRemote
	offerProtobuf.Store(useProtobuf)
	// The merge can lift lifecycle data into the in-memory settings, so compare
	// the two wire models before giving either one to the merge path.
	before := xray.ClientTraffic{Up: 131, Down: 87, Enable: true, Total: panelQuota, ExpiryTime: expiry}
	merge(first)
	assertAccounting(before, 100, 40)
	merge(switched)
	assertAccounting(before, 100, 40)

	if err := source.Model(&stats).Updates(map[string]any{"up": 1100, "down": 80, "total": nodeQuota, "enable": false}).Error; err != nil {
		t.Fatal(err)
	}
	disabled := fetch("counters")
	if disabled.StructuralRevision == first.StructuralRevision {
		t.Fatal("lifecycle-only response reused the old accounting revision")
	}
	injected := errors.New("fail negotiated snapshot baseline write")
	const hook = "test:negotiated-snapshot-baseline"
	callbacks := db.Callback().Create()
	if err := callbacks.After("gorm:create").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "node_client_traffics" {
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	_, mergeErr := svc.SetRemoteTraffic(nodeID, disabled, false, false)
	if err := callbacks.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(mergeErr, injected) {
		t.Fatalf("expected rollback at baseline write, got %v", mergeErr)
	}
	assertAccounting(before, 100, 40)
	for range 2 {
		merge(fetch("counters"))
	}
	afterDisable := xray.ClientTraffic{Up: 1131, Down: 127, Enable: false, Total: panelQuota, ExpiryTime: expiry}
	assertAccounting(afterDisable, 1100, 80)

	// Acknowledge the queued config push so these polls evaluate the serving
	// peer's Settings instead of taking the dirty-node lifecycle fence.
	acknowledgeConfigPush := func() {
		t.Helper()
		nodes := &NodeService{}
		node, err := nodes.GetById(nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if err := nodes.ClearNodeDirty(nodeID, node.ConfigDirtyAt); err != nil {
			t.Fatal(err)
		}
	}
	// The counters alone cannot prove renewal while cached Settings still
	// have the old deadline. A real config change must resend the structure.
	acknowledgeConfigPush()
	if err := source.Model(&stats).Updates(map[string]any{
		"up": 7, "down": 3, "enable": true, "expiry_time": renewedExpiry, "reset_count": 1,
		"counter_epoch": gorm.Expr("counter_epoch + 1"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	merge(fetch("counters"))
	afterDisable.Up, afterDisable.Down, renewalPending = 1138, 130, true
	assertAccounting(afterDisable, 7, 3)
	client.ExpiryTime = renewedExpiry
	if err := source.Model(&model.Inbound{}).Where("user_id = ?", 1).
		Update("settings", clientsSettings(t, []model.Client{client})).Error; err != nil {
		t.Fatal(err)
	}
	acknowledgeConfigPush()
	merge(fetch("full"))
	merge(fetch("counters"))
	renewalPending = false
	assertAccounting(xray.ClientTraffic{Up: 7, Down: 3, Enable: true, Total: panelQuota, ExpiryTime: renewedExpiry, ResetCount: 1}, 7, 3)
}
