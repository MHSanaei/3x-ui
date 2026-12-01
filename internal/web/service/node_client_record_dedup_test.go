package service

import (
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"gorm.io/gorm"
)

// TestSetRemoteTraffic_SkipsDuplicateCommentPreQuery verifies #7296:
// during a node snapshot merge, the structural pass must not issue a separate
// "SELECT email, comment FROM clients WHERE email IN (...)" pass before
// syncInboundClients loads each inbound's ClientRecord rows, while still
// preserving panel-local comments on existing clients and persisting comments
// on newly created clients.
func TestSetRemoteTraffic_SkipsDuplicateCommentPreQuery(t *testing.T) {
	db := initTrafficTestDB(t)
	seedNodeRow(t, db, &model.Node{Id: 1, Name: "n1", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true})

	const uid1 = "00000000-0000-4000-8000-000000000001"
	const uid2 = "00000000-0000-4000-8000-000000000002"
	const uidNew = "00000000-0000-4000-8000-000000000003"

	// Existing client with a panel-local comment, plus an existing client with an empty comment.
	for _, rec := range []*model.ClientRecord{
		{Email: "existing-with-note@x", UUID: uid1, Enable: true, Comment: "panel-note"},
		{Email: "existing-empty@x", UUID: uid2, Enable: true, Comment: ""},
	} {
		if err := db.Create(rec).Error; err != nil {
			t.Fatalf("seed %s: %v", rec.Email, err)
		}
	}

	ib := &model.Inbound{
		UserId:   1,
		NodeID:   intPtr(1),
		Tag:      "n1-in",
		Enable:   true,
		Port:     42001,
		Protocol: model.VLESS,
		Settings: `{"clients":[]}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	var commentPreQueries int
	var clientEmailInSelects int
	unquote := strings.NewReplacer(`"`, "", "`", "")
	const cbName = "test:count_comment_pre_queries"
	if err := db.Callback().Query().After("gorm:query").Register(cbName, func(tx *gorm.DB) {
		sql := unquote.Replace(tx.Statement.SQL.String())
		if !strings.HasPrefix(sql, "SELECT ") || !strings.Contains(sql, "FROM clients") {
			return
		}
		if strings.Contains(sql, "email, comment") && strings.Contains(sql, "WHERE email IN") {
			commentPreQueries++
		}
		if strings.Contains(sql, "WHERE email IN") {
			clientEmailInSelects++
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cbName) })

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{
			{
				Tag:      "n1-in",
				Enable:   true,
				Port:     42001,
				Protocol: model.VLESS,
				Settings: fmt.Sprintf(`{"clients":[{"email":"existing-with-note@x","id":%q,"enable":true},{"email":"existing-empty@x","id":%q,"enable":true,"comment":"stale-node-comment"},{"email":"brand-new@x","id":%q,"enable":true,"comment":"initial-note"}]}`, uid1, uid2, uidNew),
			},
		},
	}

	if _, err := (&InboundService{}).setRemoteTrafficLocked(1, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	if commentPreQueries != 0 {
		t.Errorf("issued %d duplicate comment pre-queries (SELECT email, comment FROM clients WHERE email IN ...), want 0", commentPreQueries)
	}
	if clientEmailInSelects != 1 {
		t.Errorf("issued %d batched client email-IN SELECTs, want 1", clientEmailInSelects)
	}

	var r1, r2, r3 model.ClientRecord
	if err := db.Where("email = ?", "existing-with-note@x").First(&r1).Error; err != nil {
		t.Fatal(err)
	}
	if r1.Comment != "panel-note" {
		t.Errorf("existing-with-note@x comment = %q, want %q", r1.Comment, "panel-note")
	}
	if err := db.Where("email = ?", "existing-empty@x").First(&r2).Error; err != nil {
		t.Fatal(err)
	}
	if r2.Comment != "" {
		t.Errorf("existing-empty@x comment = %q, want empty (existing panel comment preserved)", r2.Comment)
	}
	if err := db.Where("email = ?", "brand-new@x").First(&r3).Error; err != nil {
		t.Fatal(err)
	}
	if r3.Comment != "initial-note" {
		t.Errorf("brand-new@x comment = %q, want %q", r3.Comment, "initial-note")
	}
}

func intPtr(v int) *int { return &v }
