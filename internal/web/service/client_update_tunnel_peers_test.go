package service

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

func wgTestKeypair(t *testing.T, seed byte) (priv, pub string) {
	t.Helper()
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed
	}
	priv = base64.StdEncoding.EncodeToString(raw)
	pub, err := wgutil.PublicKeyFromPrivate(priv)
	if err != nil {
		t.Fatalf("derive public key: %v", err)
	}
	return priv, pub
}

func inboundPeer(t *testing.T, inboundSvc *InboundService, ibId int, email string) model.Client {
	t.Helper()
	ib, err := inboundSvc.GetInbound(ibId)
	if err != nil {
		t.Fatalf("GetInbound %d: %v", ibId, err)
	}
	clients, err := inboundSvc.GetClients(ib)
	if err != nil {
		t.Fatalf("GetClients %d: %v", ibId, err)
	}
	for i := range clients {
		if clients[i].Email == email {
			return clients[i]
		}
	}
	t.Fatalf("email %q not found on inbound %d", email, ibId)
	return model.Client{}
}

// A client on several WireGuard inbounds is several independent peers, each
// with its own keypair and tunnel address. The edit form can only carry one
// field set, so a save that broadcasts it leaves every peer but one with keys
// and an address belonging to a different node, breaking those tunnels.
func TestUpdateDoesNotBroadcastPeerCredentialsAcrossTunnelInbounds(t *testing.T) {
	setupBulkDB(t)
	inboundSvc := &InboundService{}
	svc := &ClientService{}

	const email = "multi@wg"
	privA, pubA := wgTestKeypair(t, 0x11)
	privB, pubB := wgTestKeypair(t, 0x22)

	peerA := model.Client{
		Email: email, SubID: "sub-multi", Enable: true,
		PrivateKey: privA, PublicKey: pubA, AllowedIPs: []string{"10.10.151.5/32"},
	}
	peerB := model.Client{
		Email: email, SubID: "sub-multi", Enable: true,
		PrivateKey: privB, PublicKey: pubB, AllowedIPs: []string{"10.10.152.5/32"},
	}

	ibA := mkInbound(t, 51821, model.WireGuard, clientsSettings(t, []model.Client{peerA}))
	if err := svc.SyncInbound(nil, ibA.Id, []model.Client{peerA}); err != nil {
		t.Fatalf("seed inbound A linkage: %v", err)
	}
	ibB := mkInbound(t, 51822, model.WireGuard, clientsSettings(t, []model.Client{peerB}))
	if err := svc.SyncInbound(nil, ibB.Id, []model.Client{peerB}); err != nil {
		t.Fatalf("seed inbound B linkage: %v", err)
	}
	recId := lookupClientRecord(t, email).Id

	// What the client edit form sends: inbound A's peer fields, once, for
	// a save that only meant to change an unrelated field.
	updated := model.Client{
		Email: email, Enable: true, Comment: "renamed",
		PrivateKey: privA, PublicKey: pubA, AllowedIPs: []string{"10.10.151.5/32"},
	}
	if _, err := svc.Update(inboundSvc, recId, updated, 0); err != nil {
		t.Fatalf("Update: %v", err)
	}

	gotB := inboundPeer(t, inboundSvc, ibB.Id, email)
	if gotB.PrivateKey != privB || gotB.PublicKey != pubB {
		t.Fatalf("inbound B peer keys were overwritten with inbound A's: private=%q public=%q", gotB.PrivateKey, gotB.PublicKey)
	}
	if len(gotB.AllowedIPs) != 1 || gotB.AllowedIPs[0] != "10.10.152.5/32" {
		t.Fatalf("inbound B AllowedIPs = %v, want unchanged [10.10.152.5/32]", gotB.AllowedIPs)
	}

	gotA := inboundPeer(t, inboundSvc, ibA.Id, email)
	if gotA.PrivateKey != privA || len(gotA.AllowedIPs) != 1 || gotA.AllowedIPs[0] != "10.10.151.5/32" {
		t.Fatalf("inbound A peer must keep its own values, got %+v", gotA)
	}
}

// wgPeerOnTwoTunnels puts one client on two WireGuard inbounds as two peers. The record holds the first.
func wgPeerOnTwoTunnels(t *testing.T, svc *ClientService, email string) (ids [2]int, peers [2]model.Client) {
	t.Helper()
	for i, seed := range []byte{0x21, 0x41} {
		privateKey, publicKey := wgTestKeypair(t, seed)
		preSharedKey, _ := wgTestKeypair(t, seed+1)
		keepAlive := model.KeepAliveValue([]string{"20", "21"}[i])
		peers[i] = model.Client{
			Email: email, SubID: "sub-two", Enable: true, PrivateKey: privateKey, PublicKey: publicKey,
			PreSharedKey: preSharedKey, KeepAlive: &keepAlive, AllowedIPs: []string{fmt.Sprintf("10.%d.0.5/32", i+1)},
		}
		ids[i] = mkInbound(t, 51830+i, model.WireGuard, clientsSettings(t, peers[i:i+1])).Id
		if err := svc.SyncInbound(nil, ids[i], peers[i:i+1]); err != nil {
			t.Fatal(err)
		}
	}
	return ids, peers
}

func wantPeer(t *testing.T, where string, got, want model.Client) {
	t.Helper()
	if got.PrivateKey != want.PrivateKey || got.PublicKey != want.PublicKey || got.PreSharedKey != want.PreSharedKey ||
		got.KeepAlive == nil || *got.KeepAlive != *want.KeepAlive || !slices.Equal(got.AllowedIPs, want.AllowedIPs) {
		t.Errorf("%s has the peer %+v, want %+v", where, got, want)
	}
}

// TestLeavingATunnelHandsTheRecordToTheOtherPeer: the record kept the keys of the tunnel the client had
// left. The panel showed a config that could not connect, and a save put those keys on the other tunnel.
func TestLeavingATunnelHandsTheRecordToTheOtherPeer(t *testing.T) {
	const email = "two@wg"
	svc, inboundSvc := &ClientService{}, &InboundService{}
	for name, leave := range map[string]func(recID, inboundID int) error{
		"detached": func(recID, inboundID int) error {
			_, err := svc.Detach(inboundSvc, recID, []int{inboundID})
			return err
		},
		"inbound deleted": func(_, inboundID int) error { _, err := inboundSvc.DelInbound(inboundID); return err },
	} {
		t.Run(name, func(t *testing.T) {
			setupBulkDB(t)
			ids, peers := wgPeerOnTwoTunnels(t, svc, email)
			if err := leave(lookupClientRecord(t, email).Id, ids[0]); err != nil {
				t.Fatal(err)
			}
			rec := lookupClientRecord(t, email)
			wantPeer(t, "the record", *rec.ToClient(), peers[1])
			edit := *rec.ToClient()
			edit.Comment = "only the comment"
			if _, err := svc.Update(inboundSvc, rec.Id, edit, 0); err != nil {
				t.Fatal(err)
			}
			wantPeer(t, "the tunnel that is left", inboundPeer(t, inboundSvc, ids[1], email), peers[1])
		})
	}
}

// TestUpdateKeepsThePeerARecordOfAnOlderVersionDoesNotHold: records that still hold the keys of a tunnel
// long left must not write them anywhere on a save that did not change them.
func TestUpdateKeepsThePeerARecordOfAnOlderVersionDoesNotHold(t *testing.T) {
	const email = "stale@wg"
	setupBulkDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	ids, peers := wgPeerOnTwoTunnels(t, svc, email)
	rec := lookupClientRecord(t, email)
	if err := database.GetDB().Where("inbound_id = ?", ids[0]).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	edit := *rec.ToClient()
	edit.Comment = "only the comment"
	if _, err := svc.Update(inboundSvc, rec.Id, edit, 0); err != nil {
		t.Fatal(err)
	}
	wantPeer(t, "the tunnel that is left", inboundPeer(t, inboundSvc, ids[1], email), peers[1])
}

// TestANewPrivateKeyBringsItsPublicKey: the server knows a peer by its public key, so one that stays
// behind locks the client out.
func TestANewPrivateKeyBringsItsPublicKey(t *testing.T) {
	const email = "rekeyed@wg"
	setupBulkDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	oldPrivate, oldPublic := wgTestKeypair(t, 0x21)
	peer := model.Client{Email: email, SubID: "sub-rekeyed", Enable: true, PrivateKey: oldPrivate, PublicKey: oldPublic, AllowedIPs: []string{"10.1.0.5/32"}}
	inbound := mkInbound(t, 51840, model.WireGuard, clientsSettings(t, []model.Client{peer}))
	if err := svc.SyncInbound(nil, inbound.Id, []model.Client{peer}); err != nil {
		t.Fatal(err)
	}
	newPrivate, newPublic := wgTestKeypair(t, 0x77)
	if _, err := svc.UpdateByEmailJSON(inboundSvc, email, fmt.Appendf(nil, `{"privateKey":%q}`, newPrivate)); err != nil {
		t.Fatal(err)
	}
	if got := inboundPeer(t, inboundSvc, inbound.Id, email); got.PrivateKey != newPrivate || got.PublicKey != newPublic {
		t.Errorf("keys = %q and %q, want the new pair %q and %q", got.PrivateKey, got.PublicKey, newPrivate, newPublic)
	}
}
