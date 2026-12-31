package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	sharedPassword = "letters-of-the-client"
	ss128          = "2022-blake3-aes-128-gcm"
	ss256          = "2022-blake3-aes-256-gcm"
	ownKey16       = "ZmVkY2JhOTg3NjU0MzIxMA=="
	ss128Settings  = `{"method":"` + ss128 + `","password":"MDEyMzQ1Njc4OWFiY2RlZg==","network":"tcp","clients":[%s]}`
	ss256Settings  = `{"method":"` + ss256 + `","password":"MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=","network":"tcp","clients":[%s]}`
	trojanSettings = `{"clients":[%s]}`
)

func passwordEntry(email, password string) string {
	return fmt.Sprintf(`{"email":%q,"password":%q,"subId":"sub%s","enable":true}`, email, password, email)
}

// passwordInbounds are a Trojan inbound with the client a and two of Shadowsocks 2022 it was attached to later.
func passwordInbounds(t *testing.T, nodeID *int) (ids [3]int) {
	t.Helper()
	setupBulkDB(t)
	if nodeID != nil {
		seedNodeRow(t, database.GetDB(), &model.Node{Id: *nodeID, Name: "away", Address: "127.0.0.1", Port: 2097, ApiToken: "tok"})
	}
	for i, ib := range []*model.Inbound{
		mkInbound(t, 41443, model.Trojan, fmt.Sprintf(trojanSettings, "")),
		mkInbound(t, 41444, model.Shadowsocks, fmt.Sprintf(ss128Settings, "")),
		mkInbound(t, 41445, model.Shadowsocks, fmt.Sprintf(ss256Settings, "")),
	} {
		if err := database.GetDB().Model(ib).Update("node_id", nodeID).Error; err != nil {
			t.Fatal(err)
		}
		ids[i] = ib.Id
	}
	svc, inboundSvc := &ClientService{}, &InboundService{}
	client := model.Client{Email: "a", Password: sharedPassword, SubID: "suba", Enable: true}
	if _, err := svc.Create(inboundSvc, &ClientCreatePayload{Client: client, InboundIds: ids[:1]}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AttachByEmail(inboundSvc, "a", ids[1:]); err != nil {
		t.Fatal(err)
	}
	return ids
}

// passwordsOn are the passwords of the client a in the inbounds' own entries, which must be what is served.
func passwordsOn(t *testing.T, ids [3]int) (passwords [3]string) {
	t.Helper()
	for i, id := range ids {
		ib, err := (&InboundService{}).GetInbound(id)
		if err != nil {
			t.Fatal(err)
		}
		entry := inboundClientByEmail(t, id, "a")
		served, err := (&ClientService{}).ListForInbound(nil, id)
		if err != nil || len(served) != 1 || served[0].Password != entry.Password {
			t.Fatalf("%s serves %+v (%v), its entry has the password %q", ib.Protocol, served, err, entry.Password)
		}
		passwords[i] = entry.Password
	}
	if !validShadowsocksClientKey(ss128, passwords[1]) || !validShadowsocksClientKey(ss256, passwords[2]) {
		t.Fatalf("the Shadowsocks 2022 inbounds have the passwords %v, which their ciphers do not take", passwords[1:])
	}
	return passwords
}

// One password for all inbounds stopped the core as soon as two of them needed keys of different lengths.
func TestInboundsKeepTheirOwnPasswordOfAClient(t *testing.T) {
	away := 1
	for _, tc := range []struct {
		name string
		node *int
	}{{"on this panel", nil}, {"on a node", &away}} {
		t.Run(tc.name, func(t *testing.T) {
			ids := passwordInbounds(t, tc.node)
			svc, inboundSvc := &ClientService{}, &InboundService{}
			made := passwordsOn(t, ids)
			if record := lookupClientRecord(t, "a").Password; made[0] != sharedPassword || record != sharedPassword {
				t.Fatalf("the passwords are %v and the client's own %q, want it to stay %q", made, record, sharedPassword)
			}

			for _, id := range ids {
				ib, err := inboundSvc.GetInbound(id)
				if err != nil {
					t.Fatal(err)
				}
				ib.Remark = "renamed"
				if _, _, err := inboundSvc.UpdateInbound(ib); err != nil {
					t.Fatal(err)
				}
			}
			record := lookupClientRecord(t, "a")
			edited := *record.ToClient()
			edited.TotalGB = 5 << 30
			if _, err := svc.Update(inboundSvc, record.Id, edited, 0); err != nil {
				t.Fatal(err)
			}
			if got := passwordsOn(t, ids); got != made || lookupClientRecord(t, "a").Password != sharedPassword {
				t.Fatalf("after edits of other things the passwords are %v, want %v", got, made)
			}

			edited.Password = "a-new-one"
			if _, err := svc.Update(inboundSvc, record.Id, edited, 0); err != nil {
				t.Fatal(err)
			}
			got := passwordsOn(t, ids)
			if got[0] != "a-new-one" || got[1] == made[1] || got[2] == made[2] || lookupClientRecord(t, "a").Password != "a-new-one" {
				t.Fatalf("after a new password they are %v, want it on Trojan and new keys in place of %v", got, made[1:])
			}

			if _, err := svc.DetachByEmailMany(inboundSvc, "a", ids[:1]); err != nil {
				t.Fatal(err)
			}
			if record := lookupClientRecord(t, "a").Password; record != got[1] {
				t.Fatalf("off the Trojan inbound the client's own password is %q, want that of its first inbound %q", record, got[1])
			}
		})
	}
}

func TestCoreGetsThePasswordOfEachInbound(t *testing.T) {
	ids := passwordInbounds(t, nil)
	config, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ib := range config.InboundConfigs {
		var settings struct {
			Clients []struct{ Email, Password string }
		}
		if err := json.Unmarshal(ib.Settings, &settings); err != nil {
			t.Fatal(err)
		}
		if len(settings.Clients) == 1 && settings.Clients[0].Email == "a" {
			got = append(got, settings.Clients[0].Password)
		}
	}
	if want := passwordsOn(t, ids); !slices.Equal(got, want[:]) {
		t.Fatalf("the core gets %v, want %v", got, want)
	}
}

// A managing panel names the password of the one inbound it pushes to. A release with one for all of them can
// send a password this inbound cannot use.
func TestPushOfAClientPassword(t *testing.T) {
	const master = "master-guid"
	for _, tc := range []struct{ name, sent, want string }{
		{"one that fits", ownKey16, ownKey16},
		{"one that does not", sharedPassword, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := passwordInbounds(t, nil)
			made := passwordsOn(t, ids)
			push := &ClientService{FromNodeSync: true, MasterGuid: master}
			sent := model.Client{Email: "a", Password: tc.sent, SubID: "suba", Enable: true, TotalGB: 7}
			if _, err := push.UpdateByEmailClient(&InboundService{}, "a", sent, 0, []string{"email", "password", "subId", "enable", "totalGB"}, ids[1]); err != nil {
				t.Fatal(err)
			}
			want := made
			if tc.want != "" {
				want[1] = tc.want
			}
			if got := passwordsOn(t, ids); got != want {
				t.Fatalf("the passwords are %v, want %v", got, want)
			}
		})
	}

	t.Run("the one the panel has for new inbounds", func(t *testing.T) {
		ids := passwordInbounds(t, nil)
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", "a").Update("password", "of-the-record").Error; err != nil {
			t.Fatal(err)
		}
		push := &ClientService{FromNodeSync: true, MasterGuid: master}
		sent := model.Client{Email: "a", Password: "of-the-record", SubID: "suba", Enable: true}
		if _, err := push.UpdateByEmailClient(&InboundService{}, "a", sent, 0, []string{"email", "password", "subId", "enable"}, ids[0]); err != nil {
			t.Fatal(err)
		}
		if got := passwordsOn(t, ids); got[0] != "of-the-record" {
			t.Fatalf("Trojan has the password %q, want the one it was sent", got[0])
		}
	})

	away := 1
	for name, node := range map[string]*int{"a client new to the inbound": nil, "a client new to the inbound of a node below": &away} {
		t.Run(name, func(t *testing.T) {
			ids := passwordInbounds(t, node)
			if _, err := (&ClientService{}).DetachByEmailMany(&InboundService{}, "a", ids[:1]); err != nil {
				t.Fatal(err)
			}
			push := &ClientService{FromNodeSync: true, MasterGuid: master}
			sent := model.Client{Email: "a", Password: "of-trojan", SubID: "suba", Enable: true}
			if _, err := push.Create(&InboundService{}, &ClientCreatePayload{Client: sent, InboundIds: ids[:1]}); err != nil {
				t.Fatal(err)
			}
			if got := passwordsOn(t, ids); got[0] != "of-trojan" {
				t.Fatalf("Trojan has the password %q, want the one it was sent", got[0])
			}
		})
	}
}

// The password of the client itself is what the next inbound starts with, so it must be one that is in use and,
// if there is a choice, one every protocol takes.
func TestClientPasswordFollowsItsInbounds(t *testing.T) {
	type link struct {
		protocol model.Protocol
		settings string
		password string
	}
	trojan := func(password string) link { return link{model.Trojan, trojanSettings, password} }
	keyed := link{model.Shadowsocks, ss128Settings, ownKey16}
	for _, tc := range []struct {
		name  string
		first string
		links []link
		want  string
	}{
		{"still in use on the second", "second", []link{trojan("first"), trojan("second")}, "second"},
		{"no longer in use", "gone", []link{trojan("first"), trojan("second")}, "first"},
		{"a key comes last", "gone", []link{keyed, trojan("first")}, "first"},
		{"a key alone", "gone", []link{keyed}, ownKey16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			db := database.GetDB()
			record := model.ClientRecord{Email: "a", SubID: "suba", Password: tc.first, Enable: true}
			if err := db.Create(&record).Error; err != nil {
				t.Fatal(err)
			}
			// The edit that settles the password takes the client off this one.
			for i, l := range append(tc.links, trojan("of-the-last")) {
				ib := mkInbound(t, 42443+i, l.protocol, fmt.Sprintf(l.settings, passwordEntry("a", l.password)))
				if err := db.Create(&model.ClientInbound{ClientId: record.Id, InboundId: ib.Id, Password: l.password}).Error; err != nil {
					t.Fatal(err)
				}
				if i == len(tc.links) {
					if _, err := (&ClientService{}).DetachByEmail(&InboundService{}, ib.Id, "a"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := lookupClientRecord(t, "a").Password; got != tc.want {
				t.Fatalf("the client has the password %q, want %q", got, tc.want)
			}
		})
	}
}

func passwordRow(tag string, port int, protocol model.Protocol, settings, email, password string) model.Inbound {
	return model.Inbound{
		Tag: tag, Port: port, Remark: email, Protocol: protocol, Enable: true, StreamSettings: `{"network":"tcp"}`,
		Settings: fmt.Sprintf(settings, passwordEntry(email, password)),
	}
}

// The panel owns a client that runs elsewhere too, but not by giving every inbound of the node one password.
func TestSharedClientKeepsItsPasswordsOnANode(t *testing.T) {
	n := newSyncedNodeOf(t, "data/first/10", "all", nil,
		passwordRow("in-443-tcp", 443, model.Trojan, trojanSettings, "a", sharedPassword),
		passwordRow("in-444-tcp", 444, model.Shadowsocks, ss128Settings, "a", ownKey16))
	var rows []model.Inbound
	if err := database.GetDB().Order("id").Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatalf("%d inbounds were taken over: %v", len(rows), err)
	}
	here := mkInbound(t, 45443, model.Shadowsocks, fmt.Sprintf(ss256Settings, ""))
	if _, err := (&ClientService{}).AttachByEmail(n.svc, "a", []int{here.Id}); err != nil {
		t.Fatal(err)
	}
	ids := [3]int{rows[0].Id, rows[1].Id, here.Id}
	want := passwordsOn(t, ids)
	if want[0] != sharedPassword || want[1] != ownKey16 {
		t.Fatalf("taken over with the passwords %v", want)
	}
	n.sync()
	n.claims = nil
	n.remote.change(2, func(ib *model.Inbound) { ib.Remark = "a" })
	n.sequence++
	for range 3 {
		n.sync()
	}
	if got := passwordsOn(t, ids); got != want || len(n.claims) != 0 {
		t.Fatalf("the passwords are %v, want %v; the node was sent %v", got, want, n.claims)
	}

	// Another key on the node is the one of that inbound, unless the core would refuse it.
	const other = "MTExMTExMTExMTExMTExMQ=="
	for _, key := range []string{other, "too short"} {
		n.remote.change(2, func(ib *model.Inbound) { ib.Settings = fmt.Sprintf(ss128Settings, passwordEntry("a", key)) })
		n.sequence++
		for range 3 {
			n.sync()
		}
		if got := passwordsOn(t, ids); got != [3]string{want[0], other, want[2]} {
			t.Fatalf("after the key %q on the node the passwords are %v, want the others as before and %q", key, got, other)
		}
	}
	if got := lookupClientRecord(t, "a").Password; got != sharedPassword {
		t.Fatalf("the client's own password is %q, want %q", got, sharedPassword)
	}
}

func TestBulkAdjustSendsANodeThePasswordOfItsInbound(t *testing.T) {
	n := newSyncedNodeOf(t, "data/first/10", "all", nil,
		passwordRow("in-443-tcp", 443, model.Trojan, trojanSettings, "a", sharedPassword),
		passwordRow("in-444-tcp", 444, model.Shadowsocks, ss128Settings, "a", ownKey16))
	n.editClient("a", func(c *model.Client) { c.TotalGB = 1 << 30 })
	n.passwords = nil
	if _, _, err := (&ClientService{}).BulkAdjust(n.svc, []string{"a"}, 0, 1<<30, "", nil, ""); err != nil {
		t.Fatal(err)
	}
	if slices.Sort(n.passwords); !slices.Equal(n.passwords, []string{ownKey16, sharedPassword}) {
		t.Fatalf("the node was sent the passwords %v, want %v", n.passwords, []string{ownKey16, sharedPassword})
	}
}

// A node added again names a client by a key the panel no longer knows, so its subscription id has to match.
func TestFirstImportTakesBackAClientWithItsOwnKey(t *testing.T) {
	for _, tc := range []struct {
		name, subID string
		want        []string
	}{
		{"of the same subscription", "suba", []string{"a " + ownKey16}},
		{"of another subscription", "other", nil},
		{"without a subscription", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "rejoin.db"))
			node := &model.Node{Id: 1, Name: "back", Guid: "back-guid", Enable: true, Status: "online"}
			seedNodeRow(t, db, node)
			home := passwordRow("home", 40001, model.Trojan, trojanSettings, "a", sharedPassword)
			home.UserId = 1
			if _, _, err := (&InboundService{}).AddInbound(&home); err != nil {
				t.Fatal(err)
			}
			entry := fmt.Sprintf(`{"email":"a","password":%q,"subId":%q,"enable":true}`, ownKey16, tc.subID)
			snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
				Id: 7, Tag: "node-in", Port: 41001, Protocol: model.Shadowsocks, Enable: true, Settings: fmt.Sprintf(ss128Settings, entry),
				ClientStats: []xray.ClientTraffic{{InboundId: 7, Email: "a", Enable: true}},
			}}}
			stamp, err := (&NodeConfigFence{}).Capture(t.Context(), node)
			if err != nil {
				t.Fatal(err)
			}
			move, err := ReadNodeMovePollStamp(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			svc := &InboundService{}
			if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id), time.Now(), move, stamp, true, nil); err != nil {
				t.Fatal(err)
			}
			attached, err := (&ClientService{}).ListForInbound(db, nodeInboundID(t, db, "node-in"))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range attached {
				got = append(got, c.Email+" "+c.Password)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("the node inbound has %v, want %v", got, tc.want)
			}
			if record := lookupClientRecord(t, "a").Password; record != sharedPassword {
				t.Fatalf("the client's own password is %q now", record)
			}
		})
	}
}

func TestMoveCarriesThePasswordOfTheInbound(t *testing.T) {
	body, _, err := encodeDisabledMoveSnapshot(&inboundMoveSnapshot{
		Inbound:     model.Inbound{Protocol: model.Shadowsocks},
		Memberships: []model.ClientInbound{{ClientId: 3, InboundId: 5, Password: ownKey16}},
		Clients:     []model.ClientRecord{{Id: 3, Email: "a", Password: sharedPassword}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sent MoveStagePayload
	if err := json.Unmarshal(body, &sent); err != nil {
		t.Fatal(err)
	}
	if len(sent.Clients) != 1 || sent.Clients[0].Password != ownKey16 {
		t.Fatalf("the destination is sent %+v, want the key of the moved inbound", sent.Clients)
	}
}
