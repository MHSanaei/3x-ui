package service

import (
	"fmt"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestScopedDetachMembershipAndPagination(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("scoped_detach")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}
	inboundSvc := &InboundService{}
	ctx := t.Context()
	clients := make([]model.Client, 125)
	for i := range clients {
		clients[i] = model.Client{Email: fmt.Sprintf("detach-%03d@test", i), ID: fmt.Sprintf("uuid-%d", i), Comment: "client", SubID: fmt.Sprintf("sub-%d", i)}
	}
	clients[123].Comment = "Special_% Name"
	source := mkInbound(t, 24001, model.VLESS, clientsSettings(t, clients))
	other := mkInbound(t, 24002, model.VLESS, clientsSettings(t, clients[:1]))
	if err := svc.SyncInbound(nil, source.Id, clients); err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncInbound(nil, other.Id, clients[:1]); err != nil {
		t.Fatal(err)
	}
	traffic := xray.ClientTraffic{Email: clients[0].Email, InboundId: other.Id, Up: 42, Down: 19, Total: 1000, ExpiryTime: 9999999999999}
	if err := db.Create(&traffic).Error; err != nil {
		t.Fatal(err)
	}

	p := DetachCandidateParams{InboundID: source.Id, Page: 1}
	first, err := svc.ListDetachCandidates(ctx, p, nil)
	if err != nil || len(first.Items) != 100 || first.Total != 125 || first.Attached != 125 {
		t.Fatalf("first page: %+v, error %v", first, err)
	}
	p.Page = 2
	second, err := svc.ListDetachCandidates(ctx, p, nil)
	if err != nil || len(second.Items) != 25 || first.Items[99].ID >= second.Items[0].ID {
		t.Fatalf("second page: %+v, error %v", second, err)
	}
	search, err := svc.ListDetachCandidates(ctx, DetachCandidateParams{InboundID: source.Id, Search: "special_%"}, nil)
	if err != nil || search.Total != 1 || search.Attached != 125 || len(search.Items) != 1 || search.Items[0].Email != clients[123].Email {
		t.Fatalf("literal comment search: %+v, error %v", search, err)
	}
	scope, total, err := svc.FreezeDetachScope(ctx, source.Id)
	if err != nil || total != 125 {
		t.Fatalf("freeze count %d, error %v", total, err)
	}
	excluded := second.Items[0]
	selection := DetachSelection{Mode: "allMatching", ScopeToken: "test-token", ExcludedClientIDs: []int{excluded.ID, excluded.ID}}
	if _, err := NewDetachPlan(other.Id, selection, scope); err == nil {
		t.Fatal("a frozen scope was accepted for another inbound")
	}
	if _, err := NewDetachPlan(source.Id, DetachSelection{Mode: "explicit"}, nil); err == nil {
		t.Fatal("an empty explicit selection was accepted")
	}

	// One old member is removed, one is reattached, and a new one is added.
	if res, _, err := svc.BulkDetach(inboundSvc, []string{clients[1].Email, clients[1].Email}, []int{source.Id}); err != nil ||
		len(res.Detached) != 1 || len(res.Errors) != 0 {
		t.Fatalf("legacy duplicate-email detach = %+v, error %v", res, err)
	}
	if err := db.Model(&model.ClientInbound{}).
		Where("inbound_id = ? AND client_id = ?", source.Id, first.Items[2].ID).
		Update("created_at", first.Items[2].CreatedAt+1).Error; err != nil {
		t.Fatal(err)
	}
	newClient := model.Client{Email: "late@test", ID: "late-id", SubID: "late"}
	if err := db.Delete(&model.ClientRecord{}, first.Items[3].ID).Error; err != nil {
		t.Fatal(err)
	}
	current := append(slices.Clone(clients[:1]), clients[2])
	current = append(current, clients[4:]...)
	current = append(current, newClient)
	if err := db.Model(source).Update("settings", clientsSettings(t, current)).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncInbound(nil, source.Id, current); err != nil {
		t.Fatal(err)
	}
	late, err := svc.ListDetachCandidates(ctx, DetachCandidateParams{InboundID: source.Id, Search: "late@test"}, scope)
	if err != nil || len(late.Items) != 1 || late.Items[0].InScope {
		t.Fatalf("late attachment shown as selected: %+v, error %v", late, err)
	}
	plan, err := NewDetachPlan(source.Id, selection, scope)
	if err != nil {
		t.Fatal(err)
	}
	var processed int
	result, _, err := svc.ApplyDetachPlan(ctx, plan, func(n int) { processed = n })
	if err != nil || result.Detached != 121 || result.Skipped != 3 || result.Errors != 0 || processed != 124 {
		t.Fatalf("scoped apply: %+v, processed %d, error %v", result, processed, err)
	}
	remaining, err := svc.ListForInbound(nil, source.Id)
	want := []string{excluded.Email, clients[2].Email, newClient.Email}
	slices.Sort(want)
	if err != nil || !slices.Equal(sortedEmails(remaining), want) {
		t.Fatalf("source memberships = %v, want %v, err %v", sortedEmails(remaining), want, err)
	}
	stored, err := inboundSvc.GetInbound(source.Id)
	if err != nil {
		t.Fatal(err)
	}
	settingsClients, err := inboundSvc.GetClients(stored)
	if err != nil || !slices.Equal(sortedEmails(settingsClients), want) {
		t.Fatalf("source settings clients = %v, want %v, err %v", sortedEmails(settingsClients), want, err)
	}
	otherClients, err := svc.ListForInbound(nil, other.Id)
	if err != nil || len(otherClients) != 1 || otherClients[0].Email != clients[0].Email {
		t.Fatalf("other inbound changed: %+v, error %v", otherClients, err)
	}
	if _, err := svc.GetRecordByEmail(nil, clients[0].Email); err != nil {
		t.Fatal(err)
	}
	var gotTraffic xray.ClientTraffic
	if err := db.First(&gotTraffic, traffic.Id).Error; err != nil || gotTraffic.Up != traffic.Up ||
		gotTraffic.Down != traffic.Down || gotTraffic.Total != traffic.Total || gotTraffic.ExpiryTime != traffic.ExpiryTime {
		t.Fatalf("traffic changed: %+v, error %v", gotTraffic, err)
	}
}

func TestScopedDetachQueuesOfflineNodeAndRollsBackInvalidSettings(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("scoped_detach_node")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	db := database.GetDB()
	svc := &ClientService{}
	client := model.Client{Email: "node-detach@test", ID: "client-id", SubID: "sub"}
	source := mkInbound(t, 24003, model.VLESS, clientsSettings(t, []model.Client{client}))
	node := model.Node{Name: "detached-offline-node", Status: "offline"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(source).Update("node_id", node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.SyncInbound(nil, source.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	record, err := svc.GetRecordByEmail(nil, client.Email)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := NewDetachPlan(source.Id, DetachSelection{Mode: "explicit", ClientIDs: []int{record.Id, record.Id}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	validSettings := source.Settings
	if err := db.Model(source).Update("settings", "{}").Error; err != nil {
		t.Fatal(err)
	}
	failed, _, err := svc.ApplyDetachPlan(t.Context(), plan, nil)
	if err == nil || failed.Detached != 0 || failed.Errors != 1 {
		t.Fatalf("malformed settings should fail atomically: %+v, error %v", failed, err)
	}
	if err := db.Model(source).Update("settings", validSettings).Error; err != nil {
		t.Fatal(err)
	}
	res, restart, err := svc.ApplyDetachPlan(t.Context(), plan, nil)
	if err != nil || res.Detached != 1 || !res.NodePending || restart {
		t.Fatalf("offline detach result: %+v, restart=%v, error %v", res, restart, err)
	}
	if err := db.First(&node, node.Id).Error; err != nil || !node.ConfigDirty {
		t.Fatalf("node was not queued for reconciliation: %+v, error %v", node, err)
	}
	retry, _, err := svc.ApplyDetachPlan(t.Context(), plan, nil)
	if err != nil || retry.Detached != 0 || retry.Skipped != 1 {
		t.Fatalf("retry = %+v, error %v", retry, err)
	}
}
