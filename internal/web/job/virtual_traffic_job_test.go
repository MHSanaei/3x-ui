package job

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

func TestVirtualInboundTrafficsMirrorsUsageOntoDirectOutbound(t *testing.T) {
	usages := []virtualtunnel.OpenVPNUsage{{
		InboundID: 35, Tag: "in-1194-tcp", Up: 300, Down: 900,
		Clients: []virtualtunnel.OpenVPNClientUsage{{Email: "alice@example.test", Up: 100, Down: 400}, {Email: "bob@example.test", Up: 200, Down: 500}},
	}}
	traffics, clients := virtualInboundTraffics(usages)
	if len(clients) != 2 || clients[0].Email != "alice@example.test" || clients[0].Up != 100 || clients[1].Down != 500 {
		t.Fatalf("client deltas = %+v", clients)
	}
	var inbound, outbound bool
	for _, tr := range traffics {
		switch {
		case tr.IsInbound && tr.Tag == "in-1194-tcp" && tr.Up == 300 && tr.Down == 900:
			inbound = true
		case tr.IsOutbound && tr.Tag == "direct" && tr.Up == 300 && tr.Down == 900:
			outbound = true
		default:
			t.Fatalf("unexpected traffic entry %+v", tr)
		}
	}
	if !inbound || !outbound {
		t.Fatalf("inbound=%v outbound=%v; a VPN session must also account the direct outbound", inbound, outbound)
	}
}
