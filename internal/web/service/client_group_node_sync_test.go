package service

import (
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestSetRemoteTraffic_PreservesPanelLocalGroupAndComment(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	const nodeID = 1
	const email = "node-user@example.com"
	const uid = "ce8d33df-3a64-4f10-8f9b-91c3a8e0c003"
	const wantGroup = "vip"
	const wantComment = "renewed manually"
	const emptyEmail = "empty@example.com"
	const newEmail = "new@example.com"
	const emptyID = "ce8d33df-3a64-4f10-8f9b-91c3a8e0c006"
	const newID = "ce8d33df-3a64-4f10-8f9b-91c3a8e0c007"

	id := nodeID
	central := &model.Inbound{
		UserId:   1,
		NodeID:   &id,
		Tag:      "n1-vless",
		Enable:   true,
		Port:     20001,
		Protocol: model.VLESS,
		Settings: clientsSettings(t, []model.Client{
			{Email: email, ID: uid, Enable: true, Group: wantGroup, Comment: wantComment},
			{Email: emptyEmail, ID: emptyID, Enable: true},
		}),
	}
	if err := db.Create(central).Error; err != nil {
		t.Fatalf("create node inbound: %v", err)
	}

	centralClients, err := (&InboundService{}).GetClients(central)
	if err != nil {
		t.Fatalf("parse central clients: %v", err)
	}
	if err := (&ClientService{}).SyncInbound(db, central.Id, centralClients); err != nil {
		t.Fatalf("link client record: %v", err)
	}

	snap := &runtime.TrafficSnapshot{
		Inbounds: []*model.Inbound{
			{
				Tag:      "n1-vless",
				Enable:   true,
				Port:     20001,
				Protocol: model.VLESS,
				Settings: clientsSettings(t, []model.Client{
					{Email: email, ID: uid, Enable: true, Comment: "stale node note", LimitIP: 3},
					{Email: emptyEmail, ID: emptyID, Enable: true, Comment: "node note for cleared comment"},
					{Email: newEmail, ID: newID, Enable: true, Comment: "new node note"},
				}),
			},
		},
	}

	const callback = "test:node_comment_projection"
	commentSelects := 0
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if selectsClientCommentsSeparately(tx) {
			commentSelects++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Query().Remove(callback); err != nil {
			t.Error(err)
		}
	})

	svc := InboundService{}
	if _, err := svc.setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}

	var row model.ClientRecord
	if err := db.Where("email = ?", email).First(&row).Error; err != nil {
		t.Fatalf("lookup client row after sync: %v", err)
	}
	if row.Group != wantGroup {
		t.Errorf("group was wiped by node snapshot sync: got %q, want %q", row.Group, wantGroup)
	}
	if row.Comment != wantComment {
		t.Errorf("comment was wiped by node snapshot sync: got %q, want %q", row.Comment, wantComment)
	}
	if row.LimitIP != 3 {
		t.Errorf("node limit IP was not applied: got %d, want 3", row.LimitIP)
	}
	for clientEmail, want := range map[string]string{emptyEmail: "", newEmail: "new node note"} {
		var record model.ClientRecord
		if err := db.Where("email = ?", clientEmail).First(&record).Error; err != nil {
			t.Fatalf("lookup %s: %v", clientEmail, err)
		}
		if record.Comment != want {
			t.Errorf("%s comment = %q, want %q", clientEmail, record.Comment, want)
		}
	}
	if commentSelects != 0 {
		t.Errorf("node sync issued %d separate client comment SELECTs, want 0", commentSelects)
	}
}

func TestSyncInbound_KeepsGroupWhenIncomingEmpty(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	ib := &model.Inbound{Tag: "vless-grp", Enable: true, Port: 20002, Protocol: model.VLESS}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	svc := ClientService{}
	const email = "grp-user@example.com"
	const uid = "ce8d33df-3a64-4f10-8f9b-91c3a8e0c004"
	const wantGroup = "vip"

	withGroup := model.Client{Email: email, ID: uid, Enable: true, Group: wantGroup, Comment: "clear on next save"}
	if err := svc.SyncInbound(nil, ib.Id, []model.Client{withGroup}); err != nil {
		t.Fatalf("SyncInbound (set group): %v", err)
	}

	noGroup := model.Client{Email: email, ID: uid, Enable: true, Group: ""}
	if err := svc.SyncInbound(nil, ib.Id, []model.Client{noGroup}); err != nil {
		t.Fatalf("SyncInbound (group-less rebuild): %v", err)
	}

	var row model.ClientRecord
	if err := db.Where("email = ?", email).First(&row).Error; err != nil {
		t.Fatalf("lookup client row: %v", err)
	}
	if row.Group != wantGroup {
		t.Errorf("group must survive a group-less settings rebuild (it is managed via the Groups page, not Xray settings): got %q, want %q", row.Group, wantGroup)
	}
	if row.Comment != "" {
		t.Errorf("ordinary SyncInbound can clear a comment, got %q", row.Comment)
	}
}

// Removing the group in the client editor and saving must clear group_name and
// drop the settings "group" key, even though SyncInbound preserves a group on a
// group-less rebuild. The editor round-trips the field, so ClientService.Update
// applies it explicitly.
func TestClientUpdate_ClearsGroup(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	db := database.GetDB()

	const email = "grp-clear@example.com"
	const uid = "ce8d33df-3a64-4f10-8f9b-91c3a8e0c005"
	const wantGroup = "vip"

	ib := &model.Inbound{
		UserId:   1,
		Tag:      "vless-clear",
		Enable:   true,
		Port:     20003,
		Protocol: model.VLESS,
		Settings: `{"clients":[{"email":"` + email + `","id":"` + uid + `","enable":true,"group":"` + wantGroup + `"}]}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	svc := ClientService{}
	inboundSvc := &InboundService{}

	// Seed the client record + inbound link from the settings.
	seedClients, err := inboundSvc.GetClients(ib)
	if err != nil {
		t.Fatalf("GetClients: %v", err)
	}
	if err := svc.SyncInbound(nil, ib.Id, seedClients); err != nil {
		t.Fatalf("seed SyncInbound: %v", err)
	}

	var rec model.ClientRecord
	if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("lookup seeded record: %v", err)
	}
	if rec.Group != wantGroup {
		t.Fatalf("setup: group not seeded, got %q", rec.Group)
	}

	// Edit the client and remove the group.
	updated := *rec.ToClient()
	updated.Group = ""
	if _, err := svc.Update(inboundSvc, rec.Id, updated, 0); err != nil {
		t.Fatalf("Update (clear group): %v", err)
	}

	var after model.ClientRecord
	if err := db.Where("email = ?", email).First(&after).Error; err != nil {
		t.Fatalf("lookup record after update: %v", err)
	}
	if after.Group != "" {
		t.Errorf("group not cleared after editor removed it: got %q, want empty", after.Group)
	}

	var ibAfter model.Inbound
	if err := db.First(&ibAfter, ib.Id).Error; err != nil {
		t.Fatalf("lookup inbound after update: %v", err)
	}
	if strings.Contains(ibAfter.Settings, `"group"`) {
		t.Errorf("inbound settings still carry a group key after removal: %s", ibAfter.Settings)
	}
}

// The groups page lists stored names but addresses a group by its trimmed name, so a
// padded name from a node made actions on its row hit the real group.
func TestSetRemoteTraffic_StoresTrimmedGroupName(t *testing.T) {
	db := initTrafficTestDB(t)
	seedNodeRow(t, db, &model.Node{Id: 1, Name: "n1", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true})
	createNodeInbound(t, db, 1, "n1-in", 41001)

	syncNodeWithSettings(t, &InboundService{}, 1, "n1-in",
		`{"clients":[{"email":"who@x","id":"66666666-6666-4666-8666-666666666666","group":"vip\t","enable":true}]}`)

	var row model.ClientRecord
	if err := db.Where("email = ?", "who@x").First(&row).Error; err != nil {
		t.Fatalf("lookup client: %v", err)
	}
	if row.Group != "vip" {
		t.Fatalf("group stored as %q, want %q", row.Group, "vip")
	}
}
