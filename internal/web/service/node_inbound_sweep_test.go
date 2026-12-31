package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// An inbound that vanishes from a node leaves its clients on the panel. When the node has it again they
// return to it with what they used; one the admin put elsewhere meanwhile, or detached, does not.
func TestClientsReturnWithAnInboundTheNodeLost(t *testing.T) {
	db := initTrafficTestDB(t)
	svc := &InboundService{}
	seedNodeRow(t, db, &model.Node{Id: 1, Name: "n1", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Guid: "g1"})
	const lost = `{"clients":[{"email":"back@x","id":"11111111-1111-4111-8111-111111111111","enable":true},` +
		`{"email":"freed@x","id":"22222222-2222-4222-8222-222222222222","enable":true}]}`
	report := func(withLost bool) {
		t.Helper()
		inbounds := []*model.Inbound{{Id: 1, Tag: "stays", Enable: true, Port: 41001, Protocol: model.VLESS, Settings: `{"clients":[]}`}}
		if withLost {
			inbounds = append(inbounds, &model.Inbound{
				Id: 2, Tag: "lost", Enable: true, Port: 41002, Protocol: model.VLESS, Settings: lost,
				ClientStats: []xray.ClientTraffic{{Email: "back@x", Enable: true, Up: 500, Total: 9000}, {Email: "freed@x", Enable: true, Up: 5}},
			})
		}
		if _, err := svc.setRemoteTrafficLocked(1, &runtime.TrafficSnapshot{Inbounds: inbounds}, false, false); err != nil {
			t.Fatal(err)
		}
	}
	report(true)
	report(false)
	row := readTraffic(t, db, "back@x")
	if row.Up != 500 || row.Total != 9000 {
		t.Fatalf("after the inbound vanished: up=%d total=%d, want 500 and 9000", row.Up, row.Total)
	}
	local := seedMasterInbound(t, db, "local", 40001, `{"email":"freed@x","id":"22222222-2222-4222-8222-222222222222","enable":true}`)
	if err := (&ClientService{}).DetachInbound(nil, local.Id); err != nil {
		t.Fatal(err)
	}
	report(true)
	if !nodeHostsClient(t, db, "lost", "back@x") {
		t.Fatal("the client did not return with its inbound")
	}
	if row := readTraffic(t, db, "back@x"); row.Up != 500 || row.Total != 9000 {
		t.Fatalf("after the inbound returned: up=%d total=%d, want 500 and 9000", row.Up, row.Total)
	}
	if nodeHostsClient(t, db, "lost", "freed@x") {
		t.Fatal("the node took back a client the admin had moved and then detached")
	}
}
