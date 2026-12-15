package sub

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// seedTwoVlessInbounds attaches one client to two VLESS inbounds of user 1 and
// returns the client email and both inbounds.
func seedTwoVlessInbounds(t *testing.T) (string, []model.Inbound) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "links_scope.db"))
	service.InvalidateAllInboundMeta()
	service.InvalidateSettingsCache()
	service.RegisterSubLinkProvider(NewLinkProvider())
	t.Cleanup(func() { service.RegisterSubLinkProvider(nil) })
	db := database.GetDB()

	client := model.Client{Email: "scope@example.com", ID: "11111111-2222-4333-8444-555555555555", Enable: true}
	rec := model.ClientRecord{Email: client.Email, UUID: client.ID, Enable: true}
	if err := db.Create(&rec).Error; err != nil {
		t.Fatalf("create record: %v", err)
	}
	settings, err := json.Marshal(map[string]any{"decryption": "none", "clients": []model.Client{client}})
	if err != nil {
		t.Fatal(err)
	}
	inbounds := []model.Inbound{
		{UserId: 1, Remark: "first", Enable: true, Port: 24001, Protocol: model.VLESS, Tag: "in-scope-1", Settings: string(settings), StreamSettings: `{"network":"tcp","security":"none"}`},
		{UserId: 1, Remark: "second", Enable: true, Port: 24002, Protocol: model.VLESS, Tag: "in-scope-2", Settings: string(settings), StreamSettings: `{"network":"tcp","security":"none"}`},
	}
	for i := range inbounds {
		if err := db.Create(&inbounds[i]).Error; err != nil {
			t.Fatalf("create inbound %d: %v", i, err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: inbounds[i].Id}).Error; err != nil {
			t.Fatalf("attach inbound %d: %v", i, err)
		}
	}
	return client.Email, inbounds
}

// The inbound info modal shows one inbound's links for a client attached to several.
func TestGetClientLinksNarrowsToOneInbound(t *testing.T) {
	email, inbounds := seedTwoVlessInbounds(t)
	svc := &service.InboundService{}

	all, err := svc.GetClientLinks("panel.example.com", email, 0)
	if err != nil || len(all) != 2 {
		t.Fatalf("GetClientLinks(all) = (%v, %v), want a link per inbound", all, err)
	}
	got, err := svc.GetClientLinks("panel.example.com", email, inbounds[1].Id)
	if err != nil {
		t.Fatalf("GetClientLinks(second): %v", err)
	}
	if !slices.Equal(got, all[1:]) {
		t.Fatalf("GetClientLinks(second) = %v, want only %v", got, all[1:])
	}
}

// The inbounds page exports one inbound's links, and only for its owner.
func TestGetInboundLinksRendersOneOwnedInbound(t *testing.T) {
	_, inbounds := seedTwoVlessInbounds(t)
	svc := &service.InboundService{}

	all, err := svc.GetAllInboundLinks("panel.example.com", 1)
	if err != nil || len(all) != 2 {
		t.Fatalf("GetAllInboundLinks = (%v, %v), want a link per inbound", all, err)
	}
	got, err := svc.GetInboundLinks("panel.example.com", 1, inbounds[0].Id)
	if err != nil {
		t.Fatalf("GetInboundLinks(first): %v", err)
	}
	if !slices.Equal(got, all[:1]) {
		t.Fatalf("GetInboundLinks(first) = %v, want only %v", got, all[:1])
	}
	if got, err := svc.GetInboundLinks("panel.example.com", 2, inbounds[0].Id); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("GetInboundLinks(other user) = (%v, %v), want gorm.ErrRecordNotFound", got, err)
	}
}
