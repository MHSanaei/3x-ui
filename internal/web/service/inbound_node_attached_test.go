package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeAttachedEmailSubsetScopesCandidates(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "node-scope.db"))
	nodeOne, nodeTwo := 1, 2
	inbounds := []model.Inbound{
		{UserId: 1, Tag: "one", Port: 10001, Protocol: model.VLESS, Enable: true, NodeID: &nodeOne},
		{UserId: 1, Tag: "disabled", Port: 10002, Protocol: model.VLESS, Enable: false, NodeID: &nodeOne},
		{UserId: 1, Tag: "two", Port: 10003, Protocol: model.VLESS, Enable: true, NodeID: &nodeTwo},
		{UserId: 1, Tag: "local", Port: 10004, Protocol: model.VLESS, Enable: true},
	}
	if err := db.Create(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	type membership struct {
		email   string
		inbound []int
	}
	members := []membership{
		{"a-shared@x", []int{0, 1, 2}},
		{"z-disabled@x", []int{1}},
		{"node-two@x", []int{2}},
		{"local@x", []int{3}},
		{"not-requested@x", []int{0}},
		{"detached@x", nil},
		{"Üser@x ", []int{0}},
		{"", []int{1}},
		{"replacement-�@x", []int{1}},
	}
	if db.Name() == database.DialectSQLite {
		members = append(members, membership{"legacy\x00@x", []int{0}}, membership{"legacy-\xff@x", []int{1}})
	}
	for _, m := range members {
		client := model.ClientRecord{Email: m.email, Enable: true}
		if err := db.Create(&client).Error; err != nil {
			t.Fatal(err)
		}
		for _, i := range m.inbound {
			if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbounds[i].Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	trace := &linkScopeTrace{Interface: logger.Discard}
	traced := db.Session(&gorm.Session{Logger: trace})
	for _, empty := range [][]string{nil, {}} {
		got, err := nodeAttachedEmailSubset(traced, nodeOne, empty)
		if err != nil || len(got) != 0 || len(trace.sql) != 0 {
			t.Fatalf("empty reports: result=%v queries=%d err=%v", got, len(trace.sql), err)
		}
	}

	if db.Name() == database.DialectPostgres {
		got, err := nodeAttachedEmailSubset(traced, nodeOne, []string{"no\x00text", "no-\xff-utf8"})
		if err != nil || len(got) != 0 || len(trace.sql) != 0 {
			t.Fatalf("unrepresentable candidates: result=%v queries=%d err=%v", got, len(trace.sql), err)
		}
	}

	candidates := []string{
		"a-shared@x", "z-disabled@x", "Üser@x ", "", "a-shared@x", "local@x",
		"node-two@x", "detached@x", "phantom\x00@x", "replacement-\xff@x", "üser@x ", "Üser@x",
	}
	want := map[string]struct{}{"a-shared@x": {}, "z-disabled@x": {}, "Üser@x ": {}, "": {}}
	if db.Name() == database.DialectSQLite {
		candidates = append(candidates, "legacy\x00@x", "legacy-\xff@x")
		want["legacy\x00@x"] = struct{}{}
		want["legacy-\xff@x"] = struct{}{}
	}
	for i := range 2*sqlInChunk + 5 {
		candidates = append(candidates, fmt.Sprintf("filler-%04d@x", i))
	}
	got, err := nodeAttachedEmailSubset(traced, nodeOne, candidates)
	if err != nil || !maps.Equal(got, want) || len(trace.sql) != 1 || trace.rows != int64(len(want)) {
		t.Fatalf("subset = %q, want %q, queries=%d rows=%d err=%v", got, want, len(trace.sql), trace.rows, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if result, err := nodeAttachedEmailSubset(db.WithContext(ctx), nodeOne, candidates); result != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("failed query: result=%v err=%v", result, err)
	}

	broken := db.Where("missing_report_scope_column = ?", 1)
	if result, err := nodeAttachedEmailSubset(broken, nodeOne, candidates); result != nil || err == nil {
		t.Fatalf("database rejected the query: result=%v err=%v", result, err)
	}

	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Model(&model.Inbound{}).Where("id = ?", inbounds[1].Id).Update("node_id", nodeTwo).Error; err != nil {
		t.Fatal(err)
	}
	if db.Name() == database.DialectPostgres {
		got, err = nodeAttachedEmailSubset(db, nodeOne, candidates)
		if err != nil || !maps.Equal(got, want) {
			t.Fatalf("uncommitted move changed scope: %q %v", got, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	delete(want, "z-disabled@x")
	delete(want, "")
	delete(want, "legacy-\xff@x")
	got, err = nodeAttachedEmailSubset(db, nodeOne, candidates)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("after move: subset=%q want=%q err=%v", got, want, err)
	}
}

func TestLegacyNodeReportsKeepValidAttachedEmails(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "legacy-report.db"))
	useOnlineTestProcess(t)
	svc := &InboundService{}
	node := &model.Node{Name: "legacy-report", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online", Guid: "report-guid"}
	seedNodeRow(t, db, node)
	const email = "attached@x"
	const phantom = "attached@x\x00"
	createNodeInboundWithClient(t, db, node.Id, "keep", 41401, email)
	report := func() *runtime.TrafficSnapshot {
		return snapshotWithClients(t, "keep", `{"clients":[{"email":"attached@x","enable":true}]}`,
			xray.ClientTraffic{Email: email, Enable: true})
	}
	if _, err := svc.setRemoteTrafficLocked(node.Id, report(), false, false); err != nil {
		t.Fatal(err)
	}
	snap := report()
	snap.OnlineEmails = []string{email, phantom, email}
	if _, err := svc.setRemoteTrafficLocked(node.Id, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if got := svc.GetOnlineClientsByGuid()[node.Guid]; !slices.Equal(got, []string{email}) {
		t.Fatalf("valid online report was lost: %q", got)
	}
	if got := svc.GetNodeOnlineTotals()[node.Id]; got != 2 {
		t.Fatalf("raw reported own total=%d, want 2", got)
	}

	snap = report()
	snap.OnlineTree = map[string][]string{node.Guid: {}}
	if _, err := svc.setRemoteTrafficLocked(node.Id, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if got := svc.GetOnlineClientsByGuid()[node.Guid]; got == nil || len(got) != 0 {
		t.Fatalf("explicit empty online report was lost: %v", got)
	}
	if _, err := svc.setRemoteTrafficLocked(node.Id, report(), false, false); err != nil {
		t.Fatal(err)
	}
	if _, exists := svc.GetOnlineClientsByGuid()[node.Guid]; exists {
		t.Fatal("missing report was published as known empty")
	}

	clone := &model.Node{Name: "clone", Address: "127.0.0.2", Port: 2096, Guid: node.Guid}
	seedNodeRow(t, db, clone)
	const descendant = "descendant-guid"
	if err := db.Model(&model.Inbound{}).Where("node_id = ?", node.Id).Update("origin_node_guid", descendant).Error; err != nil {
		t.Fatal(err)
	}
	trace := &linkScopeTrace{Interface: logger.Discard}
	traced := db.Session(&gorm.Session{Logger: trace})
	now := time.Now().Unix()
	entries := []model.ClientIpEntry{{IP: "198.51.100.1", Timestamp: now}}
	foreign := map[string]map[string][]model.ClientIpEntry{synthNodeGuid(clone.Id): {email: entries}}
	if scoped, err := scopeNodeClientIps(traced, node, foreign); err != nil || len(scoped) != 0 {
		t.Fatalf("foreign scope = %v, %v", scoped, err)
	}
	for _, query := range trace.sql {
		if strings.Contains(query, "client_inbounds") {
			t.Fatalf("an entirely disallowed GUID still queried memberships: %s", query)
		}
	}
	foreign[node.Guid] = map[string][]model.ClientIpEntry{email: entries, phantom: entries}
	foreign[descendant] = map[string][]model.ClientIpEntry{email: entries, phantom: entries}
	if err := svc.MergePolledClientIpsByGuid(t.Context(), node, foreign); err != nil {
		t.Fatal(err)
	}
	var rows []model.NodeClientIp
	if err := db.Where("email = ?", email).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var guids []string
	for _, row := range rows {
		guids = append(guids, row.NodeGuid)
	}
	wantGuids := []string{synthNodeGuid(node.Id), descendant}
	slices.Sort(guids)
	slices.Sort(wantGuids)
	if !slices.Equal(guids, wantGuids) {
		t.Fatalf("stored GUIDs = %v, want %v", guids, wantGuids)
	}
}
