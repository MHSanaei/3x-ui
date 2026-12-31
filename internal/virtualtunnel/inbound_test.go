package virtualtunnel

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestActiveInboundClientsFallsBackToClientIDForEmptyEmail(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inbound := &model.Inbound{Id: 1, Protocol: model.OpenVPN, Enable: true, Port: 1194}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	client := &model.ClientRecord{Password: "s3cret-Pass", Enable: true}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatalf("create client: %v", err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatalf("link client: %v", err)
	}

	clients, err := activeInboundClients(inbound.Id)
	if err != nil {
		t.Fatalf("activeInboundClients: %v", err)
	}
	if len(clients) != 1 {
		t.Fatalf("clients = %d, want 1", len(clients))
	}
	if got, want := clients[0].Email, strconv.Itoa(client.Id); got != want {
		t.Fatalf("client ID = %q, want %q", got, want)
	}
	if got := clients[0].Password; got != "s3cret-Pass" {
		t.Fatalf("password = %q, want %q", got, "s3cret-Pass")
	}
}