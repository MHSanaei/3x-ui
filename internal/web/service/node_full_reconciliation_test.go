package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestNodeFullReconciliationReusesLinkDiff(t *testing.T) {
	isolateNodeReconciliationDB(t)
	db := initTrafficTestDB(t)
	const nodeID = 1
	seedNodeRow(t, db, &model.Node{Id: nodeID, Name: "remote", Address: "192.0.2.1", Port: 2053, Enable: true})
	createNodeInbound(t, db, nodeID, "remote-first", 41001)
	createNodeInbound(t, db, nodeID, "remote-second", 41002)
	var inbounds []model.Inbound
	if err := db.Where("node_id = ?", nodeID).Order("id").Find(&inbounds).Error; err != nil {
		t.Fatal(err)
	}
	keep := model.Client{Email: "keep@example.test", Enable: true, Comment: "remote comment"}
	move := model.Client{Email: "move@example.test", Enable: true}
	before := []model.Client{keep, move}
	for i := range sqlInChunk + 3 {
		before = append(before, model.Client{Email: fmt.Sprintf("drop-%04d@example.test", i), Enable: true})
	}
	clientSvc := &ClientService{}
	if err := clientSvc.SyncInbound(db, inbounds[0].Id, before); err != nil {
		t.Fatal(err)
	}
	if err := clientSvc.SyncInbound(db, inbounds[1].Id, []model.Client{keep}); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", keep.Email).
		UpdateColumn("comment", "operator note").Error; err != nil {
		t.Fatal(err)
	}
	keep.LimitIP = 3
	last := model.Client{Email: "new@example.test", Enable: true, Comment: "imported note"}
	wire := func(tag string, clients ...model.Client) *model.Inbound {
		t.Helper()
		raw, err := json.Marshal(map[string]any{"clients": clients})
		if err != nil {
			t.Fatal(err)
		}
		return &model.Inbound{Tag: tag, Protocol: model.VLESS, Settings: string(raw)}
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{
		wire(inbounds[0].Tag, keep), wire(inbounds[1].Tag, keep, move, last),
	}}
	queries := recordExecutedSQL(t, db)
	const updateCallback = "test:record-node-reconciliation-updates"
	if err := db.Callback().Update().After("gorm:update").Register(updateCallback, func(tx *gorm.DB) {
		*queries = append(*queries, tx.Statement.SQL.String())
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(updateCallback) })
	if _, err := (&InboundService{}).SetRemoteTraffic(nodeID, snap, false, false); err != nil {
		t.Fatal(err)
	}
	markWrites := 0
	for _, sql := range *queries {
		stmt := strings.ToLower(sql)
		if strings.HasPrefix(stmt, "select email, comment ") ||
			(strings.Contains(stmt, "count(*)") && strings.Contains(stmt, "clients.email =")) {
			t.Fatalf("reconciliation repeated a per-inbound comment or per-client attachment read: %s", sql)
		}
		if strings.HasPrefix(stmt, "update ") && strings.Contains(stmt, "sync_orphaned_by") &&
			strings.Contains(stmt, "not exists") {
			markWrites++
		}
		if strings.HasPrefix(stmt, "update ") && strings.Contains(stmt, "comment") {
			t.Fatalf("remote reconciliation unnecessarily wrote the operator's comment: %s", sql)
		}
	}
	if markWrites != 2 {
		t.Fatalf("marked a %d-client drop in %d writes, want 2", len(before)-2, markWrites)
	}
	var marked []model.ClientRecord
	if err := db.Where("sync_orphaned_at > 0").Find(&marked).Error; err != nil {
		t.Fatal(err)
	}
	if len(marked) != len(before)-2 {
		t.Fatalf("marked %d removed clients, want %d", len(marked), len(before)-2)
	}
	for _, row := range marked {
		if row.SyncOrphanedBy != nodeID || !strings.HasPrefix(row.Email, "drop-") {
			t.Fatalf("unexpected orphan: %q, node %d", row.Email, row.SyncOrphanedBy)
		}
	}
	for email, want := range map[string]string{keep.Email: "operator note", last.Email: "imported note"} {
		var row model.ClientRecord
		if err := db.Where("email = ?", email).Take(&row).Error; err != nil || row.Comment != want {
			t.Fatalf("comment for %q = %q, want %q (%v)", email, row.Comment, want, err)
		}
	}
	var movedLinks []int
	if err := db.Table("client_inbounds").Joins("JOIN clients ON clients.id = client_inbounds.client_id").
		Where("clients.email = ?", move.Email).Pluck("inbound_id", &movedLinks).Error; err != nil {
		t.Fatal(err)
	}
	if len(movedLinks) != 1 || movedLinks[0] != inbounds[1].Id {
		t.Fatalf("move lost its destination: %v", movedLinks)
	}
}

func TestNodeFullReconciliationRollsBackOrphanWriteFailure(t *testing.T) {
	isolateNodeReconciliationDB(t)
	db := initTrafficTestDB(t)
	const nodeID = 1
	const tag = "remote-inbound"
	seedNodeRow(t, db, &model.Node{Id: nodeID, Name: "remote", Address: "192.0.2.1", Port: 2053, Enable: true})
	svc := &InboundService{}
	syncNodeWithSettings(t, svc, nodeID, tag, `{"clients":[{"email":"keep@example.test","enable":true},{"email":"detached@example.test","enable":true}]}`)

	writeErr := errors.New("injected orphan write failure")
	const callbackName = "test:fail-node-orphan-write"
	if err := db.Callback().Update().Before("gorm:update").Register(callbackName, func(tx *gorm.DB) {
		updates, ok := tx.Statement.Dest.(map[string]any)
		if ok && tx.Statement.Table == "clients" && updates["sync_orphaned_by"] == nodeID {
			_ = tx.AddError(writeErr)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(callbackName) })
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
		Tag: tag, Settings: `{"clients":[{"email":"keep@example.test","enable":true}]}`,
	}}}
	if _, err := svc.SetRemoteTraffic(nodeID, snap, false, false); !errors.Is(err, writeErr) {
		t.Fatalf("merge error = %v, want %v", err, writeErr)
	}
	var links int64
	if err := db.Model(&model.ClientInbound{}).Count(&links).Error; err != nil || links != 2 {
		t.Fatalf("rollback left %d links, want 2 (%v)", links, err)
	}
	if mark := readOrphanMark(t, db, "detached@example.test"); mark != 0 {
		t.Fatalf("rollback left orphan mark %d", mark)
	}
}

func isolateNodeReconciliationDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("node_reconciliation")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
}
