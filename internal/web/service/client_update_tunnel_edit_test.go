package service

import (
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// seedTunnelPeers puts one client on a WireGuard and on a second tunnel inbound, with its own keys
// and address on each, and returns both peers. The record holds the fields of the first.
func seedTunnelPeers(t *testing.T, email string, second model.Protocol) (ids [2]int, peers [2]model.Client) {
	t.Helper()
	svc := &ClientService{}
	protocols := [2]model.Protocol{model.WireGuard, second}
	addresses := [2]string{"10.10.151.5/32", "10.8.1.5/32"}
	for i := range protocols {
		priv, pub := wgTestKeypair(t, byte(0x11*(i+1)))
		psk, _ := wgTestKeypair(t, byte(0x51+i))
		keepAlive := model.KeepAliveValue(strconv.Itoa(20 + i))
		peers[i] = model.Client{
			Email: email, SubID: "sub-" + email, Enable: true, KeepAlive: &keepAlive,
			PrivateKey: priv, PublicKey: pub, PreSharedKey: psk, AllowedIPs: []string{addresses[i]},
		}
		ib := mkInbound(t, 51861+i, protocols[i], clientsSettings(t, peers[i:i+1]))
		if err := svc.SyncInbound(nil, ib.Id, peers[i:i+1]); err != nil {
			t.Fatalf("seed linkage: %v", err)
		}
		ids[i] = ib.Id
	}
	if rec := lookupClientRecord(t, email); rec.PrivateKey != peers[0].PrivateKey || rec.PreSharedKey != peers[0].PreSharedKey {
		t.Fatalf("seed: the record must hold the peer of the first inbound, got %+v", rec)
	}
	return ids, peers
}

func peerFields(c model.Client) string {
	keepAlive := "unset"
	if c.KeepAlive != nil {
		keepAlive = string(*c.KeepAlive)
	}
	return fmt.Sprintf("%s|%s|%s|%v|%s", c.PrivateKey, c.PublicKey, c.PreSharedKey, c.AllowedIPs, keepAlive)
}

// The edit form sends the peer fields of the client record with every save.
func TestUnrelatedEditKeepsThePeerOfEachTunnelInbound(t *testing.T) {
	for _, second := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		for _, byInbound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s byInbound=%t", second, byInbound), func(t *testing.T) {
				setupBulkDB(t)
				const email = "own@peers"
				ids, peers := seedTunnelPeers(t, email, second)
				edit := peers[0]
				edit.Comment = "renamed"
				if byInbound {
					edit.AllowedIPsByInbound = map[int][]string{ids[0]: peers[0].AllowedIPs, ids[1]: peers[1].AllowedIPs}
				}
				if _, err := (&ClientService{}).Update(&InboundService{}, lookupClientRecord(t, email).Id, edit, 0); err != nil {
					t.Fatalf("Update: %v", err)
				}
				for i, id := range ids {
					got := inboundClientByEmail(t, id, email)
					if peerFields(got) != peerFields(peers[i]) {
						t.Errorf("inbound %d peer = %s, want %s", id, peerFields(got), peerFields(peers[i]))
					}
					if got.Comment != "renamed" {
						t.Errorf("inbound %d comment = %q, want the edit", id, got.Comment)
					}
				}
			})
		}
	}
}

// A field the caller did change is meant for the client, so every tunnel inbound takes it.
func TestChangedPeerFieldsReachEveryTunnelInbound(t *testing.T) {
	for _, second := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		t.Run(string(second), func(t *testing.T) {
			setupBulkDB(t)
			const email = "rotated@peers"
			ids, peers := seedTunnelPeers(t, email, second)
			newPriv, newPub := wgTestKeypair(t, 0x66)
			newPSK, _ := wgTestKeypair(t, 0x77)
			keepAlive := model.KeepAliveValue("7")
			edit := peers[0]
			edit.PrivateKey, edit.PublicKey, edit.PreSharedKey, edit.KeepAlive = newPriv, newPub, newPSK, &keepAlive
			if _, err := (&ClientService{}).Update(&InboundService{}, lookupClientRecord(t, email).Id, edit, 0); err != nil {
				t.Fatalf("Update: %v", err)
			}
			for i, id := range ids {
				want := peers[i]
				want.PrivateKey, want.PublicKey, want.PreSharedKey, want.KeepAlive = newPriv, newPub, newPSK, &keepAlive
				if got := inboundClientByEmail(t, id, email); peerFields(got) != peerFields(want) {
					t.Errorf("inbound %d peer = %s, want %s", id, peerFields(got), peerFields(want))
				}
			}
		})
	}
}

// One address cannot belong to two peers, and nothing says which of them is meant.
func TestSharedAddressEditOnSeveralTunnelInboundsIsRefused(t *testing.T) {
	setupBulkDB(t)
	const email = "address@peers"
	ids, peers := seedTunnelPeers(t, email, model.WireGuard)
	svc, recID := &ClientService{}, lookupClientRecord(t, email).Id

	edit := peers[0]
	edit.AllowedIPs = []string{"10.10.151.77/32"}
	if _, err := svc.Update(&InboundService{}, recID, edit, 0); err == nil || !strings.Contains(err.Error(), "allowedIPsByInbound") {
		t.Fatalf("Update error = %v, want one that names allowedIPsByInbound", err)
	}

	edit.AllowedIPsByInbound = map[int][]string{ids[0]: edit.AllowedIPs}
	if _, err := svc.Update(&InboundService{}, recID, edit, 0); err != nil {
		t.Fatalf("Update by inbound: %v", err)
	}
	if got := inboundClientByEmail(t, ids[0], email).AllowedIPs; !reflect.DeepEqual(got, edit.AllowedIPs) {
		t.Errorf("first inbound address = %v, want %v", got, edit.AllowedIPs)
	}
	if got := inboundClientByEmail(t, ids[1], email).AllowedIPs; !reflect.DeepEqual(got, peers[1].AllowedIPs) {
		t.Errorf("second inbound address = %v, want its own %v", got, peers[1].AllowedIPs)
	}
}

// An omitted key keeps the preshared key and an explicit empty one removes it.
func TestUpdateByEmailPreSharedKeyPresence(t *testing.T) {
	for _, attached := range []bool{true, false} {
		for _, tc := range []struct {
			name, body string
			removed    bool
		}{
			{"omitted", `{"comment":"edited"}`, false},
			{"explicit empty", `{"comment":"edited","preSharedKey":""}`, true},
		} {
			t.Run(fmt.Sprintf("%s attached=%t", tc.name, attached), func(t *testing.T) {
				setupBulkDB(t)
				const email = "psk@peer"
				priv, pub := wgTestKeypair(t, 0x31)
				psk, _ := wgTestKeypair(t, 0x32)
				peer := model.Client{Email: email, SubID: "sub-psk", Enable: true, PrivateKey: priv, PublicKey: pub, PreSharedKey: psk, AllowedIPs: []string{"10.10.151.5/32"}}
				ib := mkInbound(t, 51871, model.WireGuard, clientsSettings(t, []model.Client{peer}))
				if err := (&ClientService{}).SyncInbound(nil, ib.Id, []model.Client{peer}); err != nil {
					t.Fatalf("seed linkage: %v", err)
				}
				if !attached {
					if _, err := (&ClientService{}).Detach(&InboundService{}, lookupClientRecord(t, email).Id, []int{ib.Id}); err != nil {
						t.Fatalf("Detach: %v", err)
					}
				}
				updateByEmailJSON(t, &ClientService{}, email, tc.body)

				want := psk
				if tc.removed {
					want = ""
				}
				if rec := lookupClientRecord(t, email); rec.PreSharedKey != want || rec.Comment != "edited" {
					t.Errorf("record preSharedKey %q comment %q, want %q and the edit", rec.PreSharedKey, rec.Comment, want)
				}
				if attached {
					if got := inboundClientByEmail(t, ib.Id, email).PreSharedKey; got != want {
						t.Errorf("inbound preSharedKey = %q, want %q", got, want)
					}
				}
			})
		}
	}
}

// A master sends the whole peer, so a peer without a preshared key means there is none.
func TestMasterPushRemovesPreSharedKey(t *testing.T) {
	setupBulkDB(t)
	const email = "psk@pushed"
	ids, peers := seedTunnelPeers(t, email, model.WireGuard)
	svc := &ClientService{FromNodeSync: true, MasterGuid: "master"}
	pushed := peers[1]
	pushed.PreSharedKey = ""
	keys := []string{"email", "subId", "enable", "privateKey", "publicKey", "allowedIPs", "keepAlive"}
	if _, err := svc.UpdateByEmailClient(&InboundService{}, email, pushed, 0, keys, ids[1]); err != nil {
		t.Fatalf("UpdateByEmailClient: %v", err)
	}
	if got := inboundClientByEmail(t, ids[1], email); got.PreSharedKey != "" || got.PrivateKey != peers[1].PrivateKey {
		t.Errorf("pushed inbound peer = %s, want no preshared key", peerFields(got))
	}
	if got := inboundClientByEmail(t, ids[0], email); peerFields(got) != peerFields(peers[0]) {
		t.Errorf("other inbound peer = %s, want it unchanged", peerFields(got))
	}
}

func TestUpdateRefusesInboundsTheClientIsNotOn(t *testing.T) {
	setupBulkDB(t)
	client, inbounds := seedLimitedClient(t, "elsewhere@update", 40050, 1)
	other := mkInbound(t, 40052, model.VLESS, `{"clients":[]}`)
	before := lookupClientRecord(t, client.Email)
	client.TotalGB = 5
	_, err := (&ClientService{}).Update(&InboundService{}, before.Id, client, 0, other.Id)
	if !errors.Is(err, ErrClientNotInInbound) {
		t.Fatalf("Update error = %v, want ErrClientNotInInbound", err)
	}
	if after := lookupClientRecord(t, client.Email); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused update changed the record: total %d, want %d", after.TotalGB, before.TotalGB)
	}
	var ib model.Inbound
	if err := database.GetDB().First(&ib, inbounds[0].Id).Error; err != nil || ib.Settings != inbounds[0].Settings {
		t.Errorf("a refused update changed the inbound (err %v)", err)
	}
}

// Nodes up to v3.13.5 keep a preshared key the update of one client leaves out, so the whole
// inbound has to follow: the tunnel would fail on a key only the node still has.
func TestRemovedPreSharedKeyReachesANodeThatKeepsIt(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	useTestRuntimeManager(t)
	const email = "psk@node"
	priv, pub := wgTestKeypair(t, 0x31)
	psk, _ := wgTestKeypair(t, 0x32)
	peer := model.Client{Email: email, SubID: "sub-psk", Enable: true, PrivateKey: priv, PublicKey: pub, PreSharedKey: psk, AllowedIPs: []string{"10.10.151.5/32"}}
	fake := newFakeNodeHTTP(t)
	ib := realNodeInbound(t, fake, 53400, []model.Client{peer})
	db := database.GetDB()
	if err := db.Model(ib).Update("protocol", model.WireGuard).Error; err != nil {
		t.Fatal(err)
	}
	reconcile := func() string {
		t.Helper()
		var node model.Node
		if err := db.First(&node, *ib.NodeID).Error; err != nil {
			t.Fatal(err)
		}
		remote, err := runtime.GetManager().RemoteFor(&node)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&InboundService{}).ReconcileNode(t.Context(), remote, &node); err != nil {
			t.Fatal(err)
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if len(fake.updates) == 0 {
			t.Fatal("the node never received the inbound")
		}
		return fake.updates[len(fake.updates)-1].Get("settings")
	}
	if delivered := reconcile(); !strings.Contains(delivered, psk) {
		t.Fatalf("seed: the node holds %s, want the preshared key in it", delivered)
	}

	updateByEmailJSON(t, &ClientService{}, email, `{"preSharedKey":""}`)
	if got := fake.hitCount("/clients/update/"); got != 1 {
		t.Fatalf("client updates sent to the node = %d, want 1", got)
	}
	if delivered := reconcile(); strings.Contains(delivered, psk) {
		t.Errorf("the node was left with %s, want the preshared key gone", delivered)
	}
}

// A new key reaches every tunnel inbound or none: with one of them done, the record holds the new key, and the
// next save would take it for the unchanged one.
func TestAPeerEditOneTunnelRefusesCanBeSavedAgain(t *testing.T) {
	for _, second := range []model.Protocol{model.WireGuard, model.AmneziaWG} {
		t.Run(string(second), func(t *testing.T) {
			setupBulkDB(t)
			const email = "refused@peers"
			ids, peers := seedTunnelPeers(t, email, second)
			priv, pub := wgTestKeypair(t, 0x23)
			other := model.Client{Email: "other@peers", SubID: "sub-other", Enable: true, PrivateKey: priv, PublicKey: pub, AllowedIPs: []string{"10.9.0.9/32"}}
			third := mkInbound(t, 51871, model.WireGuard, clientsSettings(t, []model.Client{other}))
			svc := &ClientService{}
			if err := svc.SyncInbound(nil, third.Id, []model.Client{other}); err != nil {
				t.Fatal(err)
			}

			newPriv, newPub := wgTestKeypair(t, 0x66)
			newPSK, _ := wgTestKeypair(t, 0x77)
			save := func(address string) error {
				_, err := svc.UpdateByEmailJSON(&InboundService{}, email, fmt.Appendf(nil,
					`{"privateKey":%q,"publicKey":%q,"preSharedKey":%q,"keepAlive":7,"comment":"edited","allowedIPsByInbound":{"%d":[%q]}}`,
					newPriv, newPub, newPSK, ids[1], address))
				return err
			}
			if err := save("10.9.0.9/32"); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("inbound %d:", ids[1])) {
				t.Fatalf("save error = %v, want one that names inbound %d", err, ids[1])
			}
			for i, id := range ids {
				if got := inboundClientByEmail(t, id, email); peerFields(got) != peerFields(peers[i]) || got.Comment != "" {
					t.Errorf("after the refusal inbound %d has %s and comment %q, want the peer it had", id, peerFields(got), got.Comment)
				}
			}
			if err := save("10.8.1.77/32"); err != nil {
				t.Fatal(err)
			}
			keepAlive := model.KeepAliveValue("7")
			for i, address := range []string{peers[0].AllowedIPs[0], "10.8.1.77/32"} {
				want := model.Client{PrivateKey: newPriv, PublicKey: newPub, PreSharedKey: newPSK, KeepAlive: &keepAlive, AllowedIPs: []string{address}}
				if got := inboundClientByEmail(t, ids[i], email); peerFields(got) != peerFields(want) {
					t.Errorf("after the second save inbound %d has %s, want %s", ids[i], peerFields(got), peerFields(want))
				}
			}
		})
	}
}

// The record mirrors one tunnel, so for an edit of the other it says nothing about what is unchanged there.
func TestAnEditOfOneTunnelWritesWhatItSends(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		onlyRecord bool
		want       func(own, record model.Client) model.Client
	}{
		{"the keepalive of the record", `{"keepAlive":20}`, false, func(own, record model.Client) model.Client {
			own.KeepAlive = record.KeepAlive
			return own
		}},
		{"the preshared key of the record", `{"preSharedKey":"RECORD"}`, false, func(own, record model.Client) model.Client {
			own.PreSharedKey = record.PreSharedKey
			return own
		}},
		{"nothing of the peer", `{"comment":"edited"}`, false, func(own, _ model.Client) model.Client { return own }},
		{"the record itself named too", `{"keepAlive":20,"preSharedKey":"RECORD"}`, true, func(own, _ model.Client) model.Client { return own }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			const email = "limited@peers"
			ids, peers := seedTunnelPeers(t, email, model.WireGuard)
			filter := []int{ids[1]}
			if tc.onlyRecord {
				filter = append(filter, clientWithoutInbounds)
			}
			body := strings.ReplaceAll(tc.body, "RECORD", peers[0].PreSharedKey)
			if _, err := (&ClientService{}).UpdateByEmailJSON(&InboundService{}, email, []byte(body), filter...); err != nil {
				t.Fatal(err)
			}
			if got, want := inboundClientByEmail(t, ids[1], email), tc.want(peers[1], peers[0]); peerFields(got) != peerFields(want) {
				t.Errorf("the named inbound has %s, want %s", peerFields(got), peerFields(want))
			}
			if got := inboundClientByEmail(t, ids[0], email); peerFields(got) != peerFields(peers[0]) {
				t.Errorf("the other inbound has %s, want its own %s", peerFields(got), peerFields(peers[0]))
			}
		})
	}
}

// A preshared key only the second tunnel has can be removed there, although the record has none.
func TestAnEditOfOneTunnelRemovesItsOwnPreSharedKey(t *testing.T) {
	setupBulkDB(t)
	const email = "unshared@peers"
	ids, _ := seedTunnelPeers(t, email, model.WireGuard)
	svc := &ClientService{}
	for _, id := range ids {
		if _, err := svc.UpdateByEmailJSON(&InboundService{}, email, []byte(`{"preSharedKey":""}`), id); err != nil {
			t.Fatal(err)
		}
		if got := inboundClientByEmail(t, id, email).PreSharedKey; got != "" {
			t.Errorf("inbound %d still has the preshared key %q", id, got)
		}
	}
}

// An inbound that an edit does not name has to follow the record the core is built from, and keep what it has
// of its own. Else the core serves the old value, and the next save of that inbound brings it back.
func TestAnEditReachesTheInboundItDoesNotName(t *testing.T) {
	const email, oldID, newID = "unnamed@x", "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	const vision = "xtls-rprx-vision"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	for _, tc := range []struct {
		name, body     string
		startsOff      bool
		itself, other  bool
		on             bool
		id             string
		removed, added int
	}{
		{"the client switched off", `{"enable":false}`, false, true, false, false, oldID, 1, 0},
		{"the client and another inbound switched off", `{"enable":false}`, false, true, true, false, oldID, 2, 0},
		{"another inbound switched off", `{"enable":false}`, false, false, true, false, oldID, 2, 0},
		{"the client switched on", `{"enable":true}`, true, true, false, true, oldID, 0, 1},
		{"another inbound switched on", `{"enable":true}`, true, false, true, true, oldID, 0, 2},
		{"a new UUID for the client", `{"id":"` + newID + `"}`, false, true, false, true, newID, 1, 1},
		{"a new UUID for another inbound", `{"id":"` + newID + `"}`, false, false, true, true, newID, 2, 2},
		{"a flow and a quota for the client", `{"flow":"","totalGB":5000}`, false, true, false, true, oldID, 0, 0},
		{"a flow and a quota for another inbound", `{"flow":"","totalGB":5000}`, false, false, true, true, oldID, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			core := &recordingBatchRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(core)
			unnamed := mkInboundStream(t, 51871, model.VLESS, `{"decryption":"none","clients":[]}`, `{"network":"tcp","security":"reality"}`)
			ids, filter := []int{unnamed.Id}, []int(nil)
			if tc.itself {
				filter = append(filter, clientWithoutInbounds)
			}
			if tc.other {
				other := mkInbound(t, 51872, model.VLESS, `{"decryption":"none","clients":[]}`)
				ids, filter = append(ids, other.Id), append(filter, other.Id)
			}
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client: model.Client{Email: email, ID: oldID, SubID: "sub-unnamed", Flow: vision, Enable: true}, InboundIds: ids,
			}); err != nil {
				t.Fatal(err)
			}
			if tc.startsOff {
				if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"enable":false}`)); err != nil {
					t.Fatal(err)
				}
			}
			core.resetCounts()
			if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(tc.body), filter...); err != nil {
				t.Fatal(err)
			}
			got, record := inboundClientByEmail(t, unnamed.Id, email), lookupClientRecord(t, email)
			if got.Enable != tc.on || got.ID != tc.id || got.Flow != vision {
				t.Errorf("the inbound has on %t, UUID %s, flow %q; want %t, %s, %q", got.Enable, got.ID, got.Flow, tc.on, tc.id, vision)
			}
			if record.Enable != got.Enable || record.UUID != got.ID || record.TotalGB != got.TotalGB {
				t.Errorf("the record has on %t, UUID %s, quota %d, the inbound %t, %s, %d", record.Enable, record.UUID, record.TotalGB, got.Enable, got.ID, got.TotalGB)
			}
			if len(core.removedEmails) != tc.removed || len(core.addedEmails) != tc.added {
				t.Errorf("the core lost %v and got %v, want %d and %d", core.removedEmails, core.addedEmails, tc.removed, tc.added)
			}
		})
	}
}

func TestAnEditLeavesThePeersItDoesNotName(t *testing.T) {
	for name, itself := range map[string][]int{"with the client itself": {clientWithoutInbounds}, "without it": nil} {
		t.Run(name, func(t *testing.T) {
			setupBulkDB(t)
			const email = "unnamed@peers"
			ids, peers := seedTunnelPeers(t, email, model.AmneziaWG)
			priv, pub := wgTestKeypair(t, 0x71)
			body := fmt.Sprintf(`{"totalGB":5000,"privateKey":%q,"publicKey":%q,"preSharedKey":"","keepAlive":"20-30","allowedIPsByInbound":{"%d":["10.10.151.9/32"],"%d":["10.8.1.9/32"]}}`,
				priv, pub, ids[0], ids[1])
			if _, err := (&ClientService{}).UpdateByEmailJSON(&InboundService{}, email, []byte(body), append(itself, ids[1])...); err != nil {
				t.Fatal(err)
			}
			keepAlive := model.KeepAliveValue("20-30")
			for i, want := range []model.Client{peers[0], {PrivateKey: priv, PublicKey: pub, AllowedIPs: []string{"10.8.1.9/32"}, KeepAlive: &keepAlive}} {
				if got := inboundClientByEmail(t, ids[i], email); peerFields(got) != peerFields(want) || got.TotalGB != 5000 {
					t.Errorf("inbound %d has %s and quota %d, want %s and 5000", ids[i], peerFields(got), got.TotalGB, peerFields(want))
				}
			}
		})
	}
}

// A Shadowsocks 2022 inbound has a key of its own next to the password of the client.
func TestAnEditLeavesAnInboundItDoesNotNameItsOwnPassword(t *testing.T) {
	for name, itself := range map[string][]int{"with the client itself": {clientWithoutInbounds}, "without it": nil} {
		t.Run(name, func(t *testing.T) {
			setupBulkDB(t)
			const email = "unnamed@keys"
			svc, inboundSvc := &ClientService{}, &InboundService{}
			trojan := mkInbound(t, 51874, model.Trojan, `{"clients":[]}`)
			keyed := mkInbound(t, 51875, model.Shadowsocks, `{"method":"2022-blake3-aes-128-gcm","password":"MTIzNDU2Nzg5MDEyMzQ1Ng==","clients":[]}`)
			if _, err := svc.Create(inboundSvc, &ClientCreatePayload{
				Client: model.Client{Email: email, SubID: "sub-keys", Password: "first", Enable: true}, InboundIds: []int{trojan.Id, keyed.Id},
			}); err != nil {
				t.Fatal(err)
			}
			own := inboundClientByEmail(t, keyed.Id, email).Password
			if _, err := svc.UpdateByEmailJSON(inboundSvc, email, []byte(`{"password":"second","totalGB":5000}`), append(itself, trojan.Id)...); err != nil {
				t.Fatal(err)
			}
			if got := inboundClientByEmail(t, trojan.Id, email).Password; got != "second" {
				t.Errorf("the named inbound has the password %q, want %q", got, "second")
			}
			got := inboundClientByEmail(t, keyed.Id, email)
			if got.Password != own || !validShadowsocksClientKey("2022-blake3-aes-128-gcm", got.Password) || got.TotalGB != 5000 {
				t.Errorf("the other inbound has the key %q and quota %d, want its own %q and 5000", got.Password, got.TotalGB, own)
			}
		})
	}
}

// A master sends each inbound of a client its own edit, so one of them says nothing about the next.
func TestMasterPushForOneInboundLeavesTheOthers(t *testing.T) {
	setupBulkDB(t)
	client, inbounds := seedLimitedClient(t, "one@pushed", 51876, 2)
	svc := &ClientService{FromNodeSync: true, MasterGuid: "master"}
	pushed := client
	pushed.TotalGB = 5000
	if _, err := svc.UpdateByEmailClient(&InboundService{}, client.Email, pushed, 0, []string{"email", "subId", "enable", "id", "totalGB"}, inbounds[1].Id); err != nil {
		t.Fatal(err)
	}
	if got := inboundClientByEmail(t, inbounds[1].Id, client.Email).TotalGB; got != 5000 {
		t.Errorf("the pushed inbound has quota %d, want 5000", got)
	}
	var other model.Inbound
	if err := database.GetDB().First(&other, inbounds[0].Id).Error; err != nil || other.Settings != inbounds[0].Settings {
		t.Errorf("the push rewrote the other inbound to %s (err %v)", other.Settings, err)
	}
}
