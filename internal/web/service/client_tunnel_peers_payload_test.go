package service

import (
	"reflect"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// TestClientPayloadNamesThePeerOfEachTunnel: each tunnel inbound has its own peer for a client and the
// record mirrors one of them, so the panel wrote that one's key into the config of every other tunnel.
func TestClientPayloadNamesThePeerOfEachTunnel(t *testing.T) {
	setupBulkDB(t)
	svc, inboundSvc := &ClientService{}, &InboundService{}
	wireguard := mkInbound(t, 51901, model.WireGuard, wgServerSettings())
	amnezia := mkInbound(t, 51902, model.AmneziaWG, awgPlacementSettings)
	tuic := mkInbound(t, 51903, model.TUIC, `{"clients":[]}`)
	shadowsocks := mkInbound(t, 51904, model.Shadowsocks, `{"method":"2022-blake3-aes-256-gcm","password":"`+coreCheckKey+`","network":"tcp","clients":[]}`)
	ids := []int{wireguard.Id, amnezia.Id, tuic.Id, shadowsocks.Id}
	const email = "peers@x"
	res, _, err := svc.BulkCreate(inboundSvc, []ClientCreatePayload{{Client: model.Client{Email: email, SubID: "s-peers", Enable: true, Password: "tuic-secret"}, InboundIds: ids}})
	if err != nil || res.Created != 1 {
		t.Fatalf("BulkCreate = %+v, %v", res, err)
	}
	// An edit on one tunnel alone: its peer gets a preshared key and a keepalive.
	onAmnezia := inboundClientByEmail(t, amnezia.Id, email)
	keepAlive := model.KeepAliveValue("20-30")
	onAmnezia.PreSharedKey, onAmnezia.KeepAlive = coreCheckKey, &keepAlive
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", amnezia.Id).
		Update("settings", `{"server":{"privateKey":"server","publicKey":"server-pub","subnetIp":"10.8.1.0","subnetCidr":24},`+clientsSettings(t, []model.Client{onAmnezia})[1:]).Error; err != nil {
		t.Fatal(err)
	}

	record := lookupClientRecord(t, email)
	payloads, err := svc.BuildClientPayloads(inboundSvc, []*model.ClientRecord{&record})
	if err != nil {
		t.Fatal(err)
	}
	onWireguard := inboundClientByEmail(t, wireguard.Id, email)
	if onWireguard.PrivateKey == onAmnezia.PrivateKey {
		t.Fatal("both tunnels have one key, so the payload cannot tell them apart")
	}
	want := map[int]TunnelPeer{
		wireguard.Id: {PrivateKey: onWireguard.PrivateKey, PublicKey: onWireguard.PublicKey},
		amnezia.Id:   {PrivateKey: onAmnezia.PrivateKey, PublicKey: onAmnezia.PublicKey, PreSharedKey: coreCheckKey, KeepAlive: &keepAlive},
		tuic.Id:      {Password: inboundClientByEmail(t, tuic.Id, email).Password},
	}
	if got := payloads[0].TunnelPeers; !reflect.DeepEqual(got, want) {
		t.Errorf("peers = %+v, want %+v (the record has key %s, password %s)", got, want, record.PrivateKey, record.Password)
	}
}
