package service

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// The zone is not configuration: the panel keeps its own on every node inbound, and sends it only with a schedule.
func TestMoveDigestsLeaveTheResetZoneOut(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-42001-tcp", 42001, "plain", oursUUID, 700))
	if err := (&SettingService{}).saveSetting("timeLocation", "Asia/Tehran"); err != nil {
		t.Fatal(err)
	}
	if err := n.svc.AlignResetZones(); err != nil {
		t.Fatal(err)
	}
	here := n.row("plain")
	clients, err := n.svc.clientService.ListForInbound(database.GetDB(), here.Id)
	if err != nil {
		t.Fatal(err)
	}
	there := *here
	there.TrafficResetZone = n.remote.inbounds()[0].TrafficResetZone
	if there.TrafficResetZone == here.TrafficResetZone {
		t.Fatalf("both hold the zone %q; the test needs them apart", here.TrafficResetZone)
	}
	digests := func(row model.Inbound) [2]string {
		t.Helper()
		source, err := moveSourceConfigDigest(row, clients)
		if err != nil {
			t.Fatal(err)
		}
		_, stage, err := encodeDisabledMoveStage(row, clients)
		if err != nil {
			t.Fatal(err)
		}
		return [2]string{source, stage}
	}
	if panel, node := digests(*here), digests(there); panel != node {
		t.Errorf("source and stage digest on the panel %v, on the node %v", panel, node)
	}
}

// v3.13.0 computed these for the same row. A node on it compares them, and so does a move begun before the upgrade.
func TestMoveDigestsAreThoseOfTheLastRelease(t *testing.T) {
	row := model.Inbound{
		Tag: "in-443-tcp", Port: 443, Protocol: model.VLESS, Remark: "edge", TrafficReset: "daily", TrafficResetDay: 1, SubSortIndex: 1,
		TrafficResetZone: "Asia/Tehran", Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp"}`,
	}
	clients := []model.Client{{Email: "a", ID: "0f0e5fb4-6c5c-4f0e-9d3a-3f7f6e1f0a01", Enable: true}}
	source, err := moveSourceConfigDigest(row, clients)
	if want := "aa7d4129d28cc38803fb59c9d50b620c28b1dc4d96426b2dfc51a269d00a0665"; err != nil || source != want {
		t.Errorf("source digest = %s (%v), want %s", source, err, want)
	}
	_, stage, err := encodeDisabledMoveStage(row, clients)
	if want := "9b1eb65196dbb8490f326158523428396a31ba038daf1eadcdc90698cd50984b"; err != nil || stage != want {
		t.Errorf("stage digest = %s (%v), want %s", stage, err, want)
	}
}

// A client keeps the credentials of every protocol it was ever on in one record, and a node gets those of its own
// inbounds. What the node was not sent is no difference between the two panels.
func TestNodeVouchesForAnInboundWhoseClientsAreElsewhereToo(t *testing.T) {
	plain := `{"network":"tcp","security":"none"}`
	certPath, keyPath := writeTestCertificate(t)
	certificate := fmt.Sprintf(`{"certificateFile":%q,"keyFile":%q}`, certPath, keyPath)
	inbounds := map[model.Protocol]model.Inbound{
		model.VLESS:       {Settings: `{"decryption":"none","clients":[]}`, StreamSettings: plain},
		model.VMESS:       {Settings: `{"clients":[]}`, StreamSettings: plain},
		model.Trojan:      {Settings: `{"clients":[]}`, StreamSettings: plain},
		model.Shadowsocks: {Settings: `{"method":"chacha20-ietf-poly1305","network":"tcp,udp","clients":[]}`, StreamSettings: plain},
		model.Hysteria: {
			Settings:       `{"version":2,"clients":[]}`,
			StreamSettings: `{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2},"tlsSettings":{"serverName":"edge.example","certificates":[` + certificate + `]}}`,
		},
		model.WireGuard: {Settings: `{"mtu":1420,"secretKey":"yAnz5TF+lXXJte14tji3zlMNq+hd2rYUIgJBgB3fBmk=","clients":[]}`},
	}
	for protocol := range inbounds {
		t.Run(string(protocol), func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "master.db"))
			node := &model.Node{Name: "edge", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "offline"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			ids := map[model.Protocol]int{}
			port := 41000
			for other, ib := range inbounds {
				port++
				ib.UserId, ib.Port, ib.Protocol, ib.Enable, ib.Sniffing, ib.Tag = 1, port, other, true, `{}`, "in-"+string(other)
				if other == protocol {
					ib.NodeID = &node.Id
				}
				if err := db.Create(&ib).Error; err != nil {
					t.Fatal(err)
				}
				ids[other] = ib.Id
			}
			clients := &ClientService{}
			if _, err := clients.Create(&InboundService{}, &ClientCreatePayload{
				Client: model.Client{Email: "c@example.test", SubID: "sub-one", Enable: true}, InboundIds: []int{ids[protocol]},
			}); err != nil {
				t.Fatal(err)
			}
			for other, id := range ids {
				if other == protocol {
					continue
				}
				if _, _, err := clients.BulkAttach(&InboundService{}, []string{"c@example.test"}, []int{id}); err != nil {
					t.Fatal(err)
				}
			}
			var here model.Inbound
			if err := db.Take(&here, ids[protocol]).Error; err != nil {
				t.Fatal(err)
			}
			known, err := clients.ListForInbound(nil, here.Id)
			if err != nil || len(known) != 1 || known[0].Password == "" || known[0].ID == "" || known[0].PublicKey == "" {
				t.Fatalf("the panel knows %+v, want one client with every credential: %v", known, err)
			}
			digests, err := moveSourceConfigDigests(here, known)
			if err != nil {
				t.Fatal(err)
			}

			nodeDB := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "node.db"))
			sent := here
			sent.Id, sent.NodeID = 0, nil
			added, _, err := (&InboundService{FromNodeSync: true, MasterGuid: "master-guid"}).AddInbound(&sent)
			if err != nil {
				t.Fatal(err)
			}
			var there model.Inbound
			if err := nodeDB.Take(&there, added.Id).Error; err != nil {
				t.Fatal(err)
			}
			if err := verifyMoveSourceConfig(nodeDB, &there, digests[0]); err != nil {
				t.Errorf("the node does not vouch for what it was sent: %v", err)
			}
			if err := nodeDB.Model(&model.ClientRecord{}).Where("1 = 1").
				Updates(map[string]any{"secret": "of an MTProto inbound of the node", "password": "of a Trojan inbound of the node"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := verifyMoveSourceConfig(nodeDB, &there, digests[0]); err != nil {
				t.Errorf("the node does not vouch once it has the client on an inbound of its own: %v", err)
			}
			if err := nodeDB.Model(&model.ClientRecord{}).Where("1 = 1").
				Updates(map[string]any{"uuid": "other", "auth": "other", "wg_public_key": "other"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := nodeDB.Model(&model.ClientInbound{}).Where("password <> ''").Update("password", "other").Error; err != nil {
				t.Fatal(err)
			}
			if err := verifyMoveSourceConfig(nodeDB, &there, digests[0]); !errors.Is(err, inboundmove.ErrSourceStateChanged) {
				t.Errorf("after the credentials changed on the node the answer is %v, want %v", err, inboundmove.ErrSourceStateChanged)
			}
		})
	}
}

// A node on v3.13.0 compares whole clients, so it is offered that digest as well before the move is refused.
func TestMoveOffANodeOfTheLastRelease(t *testing.T) {
	n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "moved", oursUUID, 700))
	n.holdForMove(0)
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("1 = 1").Update("password", "of a Trojan inbound").Error; err != nil {
		t.Fatal(err)
	}
	row := n.row("moved")
	clients, err := n.svc.clientService.ListForInbound(nil, row.Id)
	if err != nil {
		t.Fatal(err)
	}
	whole, err := moveSourceConfigDigest(*row, clients)
	if err != nil {
		t.Fatal(err)
	}
	for _, known := range []string{whole, "of another config"} {
		n.vouches = func(req runtime.InboundMovePeerRequest) bool { return req.RequestDigest == known }
		_, err := n.svc.PreviewDisabledInboundMove(t.Context(), row.UserId, row.Id, 0)
		if refused := errors.Is(err, inboundmove.ErrSourceStateChanged); err == nil || refused != (known != whole) {
			t.Errorf("node that knows the digest %q: %v", known, err)
		}
	}
}
