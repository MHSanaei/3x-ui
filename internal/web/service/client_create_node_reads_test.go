package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestGroupedCreateRechecksOwnershipAndMoveFenceAfterPreparation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		move   func(*gorm.DB, *model.Inbound, *model.Node) error
		fenced bool
	}{
		{"reserved", func(db *gorm.DB, target *model.Inbound, node *model.Node) error {
			return db.Create(&model.InboundMoveJob{
				OperationID: "reserve-during-create", InboundID: target.Id,
				ActiveInboundID: &target.Id, SourceNodeID: node.Id, Phase: "reserved",
			}).Error
		}, true},
		{"moved to local", func(db *gorm.DB, target *model.Inbound, _ *model.Node) error {
			return db.Model(target).Update("node_id", nil).Error
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, node, inbounds, _ := setupGroupedCreatePeer(t)
			spy := &recordingBatchRuntime{}
			runtime.GetManager().SetLocalRuntimeOverride(spy)
			db := database.GetDB()
			target, sibling := inbounds[0], inbounds[1]
			const hook = "test:move-after-create-preparation"
			var once sync.Once
			query := db.Callback().Query()
			if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
				ib, ok := tx.Statement.Dest.(*model.Inbound)
				if !ok || tx.Error != nil || ib.Id != target.Id || ib.Settings != "" {
					return
				}
				once.Do(func() { _ = tx.AddError(tc.move(db, target, node)) })
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = query.Remove(hook) })
			client := groupedRecoveryClient("move-during-create@x")
			restart, err := (&ClientService{}).CreateWithContext(t.Context(), &InboundService{}, &ClientCreatePayload{
				Client: client, InboundIds: []int{target.Id, sibling.Id},
			})
			if restart || (tc.fenced && !errors.Is(err, inboundmove.ErrReserved)) || (!tc.fenced && err != nil) {
				t.Fatalf("create returned restart=%t, err=%v (fenced=%t)", restart, err, tc.fenced)
			}
			targetCommitted := settingsHoldUUID(t, &InboundService{}, target.Id, client.ID)
			if targetCommitted == tc.fenced || !settingsHoldUUID(t, &InboundService{}, sibling.Id, client.ID) {
				t.Fatal("unexpected desired state after the ownership transition")
			}
			if tc.fenced && len(spy.addedEmails) != 0 || !tc.fenced && !slices.Equal(spy.addedEmails, []string{client.Email}) {
				t.Fatalf("unexpected local runtime additions: %v", spy.addedEmails)
			}
			peer.mu.Lock()
			defer peer.mu.Unlock()
			if len(peer.adds) != 1 || !slices.Equal(peer.adds[0].InboundIds, []int{102}) {
				t.Fatalf("receiver got %d calls or the wrong inbound roster", len(peer.adds))
			}
		})
	}
}

func TestMixedCreateUsesIdentityCommittedDuringPreparation(t *testing.T) {
	setupClientNodeOrderDB(t)
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(&recordingBatchRuntime{})
	db := database.GetDB()
	peer := newFakeNodeHTTP(t)
	remote := realNodeInbound(t, peer, 41009, nil)
	local := mkInbound(t, 41008, model.VLESS, `{"clients":[]}`)
	prior := mkInbound(t, 41007, model.VLESS, `{"clients":[]}`)
	winner := groupedRecoveryClient("Canonical@x")
	winner.CreatedAt = 1700000000000
	winner.Password, winner.Auth, winner.Secret = "canonical-password", "canonical-auth", "canonical-secret"
	request := model.Client{Email: "canonical@x", SubID: winner.SubID, Enable: true}
	svc, inbounds := &ClientService{}, &InboundService{}

	const hook = "test:commit-identity-after-mixed-create-lookup"
	query := db.Callback().Query()
	var once sync.Once
	if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		ib, ok := tx.Statement.Dest.(*model.Inbound)
		if ok && tx.Error == nil && ib.Id == remote.Id && ib.Settings == "" {
			once.Do(func() {
				_, err := svc.Create(inbounds, &ClientCreatePayload{Client: winner, InboundIds: []int{prior.Id}})
				_ = tx.AddError(err)
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })

	if _, err := svc.CreateWithContext(t.Context(), inbounds, &ClientCreatePayload{
		Client: request, InboundIds: []int{local.Id, remote.Id},
	}); err != nil {
		t.Fatal(err)
	}
	assertIdentity := func(where string, got *model.ClientRecord) {
		t.Helper()
		if got.Email != winner.Email || got.CreatedAt != winner.CreatedAt || got.UUID != winner.ID || got.Password != winner.Password ||
			got.Auth != winner.Auth || got.Secret != winner.Secret {
			t.Errorf("%s did not retain the committed canonical identity: got createdAt=%d want=%d", where, got.CreatedAt, winner.CreatedAt)
		}
	}
	record := lookupClientRecord(t, winner.Email)
	assertIdentity("client record", &record)
	for _, id := range []int{prior.Id, local.Id, remote.Id} {
		got, ok := settingsClient(t, id, winner.Email)
		if !ok {
			t.Fatalf("client missing on inbound %d", id)
		}
		assertIdentity(fmt.Sprintf("inbound %d", id), got.ToRecord())
	}
	peer.mu.Lock()
	defer peer.mu.Unlock()
	if len(peer.clientAdds) != 1 {
		t.Fatalf("got %d AddClient calls, want one", len(peer.clientAdds))
	}
	assertIdentity("remote delivery", peer.clientAdds[0].Client.ToRecord())
}

func TestSlimCreateUsesLockedFlowForGroupedDelivery(t *testing.T) {
	peer, _, inbounds, _ := setupGroupedCreatePeer(t)
	db := database.GetDB()
	first, second := inbounds[0], inbounds[1]
	const tls = `{"network":"tcp","security":"tls"}`
	const reality = `{"network":"tcp","security":"reality"}`
	if err := db.Model(first).Update("stream_settings", tls).Error; err != nil {
		t.Fatal(err)
	}
	third := nodeInbound(t, *first.NodeID, 46203, nil)
	peer.tags[third.Tag] = 103
	peer.settings[103] = third.Settings
	if err := db.Model(third).Update("settings", `{"clients":[],"decryption":"mlkem768x25519plus.native.0rtt.test"}`).Error; err != nil {
		t.Fatal(err)
	}
	var disableFirst, enableSecond sync.Once
	const hook = "test:flow-changes-after-create-preparation-read"
	query := db.Callback().Query()
	if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		ib, ok := tx.Statement.Dest.(*model.Inbound)
		if !ok || tx.Error != nil {
			return
		}
		switch ib.Id {
		case first.Id:
			disableFirst.Do(func() { _ = tx.AddError(db.Model(first).Update("disable_flow", true).Error) })
		case second.Id:
			enableSecond.Do(func() { _ = tx.AddError(db.Model(second).Update("stream_settings", reality).Error) })
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })

	const flow = "xtls-rprx-vision"
	client := groupedRecoveryClient("locked-flow@x")
	client.Flow = flow
	if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{
		Client: client, InboundIds: []int{first.Id, second.Id, third.Id},
	}); err != nil {
		t.Fatal(err)
	}
	peer.mu.Lock()
	calls := slices.Clone(peer.adds)
	peer.mu.Unlock()
	slices.SortFunc(calls, func(a, b ClientCreatePayload) int { return a.InboundIds[0] - b.InboundIds[0] })
	if len(calls) != 2 || !slices.Equal(calls[0].InboundIds, []int{101}) || calls[0].Client.Flow != "" ||
		!slices.Equal(calls[1].InboundIds, []int{102, 103}) || calls[1].Client.Flow != flow {
		t.Fatalf("peer received %+v, want no flow on 101 and Vision on 102/103", calls)
	}
	for _, ib := range []*model.Inbound{first, second, third} {
		want := flow
		if ib.Id == first.Id {
			want = ""
		}
		if c, ok := settingsClient(t, ib.Id, client.Email); !ok || c.Flow != want {
			t.Fatalf("stored flow for inbound %d = %q, want %q", ib.Id, c.Flow, want)
		}
	}
}

func TestSlimCreateHealthyTargetsProgressWithBlockedPeer(t *testing.T) {
	slow, node, slowTargets, _ := setupGroupedCreatePeer(t)
	healthy := newFakeNodeHTTP(t)
	firstHealthy := realNodeInbound(t, healthy, 46321, nil)
	secondHealthy := nodeInbound(t, *firstHealthy.NodeID, 46322, nil)
	healthy.tags[secondHealthy.Tag] = 122
	for i := range 2 {
		ib := nodeInbound(t, node.Id, 46331+i, nil)
		slow.tags[ib.Tag] = 131 + i
		slow.settings[131+i] = ib.Settings
		slowTargets = append(slowTargets, ib)
	}
	var ids []int
	var locks []*inboundMutationLock
	for _, ib := range slowTargets {
		ids = append(ids, ib.Id)
		locks = append(locks, lockInbound(ib.Id))
	}
	releaseLocks := sync.OnceFunc(func() {
		for _, lock := range locks {
			lock.Unlock()
		}
	})
	ids = append(ids, firstHealthy.Id, secondHealthy.Id)
	healthySent := make(chan struct{})
	releaseRPC := sync.OnceFunc(func() { close(healthySent) })
	slow.respond = func(w http.ResponseWriter, r *http.Request, payload ClientCreatePayload, apply func(int)) {
		select {
		case <-healthySent:
		case <-r.Context().Done():
			return
		}
		apply(len(payload.InboundIds))
		_, _ = w.Write([]byte(`{"success":true}`))
	}
	db := database.GetDB()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	svc := (&ClientService{}).TrackNodeApplies()
	var createErr error
	t.Cleanup(func() { releaseLocks(); releaseRPC(); cancel(); <-done })
	go func() {
		defer close(done)
		_, createErr = svc.CreateWithContext(ctx, &InboundService{}, &ClientCreatePayload{
			Client: groupedRecoveryClient("healthy-node@x"), InboundIds: ids,
		})
	}()
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var linked int64
		err := db.Table("client_inbounds").Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("clients.email = ? AND inbound_id IN ?", "healthy-node@x", []int{firstHealthy.Id, secondHealthy.Id}).
			Count(&linked).Error
		if err != nil {
			t.Fatal(err)
		}
		if linked == 2 {
			break
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("healthy node committed %d of 2 memberships while the other lane was parked", linked)
		}
	}
	if err := submitTrafficWrite(func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	releaseLocks()
	select {
	case call := <-healthy.clientAddEvents:
		if !slices.Equal(call.InboundIds, []int{121, 122}) {
			t.Fatalf("healthy peer received IDs %v, want 121 and 122 together", call.InboundIds)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("healthy peer waited for the slow peer's RPC")
	}
	releaseRPC()
	select {
	case <-done:
		if createErr != nil {
			t.Fatal(createErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("create did not return")
	}
	result := svc.NodeApplyResponse()
	want := []ClientNodeApplyOutcome{{NodeID: node.Id, Status: "applied"}, {NodeID: *firstHealthy.NodeID, Status: "applied"}}
	if result == nil || result.NodePending || !slices.Equal(result.NodeResults, want) {
		t.Fatalf("node outcomes = %+v, want %v", result, want)
	}
}

func TestSlimCreateProjectionPreservesNodeIDAndProtocolSettings(t *testing.T) {
	setupClientNodeOrderDB(t)
	fake := newFakeNodeHTTP(t)
	remote := realNodeInbound(t, fake, 46341, nil)
	local := seedInboundSettingsReadTest(t, 46342, model.VLESS, `{"clients":[]}`)
	mtproto := seedInboundSettingsReadTest(t, 46343, model.MTProto, `{"clients":[],"fakeTlsDomain":"front.example.test"}`)
	for _, tc := range []struct {
		inbound  *model.Inbound
		generate bool
		settings string
	}{
		{inbound: remote},
		{inbound: local},
		{inbound: mtproto, generate: true, settings: mtproto.Settings},
		{inbound: mtproto},
	} {
		got, err := getInboundForClientPreparation(tc.inbound.Id, tc.generate)
		if err != nil {
			t.Fatal(err)
		}
		var nodeID, wantNodeID int
		if got.NodeID != nil {
			nodeID = *got.NodeID
		}
		if tc.inbound.NodeID != nil {
			wantNodeID = *tc.inbound.NodeID
		}
		if got.Id != tc.inbound.Id || nodeID != wantNodeID || got.Protocol != tc.inbound.Protocol ||
			got.Enable != tc.inbound.Enable || got.Listen != tc.inbound.Listen || got.Settings != tc.settings {
			t.Fatalf("projection id=%d node=%d protocol=%s settings bytes=%d, want id=%d node=%d protocol=%s settings bytes=%d",
				got.Id, nodeID, got.Protocol, len(got.Settings), tc.inbound.Id, wantNodeID, tc.inbound.Protocol, len(tc.settings))
		}
	}
	secret := model.GenerateFakeTLSSecret("supplied.example.test")
	const email = "preserve-supplied-secret@x"
	if _, err := (&ClientService{}).CreateOne(&InboundService{}, mtproto.Id, model.Client{Email: email, Secret: secret}); err != nil {
		t.Fatal(err)
	}
	if c, ok := settingsClient(t, mtproto.Id, email); !ok || c.Secret != secret {
		t.Fatal("create regenerated the supplied MTProto secret")
	}
}

func TestSlimAttachUsesLockedFlowAndPreservesRawAdd(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	inboundSvc, svc := &InboundService{}, &ClientService{}
	client := groupedRecoveryClient("attach-flow@x")
	client.Flow = "xtls-rprx-vision"
	source := seedInboundSettingsReadTest(t, 46351, model.VLESS, clientsSettings(t, []model.Client{client}))
	if err := svc.SyncInbound(nil, source.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	target := seedInboundSettingsReadTest(t, 46352, model.VLESS, `{"clients":[]}`)
	if err := db.Model(target).Update("stream_settings", `{"network":"tcp","security":"tls"}`).Error; err != nil {
		t.Fatal(err)
	}
	query := db.Callback().Query()
	const hook = "test:disable-flow-after-attach-preparation-read"
	var disable sync.Once
	if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Error != nil || tx.Statement.Table != "inbounds" {
			return
		}
		if ib, ok := tx.Statement.Dest.(*model.Inbound); ok && ib.Id != target.Id {
			return
		}
		disable.Do(func() { _ = tx.AddError(db.Model(target).Update("disable_flow", true).Error) })
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })
	if _, err := svc.AttachByEmail(inboundSvc, client.Email, []int{target.Id}); err != nil {
		t.Fatal(err)
	}
	if c, ok := settingsClient(t, target.Id, client.Email); !ok || c.Flow != "" {
		t.Fatalf("attach retained stale flow %q", c.Flow)
	}
	client.Email, client.SubID, client.ID = "legacy-add@x", "legacy-add", "aaaaaaaa-1111-2222-3333-555555555555"
	if _, err := svc.AddInboundClient(inboundSvc, &model.Inbound{
		Id: target.Id, Settings: clientsSettings(t, []model.Client{client}),
	}); err != nil {
		t.Fatal(err)
	}
	if c, ok := settingsClient(t, target.Id, client.Email); !ok || c.Flow != client.Flow {
		t.Fatalf("raw AddInboundClient changed its caller-owned flow to %q", c.Flow)
	}
}

func TestSlimUpdateRebasesConcurrentSettings(t *testing.T) {
	setupClientNodeOrderDB(t)
	ib := seedRenewableNeighbour(t, 46361, nil)
	record := lookupClientRecord(t, "x@stale")
	current := record.ToClient()
	current.Comment = "updated alongside renewal"
	reads := trackInboundSettingsReads(t)
	var editErr error
	commitTickBetweenReadAndWrite(t, renewYTick(ib.Id), func() {
		_, editErr = (&ClientService{}).Update(&InboundService{}, record.Id, *current, 0)
	})
	if editErr != nil {
		t.Fatal(editErr)
	}
	if len(reads.sizes) != 2 || reads.sizes[0] == 0 || reads.sizes[1] == 0 {
		t.Fatalf("update settings reads = %v, want renewal read plus single transactional read", reads.sizes)
	}
	requireNeighbourRenewed(t, ib.Id)
	if saved, ok := settingsClient(t, ib.Id, current.Email); !ok || saved.Comment != current.Comment {
		t.Fatalf("update lost the edited comment: %+v", saved)
	}
}
