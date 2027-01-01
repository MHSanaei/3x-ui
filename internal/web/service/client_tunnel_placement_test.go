package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const awgPlacementSettings = `{"server":{"privateKey":"server","publicKey":"server-pub","subnetIp":"10.8.1.0","subnetCidr":24},"clients":[]}`

// mkNodeInbound puts an inbound on a disabled node, which keeps a bulk create off its one-transaction path.
func mkNodeInbound(t *testing.T, port int, proto model.Protocol, settings string) *model.Inbound {
	t.Helper()
	node := &model.Node{Name: fmt.Sprintf("n%d", port), Address: "127.0.0.1", Port: port, ApiToken: "tok"}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(node).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	ib := mkInbound(t, port, proto, settings)
	if err := database.GetDB().Model(ib).Update("node_id", node.Id).Error; err != nil {
		t.Fatal(err)
	}
	return ib
}

func assertPeerAddress(t *testing.T, inboundID int, email, want string) {
	t.Helper()
	if got := inboundClientByEmail(t, inboundID, email).AllowedIPs; !slices.Equal(got, []string{want}) {
		t.Fatalf("%s on inbound %d has %v, want [%s]", email, inboundID, got, want)
	}
}

func TestAttachGivesATunnelPeerAnAddressOfItsInbound(t *testing.T) {
	const email = "moved@awg"
	attaches := map[string]func(*testing.T, int){
		"one": func(t *testing.T, id int) {
			if _, err := (&ClientService{}).AttachByEmail(&InboundService{}, email, []int{id}); err != nil {
				t.Fatalf("AttachByEmail: %v", err)
			}
		},
		"bulk": func(t *testing.T, id int) {
			if res, _, err := (&ClientService{}).BulkAttach(&InboundService{}, []string{email}, []int{id}); err != nil || len(res.Attached) != 1 {
				t.Fatalf("BulkAttach = %+v, %v", res, err)
			}
		},
	}
	peer := func(t *testing.T) model.Client {
		priv, pub := wgTestKeypair(t, 0x21)
		return model.Client{Email: email, SubID: "sub-moved", Enable: true, PrivateKey: priv, PublicKey: pub, AllowedIPs: []string{"10.10.151.5/32"}}
	}

	for name, attach := range attaches {
		t.Run(name+" keeps an address in use elsewhere", func(t *testing.T) {
			setupBulkDB(t)
			client := peer(t)
			client.AllowedIPs = []string{"10.8.1.21/32"}
			wg := mkInbound(t, 51870, model.WireGuard, clientsSettings(t, []model.Client{client}))
			if err := (&ClientService{}).SyncInbound(nil, wg.Id, []model.Client{client}); err != nil {
				t.Fatal(err)
			}
			awg := mkInbound(t, 51871, model.AmneziaWG, awgPlacementSettings)
			attach(t, awg.Id)
			assertPeerAddress(t, awg.Id, email, "10.8.1.21/32")
		})
		t.Run(name+" replaces an address of another subnet", func(t *testing.T) {
			setupBulkDB(t)
			client := peer(t)
			wg := mkInbound(t, 51871, model.WireGuard, clientsSettings(t, []model.Client{client}))
			if err := (&ClientService{}).SyncInbound(nil, wg.Id, []model.Client{client}); err != nil {
				t.Fatal(err)
			}
			awg := mkInbound(t, 51872, model.AmneziaWG, awgPlacementSettings)
			attach(t, awg.Id)
			assertPeerAddress(t, awg.Id, email, "10.8.1.2/32")
			assertPeerAddress(t, wg.Id, email, "10.10.151.5/32")
		})
		t.Run(name+" replaces an address left from a detached tunnel", func(t *testing.T) {
			setupBulkDB(t)
			client := peer(t)
			client.ID = "11111111-1111-1111-1111-111111111111"
			client.AllowedIPs = []string{"10.8.1.21/32"}
			vless := mkInbound(t, 51872, model.VLESS, clientsSettings(t, []model.Client{client}))
			if err := (&ClientService{}).SyncInbound(nil, vless.Id, []model.Client{client}); err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
				Update("wg_allowed_ips", "10.8.1.21/32").Error; err != nil {
				t.Fatal(err)
			}
			awg := mkInbound(t, 51873, model.AmneziaWG, awgPlacementSettings)
			attach(t, awg.Id)
			assertPeerAddress(t, awg.Id, email, "10.8.1.2/32")
		})
	}
}

func TestBulkCreateWithANodeInboundPlacesTunnelAddresses(t *testing.T) {
	setupBulkDB(t)
	awg := mkInbound(t, 51874, model.AmneziaWG, awgPlacementSettings)
	remote := mkNodeInbound(t, 51875, model.VLESS, clientsSettings(t, nil))
	targets := []int{awg.Id, remote.Id}
	res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, []ClientCreatePayload{
		{Client: model.Client{Email: "named@awg", SubID: "s1", Enable: true, AllowedIPsByInbound: map[int][]string{awg.Id: {"10.8.1.77/32"}}}, InboundIds: targets},
		{Client: model.Client{Email: "foreign@awg", SubID: "s2", Enable: true, AllowedIPs: []string{"10.99.0.5/32"}}, InboundIds: targets},
	})
	if err != nil || res.Created != 2 {
		t.Fatalf("BulkCreate = %+v, %v", res, err)
	}
	assertPeerAddress(t, awg.Id, "named@awg", "10.8.1.77/32")
	assertPeerAddress(t, awg.Id, "foreign@awg", "10.8.1.2/32")
	if ib, err := (&InboundService{}).GetInbound(awg.Id); err != nil || strings.Contains(ib.Settings, "allowedIPsByInbound") {
		t.Fatalf("the addresses by inbound id were stored in the inbound settings: %v", err)
	}
}

// One refused client must not take the others of its inbound with it.
func TestBulkWriteRefusesOnlyTheBadClient(t *testing.T) {
	emails := []string{"a@bad", "b@bad", "c@bad", "d@bad", "e@bad"}
	const badID = "not-a-uuid-but-far-too-long-to-be-mapped-to-one-by-the-core"

	t.Run("create", func(t *testing.T) {
		setupBulkDB(t)
		remote := mkNodeInbound(t, 51876, model.VLESS, clientsSettings(t, nil))
		payloads := make([]ClientCreatePayload, 0, len(emails))
		for i, email := range emails {
			client := model.Client{Email: email, SubID: fmt.Sprintf("s%d", i), Enable: true}
			if i == 2 {
				client.ID = badID
			}
			payloads = append(payloads, ClientCreatePayload{Client: client, InboundIds: []int{remote.Id}})
		}
		res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, payloads)
		if err != nil {
			t.Fatal(err)
		}
		if res.Created != 4 || len(res.Skipped) != 1 || res.Skipped[0].Email != emails[2] {
			t.Fatalf("created %d, skipped %+v, want only %s skipped", res.Created, res.Skipped, emails[2])
		}
	})

	t.Run("attach", func(t *testing.T) {
		setupBulkDB(t)
		for i, email := range emails {
			client := model.Client{Email: email, SubID: fmt.Sprintf("s%d", i), Enable: true}
			if i == 2 {
				client.ID = badID
			}
			if err := database.GetDB().Create(client.ToRecord()).Error; err != nil {
				t.Fatal(err)
			}
		}
		remote := mkNodeInbound(t, 51877, model.VLESS, clientsSettings(t, nil))
		res, _, err := (&ClientService{}).BulkAttach(&InboundService{}, emails, []int{remote.Id})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Attached) != 4 || slices.Contains(res.Attached, emails[2]) || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], emails[2]) {
			t.Fatalf("BulkAttach = %+v, want an error for %s alone", res, emails[2])
		}
	})
}

// The one-transaction path of local inbounds refused the whole batch, or dropped it without a word, where
// the per-inbound path leaves one client out.
func TestLocalBulkWriteRefusesOnlyTheBadClient(t *testing.T) {
	const taken = "5f0c8a1e-7f0b-4f5e-9a51-0d5a3c1b2e01"
	bad := map[model.Protocol]func(*model.Client){
		model.VLESS:  func(c *model.Client) { c.ID = "not-a-uuid-but-far-too-long-to-be-mapped-to-one-by-the-core" },
		model.MASQUE: func(c *model.Client) { c.Email = "c:bad" },
		model.TUIC:   func(c *model.Client) { c.ID = taken },
	}
	type write func(t *testing.T, clients []model.Client, inboundIDs []int) (done int, refused []string)
	writes := map[string]write{
		"create": func(t *testing.T, clients []model.Client, inboundIDs []int) (int, []string) {
			payloads := make([]ClientCreatePayload, len(clients))
			for i, client := range clients {
				payloads[i] = ClientCreatePayload{Client: client, InboundIds: inboundIDs}
			}
			res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, payloads)
			if err != nil {
				t.Fatal(err)
			}
			var refused []string
			for _, skipped := range res.Skipped {
				refused = append(refused, skipped.Email)
			}
			return res.Created, refused
		},
		"attach": func(t *testing.T, clients []model.Client, inboundIDs []int) (int, []string) {
			emails := make([]string, len(clients))
			for i, client := range clients {
				emails[i] = client.Email
				if err := database.GetDB().Create(client.ToRecord()).Error; err != nil {
					t.Fatal(err)
				}
			}
			res, _, err := (&ClientService{}).BulkAttach(&InboundService{}, emails, inboundIDs)
			if err != nil {
				t.Fatal(err)
			}
			var refused []string
			for _, message := range res.Errors {
				email, _, _ := strings.Cut(message, " -> ")
				refused = append(refused, email)
			}
			return len(res.Attached), refused
		},
	}
	for proto, spoil := range bad {
		for _, stored := range []string{`{"clients":[]}`, `{"clients":null}`} {
			for name, write := range writes {
				t.Run(fmt.Sprintf("%s/%s/%s", proto, name, stored), func(t *testing.T) {
					setupBulkDB(t)
					inbound := mkInbound(t, 51878, proto, stored)
					clients := make([]model.Client, 5)
					for i := range clients {
						clients[i] = model.Client{Email: fmt.Sprintf("c%d@bad", i), SubID: fmt.Sprintf("s%d", i), Enable: true}
					}
					clients[0].ID = taken
					spoil(&clients[2])

					done, refused := write(t, clients, []int{inbound.Id})
					if done != 4 || !slices.Equal(refused, []string{clients[2].Email}) {
						t.Errorf("%d done, refused %q, want all but %s done", done, refused, clients[2].Email)
					}
					linked, err := (&ClientService{}).ListForInbound(nil, inbound.Id)
					if err != nil {
						t.Fatal(err)
					}
					var got []string
					for _, client := range linked {
						got = append(got, client.Email)
					}
					if want := []string{"c0@bad", "c1@bad", "c3@bad", "c4@bad"}; !slices.Equal(got, want) {
						t.Errorf("the inbound serves %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// Two tunnel inbounds share the host's routes, so an address belongs to one client on all of them.
func TestTunnelAddressEditRefusesAnAddressOfAnotherInbound(t *testing.T) {
	for _, proto := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		t.Run(string(proto), func(t *testing.T) {
			setupBulkDB(t)
			svc := &ClientService{}
			privA, pubA := wgTestKeypair(t, 0x31)
			privB, pubB := wgTestKeypair(t, 0x32)
			holder := model.Client{Email: "holder@x", SubID: "sa", Enable: true, PrivateKey: privA, PublicKey: pubA, AllowedIPs: []string{"10.8.1.9/32"}}
			editor := model.Client{Email: "editor@x", SubID: "sb", Enable: true, PrivateKey: privB, PublicKey: pubB, AllowedIPs: []string{"10.8.1.4/32"}}
			first := mkInbound(t, 51878, model.WireGuard, clientsSettings(t, []model.Client{holder}))
			settings := strings.Replace(clientsSettings(t, []model.Client{editor}), "{",
				`{"server":{"privateKey":"server","publicKey":"server-pub","subnetIp":"10.8.1.0","subnetCidr":24},`, 1)
			second := mkInbound(t, 51879, proto, settings)
			for id, client := range map[int]model.Client{first.Id: holder, second.Id: editor} {
				if err := svc.SyncInbound(nil, id, []model.Client{client}); err != nil {
					t.Fatal(err)
				}
			}
			edit := editor
			edit.AllowedIPs = []string{"10.8.1.9/32"}
			_, err := svc.Update(&InboundService{}, lookupClientRecord(t, editor.Email).Id, edit, 0)
			if err == nil || !strings.Contains(err.Error(), "10.8.1.9/32") {
				t.Fatalf("Update error = %v, want the taken address refused", err)
			}
			assertPeerAddress(t, second.Id, editor.Email, "10.8.1.4/32")
		})
	}
}

func TestBulkCreateReadsTunnelNeighboursOnce(t *testing.T) {
	setupBulkDB(t)
	first := mkInbound(t, 51880, model.WireGuard, clientsSettings(t, nil))
	second := mkInbound(t, 51881, model.AmneziaWG, awgPlacementSettings)
	db := database.GetDB()
	reads := 0
	if err := db.Callback().Query().After("gorm:query").Register("count_tunnel_reads", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && strings.Contains(tx.Statement.SQL.String(), "protocol IN") {
			reads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove("count_tunnel_reads") })

	payloads := make([]ClientCreatePayload, 0, 6)
	for i := range 6 {
		payloads = append(payloads, ClientCreatePayload{
			Client:     model.Client{Email: fmt.Sprintf("p%d@x", i), SubID: fmt.Sprintf("s%d", i), Enable: true},
			InboundIds: []int{first.Id, second.Id},
		})
	}
	res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, payloads)
	if err != nil || res.Created != 6 {
		t.Fatalf("BulkCreate = %+v, %v", res, err)
	}
	if reads != 1 {
		t.Fatalf("read the tunnel inbounds %d times for 6 clients on 2 of them, want once", reads)
	}
}

// Splitting a refused batch finds the clients to leave out. Where no client can be taken it finds
// nothing, and 2000 clients cost 4000 attempts at an inbound that had refused them all at once.
func TestBulkWriteDoesNotSplitWhatNoClientCanChange(t *testing.T) {
	const clients = 64
	for _, tc := range []struct {
		name     string
		inbound  func(*testing.T) *model.Inbound
		attached int
		reason   string
	}{
		{"an inbound that takes no write", func(t *testing.T) *model.Inbound {
			ib := mkNodeInbound(t, 51882, model.VLESS, clientsSettings(t, nil))
			if err := database.GetDB().Exec(fmt.Sprintf("CREATE TRIGGER no_write BEFORE UPDATE OF settings ON inbounds WHEN OLD.id = %d BEGIN SELECT RAISE(ABORT, 'no write'); END", ib.Id)).Error; err != nil {
				t.Fatal(err)
			}
			return ib
		}, 0, "no write"},
		{"a subnet that is full", func(t *testing.T) *model.Inbound {
			return mkInbound(t, 51883, model.AmneziaWG, strings.Replace(awgPlacementSettings, `"subnetCidr":24`, `"subnetCidr":28`, 1))
		}, 14, "no free address"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			db := database.GetDB()
			emails := make([]string, clients)
			for i := range emails {
				emails[i] = fmt.Sprintf("c%d@many", i)
				if err := db.Create((&model.Client{Email: emails[i], SubID: fmt.Sprintf("s%d", i), Enable: true}).ToRecord()).Error; err != nil {
					t.Fatal(err)
				}
			}
			ib := tc.inbound(t)
			reads := 0
			if err := db.Callback().Query().After("gorm:query").Register("count_inbound_reads", func(tx *gorm.DB) {
				if tx.Statement.Table == "inbounds" {
					reads++
				}
			}); err != nil {
				t.Fatal(err)
			}
			res, _, err := (&ClientService{}).BulkAttach(&InboundService{}, emails, []int{ib.Id})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Attached) != tc.attached || len(res.Errors) != clients-tc.attached {
				t.Fatalf("attached %d with %d errors, want %d and %d", len(res.Attached), len(res.Errors), tc.attached, clients-tc.attached)
			}
			for _, reason := range res.Errors {
				if !strings.Contains(reason, tc.reason) {
					t.Fatalf("error %q, want one that says %q", reason, tc.reason)
				}
			}
			if reads >= clients {
				t.Errorf("%d reads of the inbound for %d clients, want fewer than one a client", reads, clients)
			}
		})
	}
}
