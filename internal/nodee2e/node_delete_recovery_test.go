package nodee2e

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodeBoundDeleteRecoversLiveRemnantAcrossUpgrade(t *testing.T) {
	current := panelBinary(t)
	legacy := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if legacy == "" || os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires the baseline panel and Xray binaries")
	}
	const email = "runtime-only-e2e"
	node := newPanel(t, legacy, "upgraded-receiver")
	target := newPayloadTarget(t)
	node.allowFixturePayload(target.Listener.Addr().(*net.TCPAddr).Port)
	token := node.mintToken("recovery-link", "node-sync")
	node.start()
	port := freePort(t)
	var inbound inboundView
	if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("runtime-remnant", port, nil)), &inbound); err != nil {
		t.Fatal(err)
	}
	var legacyInbound inboundView
	if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("legacy-residue", freePort(t), nil)), &legacyInbound); err != nil {
		t.Fatal(err)
	}
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": vlessClient(email), "inboundIds": []int{inbound.Id}})
	node.call(http.MethodPost, "/panel/api/clients/"+email+"/detach", map[string]any{"inboundIds": []int{inbound.Id}})
	var payload struct{ Client model.ClientRecord }
	if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Client.ClientDeleteIdentity() == "" {
		t.Fatal("old panel did not persist portable identity evidence")
	}
	node.stop()
	node.upgrade(current)
	node.start()
	api := &xray.XrayAPI{}
	if err := api.Init(node.corePort); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	eventually(t, settleTimeout, "upgraded node starts the existing Xray handler", func() (bool, string) {
		present, err := api.HasInboundUser(t.Context(), email)
		return err == nil && !present, fmt.Sprint(err)
	})
	if err := api.AddUser("vless", inbound.Tag, map[string]any{"email": email, "id": payload.Client.UUID}); err != nil {
		t.Fatal(err)
	}
	tunnel, err := json.Marshal(map[string]any{
		"tag": "unrelated-live-tunnel", "listen": "127.0.0.1", "port": freePort(t), "protocol": "tunnel",
		"settings": map[string]any{"rewriteAddress": "127.0.0.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.AddInbound(tunnel); err != nil {
		t.Fatal(err)
	}
	probeVLESSPayload(t, port, payload.Client.UUID, target)
	peer := runtime.NewRemote(&model.Node{
		Name: "upgrade-replay", Scheme: "http", Address: "127.0.0.1", Port: node.port,
		BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
	}, nil)
	id, version, err := peer.BindClientDelete(t.Context(), email, payload.Client.ClientDeleteIdentity())
	if err != nil || id != payload.Client.Id || version == "" {
		t.Fatalf("bind the persisted receiver row: record=%d err=%v", id, err)
	}
	// A settings-only entry with a different creation identity blocks cleanup while the original live user persists.
	setFixtureInboundSettings(node, legacyInbound.Id, `{"decryption":"none","clients":[{"email":"runtime-only-e2e","created_at":1}]}`)
	outcome, err := peer.DeleteBoundClient(t.Context(), email, version, id)
	if err != nil || !outcome.DownstreamPending || outcome.DeletePendingReason != runtime.DeleteLegacyMembership {
		t.Fatalf("legacy membership should retain a typed pending result: %+v %v", outcome, err)
	}
	if gotID, gotVersion, err := peer.BindClientDelete(t.Context(), email, payload.Client.ClientDeleteIdentity()); err != nil || gotID != id || gotVersion != version {
		t.Fatalf("blocked cleanup lost the binding: record=%d err=%v", gotID, err)
	}
	if present, err := api.HasInboundUser(t.Context(), email); err != nil || !present {
		t.Fatalf("blocked cleanup touched the orphan: present=%v err=%v", present, err)
	}
	setFixtureInboundSettings(node, legacyInbound.Id, `{"decryption":"none","clients":[]}`)
	eventually(t, settleTimeout, "bound delete removes the runtime-only user", func() (bool, string) {
		outcome, err := peer.DeleteBoundClient(t.Context(), email, version, id)
		present, verifyErr := api.HasInboundUser(t.Context(), email)
		return err == nil && !outcome.DownstreamPending && verifyErr == nil && !present,
			fmt.Sprintf("pending=%v present=%v delete=%v verify=%v", outcome.DownstreamPending, present, err, verifyErr)
	})
	const ordinaryEmail = "ordinary-bound-e2e"
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": vlessClient(ordinaryEmail), "inboundIds": []int{inbound.Id}})
	var ordinary struct{ Client model.ClientRecord }
	if err := json.Unmarshal(node.call(http.MethodGet, "/panel/api/clients/get/"+ordinaryEmail, nil), &ordinary); err != nil {
		t.Fatal(err)
	}
	ordinaryID, ordinaryVersion, err := peer.BindClientDelete(t.Context(), ordinaryEmail, ordinary.Client.ClientDeleteIdentity())
	if err != nil || ordinaryID == 0 || ordinaryVersion == "" {
		t.Fatalf("normal deletion did not bind: %d %v", ordinaryID, err)
	}
	eventually(t, 2*settleTimeout, "an unrelated live tunnel does not block a normal bound delete", func() (bool, string) {
		outcome, err := peer.DeleteBoundClient(t.Context(), ordinaryEmail, ordinaryVersion, ordinaryID)
		return err == nil && !outcome.DownstreamPending, fmt.Sprintf("%+v %v", outcome, err)
	})
	node.stop()
	node.start()
	eventually(t, settleTimeout, "the original binding remains safe to replay after restart", func() (bool, string) {
		outcome, err := peer.DeleteBoundClient(t.Context(), email, version, id)
		return err == nil && !outcome.DownstreamPending, fmt.Sprint(err)
	})
	node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": vlessClient(email), "inboundIds": []int{inbound.Id}})
	if _, err := peer.DeleteBoundClient(t.Context(), email, version, id); err == nil {
		t.Fatal("the original binding deleted or acknowledged a recreated client")
	}
	if got, ok := node.inboundOnPort(port); !ok || got.client(email) == nil {
		t.Fatal("the recreated client disappeared from the receiver")
	}
}

const proxyPayloadSize = 32 * 1024

func newPayloadTarget(t *testing.T) *httptest.Server {
	t.Helper()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), proxyPayloadSize))
	}))
	t.Cleanup(target.Close)
	return target
}

// Dial the test inbound directly to avoid another proxy process between the payload and the receiver.
func probeVLESSPayload(t *testing.T, port int, credential string, target *httptest.Server) {
	t.Helper()
	if _, err := measureVLESSPayload(port, credential, target); err != nil {
		t.Fatal(err)
	}
}

type payloadBytes struct{ up, down int64 }

func measureVLESSPayload(port int, credential string, target *httptest.Server) (payloadBytes, error) {
	id, err := uuid.Parse(credential)
	if err != nil {
		return payloadBytes{}, err
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		return payloadBytes{}, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return payloadBytes{}, err
	}
	request := append([]byte{0}, id[:]...)
	request = append(request, 0, 1) // no addons, TCP command
	request = binary.BigEndian.AppendUint16(request, uint16(target.Listener.Addr().(*net.TCPAddr).Port))
	request = append(request, 1, 127, 0, 0, 1) // IPv4 destination
	const payload = "GET / HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"
	request = append(request, payload...)
	if _, err := conn.Write(request); err != nil {
		return payloadBytes{}, err
	}
	reader := bufio.NewReader(conn)
	var header [2]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		return payloadBytes{}, fmt.Errorf("read VLESS response header: %w", err)
	}
	if header != [2]byte{} {
		return payloadBytes{}, fmt.Errorf("unexpected VLESS response header: %v", header)
	}
	wire, err := io.ReadAll(reader)
	if err != nil {
		return payloadBytes{}, err
	}
	response, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(wire)), nil)
	if err != nil {
		return payloadBytes{}, err
	}
	defer response.Body.Close()
	got, err := io.ReadAll(response.Body)
	if err != nil {
		return payloadBytes{}, fmt.Errorf("read proxied response body: %w", err)
	}
	if response.StatusCode != http.StatusOK || !bytes.Equal(got, bytes.Repeat([]byte("x"), proxyPayloadSize)) {
		return payloadBytes{}, fmt.Errorf("unexpected proxy payload status=%d bytes=%d", response.StatusCode, len(got))
	}
	return payloadBytes{up: int64(len(payload)), down: int64(len(wire))}, nil
}

func TestNodePermittedReaddIdentityConvergesAndDeletes(t *testing.T) {
	bin := panelBinary(t)
	if os.Getenv("XUI_NODE_E2E_XRAY_BINARY") == "" {
		t.Skip("requires Xray")
	}

	t.Run("permitted_readd_converges_and_deletes", func(t *testing.T) {
		testNodePermittedReaddConvergesAndDeletes(t, bin)
	})
	t.Run("receiver_older_timestamp_does_not_spread_drift", func(t *testing.T) {
		testNodeReceiverOlderTimestampDoesNotSpreadDrift(t, bin)
	})
	t.Run("quarantined_delete_diagnostics_and_safe_recovery", func(t *testing.T) {
		testNodeQuarantinedDeleteDiagnosticsAndSafeRecovery(t, bin)
	})
	t.Run("scoped_selected_inbound_import_while_quarantined", func(t *testing.T) {
		testNodeScopedSelectedInboundImportWhileQuarantined(t, bin)
	})
}

func testNodePermittedReaddConvergesAndDeletes(t *testing.T, bin string) {
	master := newPanel(t, bin, "readd-master")
	peerA := newPanel(t, bin, "readd-peer-a")
	peerB := newPanel(t, bin, "readd-peer-b")
	tokenA := peerA.mintToken("readd-a", "node-sync")
	tokenB := peerB.mintToken("readd-b", "node-sync")
	peerA.start()
	peerB.start()
	master.start()

	addNode := func(name string, peer *panel, token string) int {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": name, "scheme": "http", "address": "127.0.0.1", "port": peer.port,
			"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
		})
		var created struct {
			Id int `json:"id"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.Id <= 0 {
			t.Fatalf("add node %s: err=%v raw=%s", name, err, raw)
		}
		return created.Id
	}
	nodeAID := addNode("peer-a", peerA, tokenA)
	nodeBID := addNode("peer-b", peerB, tokenB)

	portA, portB := freePort(t), freePort(t)
	var ibA, ibB inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("peer-a-in", portA, &nodeAID)), &ibA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("peer-b-in", portB, &nodeBID)), &ibB); err != nil {
		t.Fatal(err)
	}
	eventually(t, settleTimeout, "both peers receive their inbounds", func() (bool, string) {
		_, okA := peerA.inboundOnPort(portA)
		_, okB := peerB.inboundOnPort(portB)
		return okA && okB, fmt.Sprintf("peerA=%t peerB=%t", okA, okB)
	})

	getRecord := func(p *panel, email string) model.ClientRecord {
		t.Helper()
		var resp struct {
			Client model.ClientRecord `json:"client"`
		}
		if err := json.Unmarshal(p.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &resp); err != nil {
			t.Fatalf("%s get %s: %v", p.name, email, err)
		}
		return resp.Client
	}

	const earlierTs = int64(1700000000000)
	const singleEmail = "readd-single@example.test"
	const bulkEmail = "readd-bulk@example.test"
	for _, spec := range []struct {
		email string
		subID string
	}{
		{singleEmail, "sub-readd-single"},
		{bulkEmail, "sub-readd-bulk"},
	} {
		c := vlessClient(spec.email)
		c["subId"] = spec.subID
		c["created_at"] = earlierTs
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": c, "inboundIds": []int{ibA.Id},
		})
	}
	eventually(t, settleTimeout, "peer A stores both clients with original CreatedAt", func() (bool, string) {
		ib, ok := peerA.inboundOnPort(portA)
		if !ok || ib.client(singleEmail) == nil || ib.client(bulkEmail) == nil {
			return false, "waiting for peer A clients"
		}
		return getRecord(peerA, singleEmail).CreatedAt == earlierTs && getRecord(peerA, bulkEmail).CreatedAt == earlierTs, "checking timestamps"
	})

	// Permitted re-add onto fresh peer B with omitted created_at (single create + bulkCreate).
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": strings.ToUpper(singleEmail), "subId": "sub-readd-single", "enable": true},
		"inboundIds": []int{ibB.Id},
	})
	master.call(http.MethodPost, "/panel/api/clients/bulkCreate", []map[string]any{{
		"client":     map[string]any{"email": bulkEmail, "subId": "sub-readd-bulk", "enable": true},
		"inboundIds": []int{ibB.Id},
	}})

	eventually(t, settleTimeout, "peer B receives both re-added clients", func() (bool, string) {
		ib, ok := peerB.inboundOnPort(portB)
		return ok && ib.client(singleEmail) != nil && ib.client(bulkEmail) != nil, "waiting for peer B"
	})
	for _, email := range []string{singleEmail, bulkEmail} {
		masterRec := getRecord(master, email)
		recA := getRecord(peerA, email)
		recB := getRecord(peerB, email)
		if masterRec.CreatedAt != earlierTs || recA.CreatedAt != earlierTs || recB.CreatedAt != earlierTs {
			t.Fatalf("%s CreatedAt drift: master=%d peerA=%d peerB=%d want=%d",
				email, masterRec.CreatedAt, recA.CreatedAt, recB.CreatedAt, earlierTs)
		}
		if recA.ClientDeleteIdentity() != masterRec.ClientDeleteIdentity() || recB.ClientDeleteIdentity() != masterRec.ClientDeleteIdentity() {
			t.Fatalf("%s delete identity mismatch across peers", email)
		}
	}

	// Capture original identity before permanent deletion for negative safety control below.
	oldRec := getRecord(master, singleEmail)
	oldIdentity := oldRec.ClientDeleteIdentity()

	// Permanently delete single via /clients/del and bulk via /clients/bulkDel.
	master.call(http.MethodPost, "/panel/api/clients/del/"+singleEmail, nil)
	master.call(http.MethodPost, "/panel/api/clients/bulkDel", map[string]any{"emails": []string{bulkEmail}})

	eventually(t, 2*settleTimeout, "both peers remove permanently deleted clients with zero quarantined tickets", func() (bool, string) {
		ibPeerA, okA := peerA.inboundOnPort(portA)
		ibPeerB, okB := peerB.inboundOnPort(portB)
		if !okA || !okB {
			return false, "missing peer inbound"
		}
		if ibPeerA.client(singleEmail) != nil || ibPeerA.client(bulkEmail) != nil ||
			ibPeerB.client(singleEmail) != nil || ibPeerB.client(bulkEmail) != nil {
			return false, "client still present on a peer"
		}
		db, closeDB := master.openDB(true)
		defer closeDB()
		var rows []model.NodePendingClientDelete
		if err := db.Find(&rows).Error; err != nil {
			return false, err.Error()
		}
		for _, row := range rows {
			if row.RecoveryState == "receiver_identity_mismatch" {
				t.Fatalf("unexpected receiver_identity_mismatch quarantine on node %d email %q", row.NodeId, row.Email)
			}
		}
		if len(rows) != 0 {
			return false, fmt.Sprintf("pending=%d", len(rows))
		}
		var dirtyCount int64
		if err := db.Model(&model.Node{}).Where("config_dirty = ?", true).Count(&dirtyCount).Error; err != nil {
			return false, err.Error()
		}
		return dirtyCount == 0, fmt.Sprintf("dirtyNodes=%d", dirtyCount)
	})
	for _, peer := range []*panel{peerA, peerB} {
		api := &xray.XrayAPI{}
		if err := api.Init(peer.corePort); err != nil {
			t.Fatalf("%s XrayAPI init: %v", peer.name, err)
		}
		t.Cleanup(api.Close)
		for _, email := range []string{singleEmail, bulkEmail} {
			present, err := api.HasInboundUser(t.Context(), email)
			if err != nil || present {
				t.Fatalf("%s runtime still holds %s: present=%t err=%v", peer.name, email, present, err)
			}
		}
	}

	// Negative safety control: recreating same email as a new incarnation must reject the old delete identity.
	recreated := vlessClient(singleEmail)
	recreated["subId"] = "sub-readd-single"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": recreated, "inboundIds": []int{ibB.Id},
	})
	eventually(t, settleTimeout, "peer B stores recreated incarnation", func() (bool, string) {
		ib, ok := peerB.inboundOnPort(portB)
		return ok && ib.client(singleEmail) != nil, "waiting for recreated client"
	})
	remoteB := runtime.NewRemote(&model.Node{
		Name: "check-peer-b", Scheme: "http", Address: "127.0.0.1", Port: peerB.port,
		BasePath: "/", ApiToken: tokenB, Enable: true, AllowPrivateAddress: true,
	}, nil)
	if _, _, err := remoteB.BindClientDelete(t.Context(), singleEmail, oldIdentity); !errors.Is(err, runtime.ErrNodeDeleteBindingMismatch) {
		t.Fatalf("stale delete identity on recreated client = %v, want ErrNodeDeleteBindingMismatch", err)
	}
}

func testNodeReceiverOlderTimestampDoesNotSpreadDrift(t *testing.T, bin string) {
	master := newPanel(t, bin, "drift-master")
	peerA := newPanel(t, bin, "drift-peer-a")
	peerB := newPanel(t, bin, "drift-peer-b")
	tokenA := peerA.mintToken("drift-a", "node-sync")
	tokenB := peerB.mintToken("drift-b", "node-sync")
	peerA.start()
	peerB.start()
	master.start()

	getRecord := func(p *panel, email string) model.ClientRecord {
		t.Helper()
		var resp struct {
			Client model.ClientRecord `json:"client"`
		}
		if err := json.Unmarshal(p.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &resp); err != nil {
			t.Fatalf("%s get %s: %v", p.name, email, err)
		}
		return resp.Client
	}

	const (
		olderPeerATs = int64(1600000000000)
		masterTs     = int64(1750000000000)
		email        = "drift-isolated@example.test"
		subID        = "sub-drift-isolated"
	)

	// Independently seed peer A with an older detached ClientRecord (no inbound membership).
	var tmpIb inboundView
	if err := json.Unmarshal(peerA.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("peer-a-tmp", freePort(t), nil)), &tmpIb); err != nil {
		t.Fatal(err)
	}
	seedA := vlessClient(email)
	seedA["subId"] = subID
	seedA["created_at"] = olderPeerATs
	peerA.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": seedA, "inboundIds": []int{tmpIb.Id},
	})
	peerA.call(http.MethodPost, "/panel/api/clients/"+email+"/detach", map[string]any{
		"inboundIds": []int{tmpIb.Id},
	})
	peerA.call(http.MethodPost, "/panel/api/inbounds/del/"+strconv.Itoa(tmpIb.Id), nil)
	if recA := getRecord(peerA, email); recA.CreatedAt != olderPeerATs {
		t.Fatalf("peer A seeded canonical CreatedAt = %d, want %d", recA.CreatedAt, olderPeerATs)
	}

	addNode := func(name string, peer *panel, token string) int {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": name, "scheme": "http", "address": "127.0.0.1", "port": peer.port,
			"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
		})
		var created struct {
			Id int `json:"id"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.Id <= 0 {
			t.Fatalf("add node %s: err=%v raw=%s", name, err, raw)
		}
		return created.Id
	}
	nodeAID := addNode("drift-peer-a", peerA, tokenA)
	nodeBID := addNode("drift-peer-b", peerB, tokenB)

	portA, portB := freePort(t), freePort(t)
	var ibA, ibB inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("drift-a-in", portA, &nodeAID)), &ibA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("drift-b-in", portB, &nodeBID)), &ibB); err != nil {
		t.Fatal(err)
	}
	eventually(t, settleTimeout, "both peers receive managed inbounds", func() (bool, string) {
		_, okA := peerA.inboundOnPort(portA)
		_, okB := peerB.inboundOnPort(portB)
		return okA && okB, fmt.Sprintf("peerA=%t peerB=%t", okA, okB)
	})

	// Create client on master + peer B with newer masterTs, then add to peer A.
	cMaster := vlessClient(email)
	cMaster["subId"] = subID
	cMaster["created_at"] = masterTs
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": cMaster, "inboundIds": []int{ibB.Id},
	})
	eventually(t, settleTimeout, "peer B receives client with masterTs", func() (bool, string) {
		ib, ok := peerB.inboundOnPort(portB)
		if !ok || ib.client(email) == nil {
			return false, "waiting for peer B"
		}
		return getRecord(peerB, email).CreatedAt == masterTs, "checking peer B CreatedAt"
	})

	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client":     map[string]any{"email": email, "subId": subID, "enable": true},
		"inboundIds": []int{ibA.Id},
	})
	eventually(t, settleTimeout, "peer A receives managed membership retaining masterTs", func() (bool, string) {
		ib, ok := peerA.inboundOnPort(portA)
		if !ok {
			return false, "waiting for peer A inbound"
		}
		entry := ib.client(email)
		if entry == nil {
			return false, "waiting for peer A client"
		}
		gotTs, _ := entry["created_at"].(float64)
		if int64(gotTs) != masterTs {
			t.Fatalf("peer A new Settings created_at = %d, want upstream masterTs=%d (older timestamp leaked)", int64(gotTs), masterTs)
		}
		return true, ""
	})

	// Wait for one clean authoritative snapshot poll after peer A stores the membership,
	// then bump peer A traffic and confirm master merges a subsequent clean snapshot too.
	nodeState := func(nodeID int) (int64, bool) {
		var node struct {
			LastHeartbeat int64 `json:"lastHeartbeat"`
			ConfigDirty   bool  `json:"configDirty"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/nodes/get/"+strconv.Itoa(nodeID), nil), &node); err != nil {
			t.Fatalf("get node %d: %v", nodeID, err)
		}
		return node.LastHeartbeat, node.ConfigDirty
	}
	afterPushHB, _ := nodeState(nodeAID)
	eventually(t, settleTimeout, "master finishes initial clean snapshot poll after peer A membership", func() (bool, string) {
		hb, dirty := nodeState(nodeAID)
		return hb > afterPushHB && !dirty, fmt.Sprintf("hb=%d afterPush=%d dirty=%t", hb, afterPushHB, dirty)
	})
	peerA.call(http.MethodPost, "/panel/api/clients/updateTraffic/"+email, map[string]any{"upload": 123, "download": 456})
	eventually(t, settleTimeout, "master observes peer A traffic over clean authoritative snapshot", func() (bool, string) {
		var tr struct {
			Up int64 `json:"up"`
		}
		if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/clients/traffic/"+email, nil), &tr); err != nil {
			return false, err.Error()
		}
		_, dirty := nodeState(nodeAID)
		return tr.Up >= 123 && !dirty, fmt.Sprintf("up=%d dirty=%t", tr.Up, dirty)
	})

	// Master and healthy peer B must retain masterTs; peer A retains its older canonical record.
	if recM := getRecord(master, email); recM.CreatedAt != masterTs {
		t.Fatalf("master canonical CreatedAt drifted to %d, want %d", recM.CreatedAt, masterTs)
	}
	if recB := getRecord(peerB, email); recB.CreatedAt != masterTs {
		t.Fatalf("peer B canonical CreatedAt drifted to %d, want %d", recB.CreatedAt, masterTs)
	}
	if recA := getRecord(peerA, email); recA.CreatedAt != olderPeerATs {
		t.Fatalf("peer A canonical CreatedAt = %d, want preserved older=%d", recA.CreatedAt, olderPeerATs)
	}

	// Permanent deletion on master must succeed cleanly on peer B while unresolved peer A stays refused.
	master.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)
	eventually(t, 2*settleTimeout, "healthy peer B deletes cleanly while unresolved peer A refuses with mismatch", func() (bool, string) {
		ibPeerB, okB := peerB.inboundOnPort(portB)
		if !okB || ibPeerB.client(email) != nil {
			return false, "peer B still holds client"
		}
		db, closeDB := master.openDB(true)
		defer closeDB()
		var rows []model.NodePendingClientDelete
		if err := db.Where("LOWER(email) = ?", strings.ToLower(email)).Find(&rows).Error; err != nil {
			return false, err.Error()
		}
		var peerAMismatch, peerBPending bool
		for _, row := range rows {
			if row.NodeId == nodeBID {
				peerBPending = true
			}
			if row.NodeId == nodeAID && row.RecoveryState == "receiver_identity_mismatch" {
				peerAMismatch = true
			}
		}
		return !peerBPending && peerAMismatch, fmt.Sprintf("peerBPending=%t peerAMismatch=%t rows=%d", peerBPending, peerAMismatch, len(rows))
	})

	// Confirm peer B runtime dropped the user while peer A's older record remained protected.
	apiB := &xray.XrayAPI{}
	if err := apiB.Init(peerB.corePort); err != nil {
		t.Fatalf("peer B XrayAPI init: %v", err)
	}
	t.Cleanup(apiB.Close)
	if present, err := apiB.HasInboundUser(t.Context(), email); err != nil || present {
		t.Fatalf("peer B runtime still holds %s: present=%t err=%v", email, present, err)
	}
	if recA := getRecord(peerA, email); recA.CreatedAt != olderPeerATs {
		t.Fatalf("peer A protected record altered after refused delete: %+v", recA)
	}
}

func testNodeQuarantinedDeleteDiagnosticsAndSafeRecovery(t *testing.T, bin string) {
	master := newPanel(t, bin, "diag-master")
	peerA := newPanel(t, bin, "diag-peer-a")
	peerB := newPanel(t, bin, "diag-peer-b")
	tokenA := peerA.mintToken("diag-a", "node-sync")
	tokenB := peerB.mintToken("diag-b", "node-sync")
	peerA.start()
	peerB.start()
	master.start()

	addNode := func(name string, peer *panel, token string) int {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": name, "scheme": "http", "address": "127.0.0.1", "port": peer.port,
			"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
		})
		var created struct {
			Id int `json:"id"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.Id <= 0 {
			t.Fatalf("add node %s: err=%v raw=%s", name, err, raw)
		}
		return created.Id
	}
	nodeAID := addNode("diag-peer-a", peerA, tokenA)
	nodeBID := addNode("diag-peer-b", peerB, tokenB)

	portA, portB := freePort(t), freePort(t)
	var ibA, ibB inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("diag-a-in", portA, &nodeAID)), &ibA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("diag-b-in", portB, &nodeBID)), &ibB); err != nil {
		t.Fatal(err)
	}
	eventually(t, settleTimeout, "both peers receive managed inbounds", func() (bool, string) {
		_, okA := peerA.inboundOnPort(portA)
		_, okB := peerB.inboundOnPort(portB)
		return okA && okB, fmt.Sprintf("peerA=%t peerB=%t", okA, okB)
	})

	const (
		origEmail   = "diag-orig@example.test"
		attachEmail = "diag-attach@example.test"
		keepEmail   = "diag-keep@example.test"
		olderTs     = int64(1600000000000)
		masterTs    = int64(1750000000000)
	)

	// Seed peer A independently with older detached records for all 3 emails so master deletes quarantine them.
	var tmpIb inboundView
	if err := json.Unmarshal(peerA.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("diag-tmp", freePort(t), nil)), &tmpIb); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []struct{ email, sub string }{
		{origEmail, "sub-diag-orig"},
		{attachEmail, "sub-diag-attach"},
		{keepEmail, "sub-diag-keep"},
	} {
		c := vlessClient(spec.email)
		c["subId"] = spec.sub
		c["created_at"] = olderTs
		peerA.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": c, "inboundIds": []int{tmpIb.Id}})
		peerA.call(http.MethodPost, "/panel/api/clients/"+spec.email+"/detach", map[string]any{"inboundIds": []int{tmpIb.Id}})
	}
	peerA.call(http.MethodPost, "/panel/api/inbounds/del/"+strconv.Itoa(tmpIb.Id), nil)

	// Add all 3 clients on master with newer masterTs on peer A (and origEmail on peer B too), then delete on master.
	for _, spec := range []struct {
		email string
		sub   string
		ibs   []int
	}{
		{origEmail, "sub-diag-orig", []int{ibA.Id, ibB.Id}},
		{attachEmail, "sub-diag-attach", []int{ibA.Id}},
		{keepEmail, "sub-diag-keep", []int{ibA.Id}},
	} {
		c := vlessClient(spec.email)
		c["subId"] = spec.sub
		c["created_at"] = masterTs
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": c, "inboundIds": spec.ibs})
	}
	eventually(t, settleTimeout, "peer A and peer B receive seeded clients", func() (bool, string) {
		pA, okA := peerA.inboundOnPort(portA)
		pB, okB := peerB.inboundOnPort(portB)
		return okA && okB &&
			pA.client(origEmail) != nil && pA.client(attachEmail) != nil && pA.client(keepEmail) != nil &&
			pB.client(origEmail) != nil, "waiting for peers"
	})

	for _, email := range []string{origEmail, attachEmail, keepEmail} {
		master.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)
	}

	type diagPage struct {
		NodeId     int    `json:"nodeId"`
		NextCursor string `json:"nextCursor"`
		HasMore    bool   `json:"hasMore"`
		Items      []struct {
			Email        string `json:"email"`
			Reason       string `json:"reason"`
			BindingStage string `json:"bindingStage"`
		} `json:"items"`
		Summary *struct {
			TotalPending   int64 `json:"totalPending"`
			Quarantined    int64 `json:"quarantined"`
			CountsByReason struct {
				ReceiverIdentityMismatch int64 `json:"receiverIdentityMismatch"`
			} `json:"countsByReason"`
		} `json:"summary"`
	}
	fetchDiag := func(nodeID int, body map[string]any) diagPage {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/pendingDeletes/"+strconv.Itoa(nodeID), body)
		if strings.Contains(string(raw), `"remoteVersion"`) || strings.Contains(string(raw), `"identity"`) {
			t.Fatalf("pendingDeletes leaked sensitive field: %s", raw)
		}
		var page diagPage
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("decode pendingDeletes: %v (%s)", err, raw)
		}
		return page
	}

	// All 3 tickets must appear on peer A diagnostics even with zero master client rows, while peer B settles clean.
	var page1 diagPage
	eventually(t, 2*settleTimeout, "diagnostics exposes all 3 quarantined tickets on peer A and 0 on peer B", func() (bool, string) {
		pA := fetchDiag(nodeAID, map[string]any{"limit": 2})
		pB := fetchDiag(nodeBID, map[string]any{})
		if pA.Summary == nil || pB.Summary == nil {
			return false, "missing summary"
		}
		page1 = pA
		return pA.Summary.TotalPending == 3 && pA.Summary.CountsByReason.ReceiverIdentityMismatch == 3 &&
				len(pA.Items) == 2 && pA.HasMore && pA.NextCursor != "" && pB.Summary.TotalPending == 0,
			fmt.Sprintf("pA=%+v pB=%+v", pA.Summary, pB.Summary)
	})
	page2 := fetchDiag(nodeAID, map[string]any{"afterEmail": page1.NextCursor, "limit": 2, "includeSummary": false})
	if len(page2.Items) != 1 || page2.HasMore || page2.Summary != nil {
		t.Fatalf("diagnostics page 2 = %+v, want 1 item, hasMore=false, summary=nil", page2)
	}

	// Case 1: provably original deleted in peer A's own panel -> next verified probe clears exact ticket.
	peerA.call(http.MethodPost, "/panel/api/clients/del/"+origEmail, nil)
	// Advance only origEmail's retry timer in test DB so scheduled probe runs without waiting 5 minutes.
	{
		db, closeDB := master.openDB(false)
		if err := db.Model(&model.NodePendingClientDelete{}).
			Where("node_id = ? AND email = ?", nodeAID, origEmail).
			Update("last_attempt_at", 0).Error; err != nil {
			closeDB()
			t.Fatal(err)
		}
		closeDB()
	}

	// Case 2: legitimate desired attachment on master supersedes only attachEmail on peer A.
	reattach := vlessClient(attachEmail)
	reattach["subId"] = "sub-diag-attach"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": reattach, "inboundIds": []int{ibA.Id},
	})

	// Verify origEmail and attachEmail clear from diagnostics while unresolved keepEmail remains protected.
	eventually(t, 2*settleTimeout, "verified deletion and desired attach clear their tickets while unresolved replacement stays quarantined", func() (bool, string) {
		pA := fetchDiag(nodeAID, map[string]any{})
		if pA.Summary == nil {
			return false, "missing summary"
		}
		return pA.Summary.TotalPending == 1 && len(pA.Items) == 1 &&
				pA.Items[0].Email == keepEmail && pA.Items[0].Reason == "receiver_identity_mismatch",
			fmt.Sprintf("items=%+v summary=%+v", pA.Items, pA.Summary)
	})
	ibPeerA, ok := peerA.inboundOnPort(portA)
	if !ok || ibPeerA.client(keepEmail) == nil || ibPeerA.client(origEmail) != nil {
		t.Fatalf("peer A final state wrong: ok=%t keep=%v orig=%v", ok, ibPeerA.client(keepEmail), ibPeerA.client(origEmail))
	}
}

func testNodeScopedSelectedInboundImportWhileQuarantined(t *testing.T, bin string) {
	master := newPanel(t, bin, "scoped-master")
	peerA := newPanel(t, bin, "scoped-peer-a")
	peerB := newPanel(t, bin, "scoped-peer-b")
	tokenA := peerA.mintToken("scoped-a", "node-sync")
	tokenB := peerB.mintToken("scoped-b", "node-sync")
	peerA.start()
	peerB.start()
	master.start()

	// Seed peer A locally with inbound A, disjoint populated inbound C, and conflicted inbound D.
	portA, portC, portD := freePort(t), freePort(t), freePort(t)
	var ibARemote, ibCRemote, ibDRemote inboundView
	if err := json.Unmarshal(peerA.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("scoped-a-in", portA, nil)), &ibARemote); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(peerA.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("scoped-c-in", portC, nil)), &ibCRemote); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(peerA.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("scoped-d-in", portD, nil)), &ibDRemote); err != nil {
		t.Fatal(err)
	}

	const (
		qEmail        = "scoped-quarantined@example.test"
		disjointEmail = "scoped-disjoint-c@example.test"
		olderTs       = int64(1600000000000)
		masterTs      = int64(1750000000000)
	)
	// Seed qEmail with older timestamp on peer A (detached from A, attached to D) and disjointEmail on C with nonzero traffic.
	cDisjoint := vlessClient(disjointEmail)
	cDisjoint["subId"] = "sub-scoped-c"
	peerA.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": cDisjoint, "inboundIds": []int{ibCRemote.Id}})
	{
		dbA, closeA := peerA.openDB(false)
		if err := dbA.Model(&xray.ClientTraffic{}).Where("email = ?", disjointEmail).
			Updates(map[string]any{"up": int64(4096), "down": int64(8192)}).Error; err != nil {
			closeA()
			t.Fatal(err)
		}
		if err := dbA.Model(&model.Inbound{}).Where("id = ?", ibCRemote.Id).
			Updates(map[string]any{"up": int64(4096), "down": int64(8192)}).Error; err != nil {
			closeA()
			t.Fatal(err)
		}
		closeA()
	}

	cQuar := vlessClient(qEmail)
	cQuar["subId"] = "sub-scoped-q"
	cQuar["created_at"] = olderTs
	peerA.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": cQuar, "inboundIds": []int{ibDRemote.Id}})

	// Enroll peer A in selected mode with only scoped-a-in, plus healthy peer B in all mode.
	addNode := func(name string, peer *panel, token, mode string, tags []string) int {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
			"name": name, "scheme": "http", "address": "127.0.0.1", "port": peer.port,
			"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
			"inboundSyncMode": mode, "inboundTags": tags,
		})
		var created struct {
			Id int `json:"id"`
		}
		if err := json.Unmarshal(raw, &created); err != nil || created.Id <= 0 {
			t.Fatalf("add node %s: err=%v raw=%s", name, err, raw)
		}
		return created.Id
	}
	nodeAID := addNode("scoped-peer-a", peerA, tokenA, "selected", []string{ibARemote.Tag})
	nodeBID := addNode("scoped-peer-b", peerB, tokenB, "all", []string{})

	// Wait for clean adoption of scoped-a-in on master and healthy peer B.
	var ibAMaster inboundView
	eventually(t, settleTimeout, "master adopts selected scoped-a-in cleanly", func() (bool, string) {
		ib, ok := master.inboundOnPort(portA)
		if ok {
			ibAMaster = ib
		}
		return ok && nodeBID > 0, fmt.Sprintf("ibA=%t", ok)
	})

	// Add qEmail with newer timestamp to master's scoped-a-in, then delete it so peer A quarantines it.
	cMaster := vlessClient(qEmail)
	cMaster["subId"] = "sub-scoped-q"
	cMaster["created_at"] = masterTs
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": cMaster, "inboundIds": []int{ibAMaster.Id}})
	eventually(t, settleTimeout, "peer A receives master client on scoped-a-in", func() (bool, string) {
		ib, ok := peerA.inboundOnPort(portA)
		return ok && ib.client(qEmail) != nil, fmt.Sprintf("ok=%t", ok)
	})
	master.call(http.MethodPost, "/panel/api/clients/del/"+qEmail, nil)

	eventually(t, 2*settleTimeout, "peer A enters quarantined pending delete state", func() (bool, string) {
		raw := master.call(http.MethodPost, "/panel/api/nodes/pendingDeletes/"+strconv.Itoa(nodeAID), map[string]any{})
		var p struct {
			Summary *struct {
				TotalPending   int64 `json:"totalPending"`
				CountsByReason struct {
					ReceiverIdentityMismatch int64 `json:"receiverIdentityMismatch"`
				} `json:"countsByReason"`
			} `json:"summary"`
		}
		if err := json.Unmarshal(raw, &p); err != nil || p.Summary == nil {
			return false, string(raw)
		}
		return p.Summary.TotalPending == 1 && p.Summary.CountsByReason.ReceiverIdentityMismatch == 1, string(raw)
	})

	// Strict-growth selection save adding scoped-c-in and scoped-d-in while node is dirty.
	master.call(http.MethodPost, "/panel/api/nodes/update/"+strconv.Itoa(nodeAID), map[string]any{
		"id": nodeAID, "name": "scoped-peer-a", "scheme": "http", "address": "127.0.0.1", "port": peerA.port,
		"basePath": "/", "enable": true, "allowPrivateAddress": true,
		"inboundSyncMode": "selected", "inboundTags": []string{ibARemote.Tag, ibCRemote.Tag, ibDRemote.Tag},
	})

	// Verify C and D remain unadopted passively while dirty.
	if _, ok := master.inboundOnPort(portC); ok {
		t.Fatal("dirty node passively adopted scoped-c-in before explicit scoped import")
	}

	type importResp struct {
		Outcome          string `json:"outcome"`
		Reason           string `json:"reason"`
		CentralInboundId int    `json:"centralInboundId"`
		ClientCount      int    `json:"clientCount"`
	}
	doImport := func(remoteID int, tag string) importResp {
		t.Helper()
		raw := master.call(http.MethodPost, "/panel/api/nodes/importSelectedInbound/"+strconv.Itoa(nodeAID), map[string]any{
			"remoteInboundId": remoteID,
			"tag":             tag,
		})
		var res importResp
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("decode importSelectedInbound(%s): err=%v raw=%s", tag, err, raw)
		}
		return res
	}

	// Conflicted inbound D (carries quarantined qEmail) must be blocked and not imported.
	resD := doImport(ibDRemote.Id, ibDRemote.Tag)
	if resD.Outcome != "conflict" {
		t.Fatalf("import conflicted D = %+v, want conflict", resD)
	}
	if _, ok := master.inboundOnPort(portD); ok {
		t.Fatal("conflicted inbound D was unexpectedly imported")
	}

	// Disjoint populated inbound C must import durably on first call and return already_present on repeat.
	resC := doImport(ibCRemote.Id, ibCRemote.Tag)
	if resC.Outcome != "imported" || resC.CentralInboundId <= 0 || resC.ClientCount != 1 {
		t.Fatalf("import disjoint C = %+v, want imported with 1 client", resC)
	}
	resC2 := doImport(ibCRemote.Id, ibCRemote.Tag)
	if resC2.Outcome != "already_present" || resC2.CentralInboundId != resC.CentralInboundId {
		t.Fatalf("repeat import C = %+v, want already_present id=%d", resC2, resC.CentralInboundId)
	}

	// Verify C is durably visible with exact nonzero traffic, delivered fingerprint, while dirty/adoptedAt=0/quarantine remain intact.
	{
		dbM, closeM := master.openDB(true)
		var nodeRow model.Node
		if err := dbM.Where("id = ?", nodeAID).First(&nodeRow).Error; err != nil {
			closeM()
			t.Fatal(err)
		}
		if !nodeRow.ConfigDirty || nodeRow.InboundsAdoptedAt != 0 {
			closeM()
			t.Fatalf("node state altered after scoped import: dirty=%t adoptedAt=%d", nodeRow.ConfigDirty, nodeRow.InboundsAdoptedAt)
		}
		var ibRow model.Inbound
		if err := dbM.Where("id = ?", resC.CentralInboundId).First(&ibRow).Error; err != nil || ibRow.NodeDeliveredFp == "" {
			closeM()
			t.Fatalf("adopted inbound C missing delivered fingerprint: %+v err=%v", ibRow, err)
		}
		var tr xray.ClientTraffic
		if err := dbM.Where("email = ?", disjointEmail).First(&tr).Error; err != nil || tr.Up != 4096 || tr.Down != 8192 {
			closeM()
			t.Fatalf("adopted client traffic = %+v err=%v, want 4096/8192", tr, err)
		}
		var pendingCnt int64
		if err := dbM.Model(&model.NodePendingClientDelete{}).Where("node_id = ? AND email = ?", nodeAID, qEmail).Count(&pendingCnt).Error; err != nil || pendingCnt != 1 {
			closeM()
			t.Fatalf("quarantined ticket missing after scoped import: cnt=%d err=%v", pendingCnt, err)
		}
		closeM()
	}

	// Settle quarantined qEmail on peer A and deselect D (keeping A and C), then verify clean convergence without duplicate C or doubled traffic.
	peerA.call(http.MethodPost, "/panel/api/clients/del/"+qEmail, nil)
	master.call(http.MethodPost, "/panel/api/nodes/update/"+strconv.Itoa(nodeAID), map[string]any{
		"id": nodeAID, "name": "scoped-peer-a", "scheme": "http", "address": "127.0.0.1", "port": peerA.port,
		"basePath": "/", "enable": true, "allowPrivateAddress": true,
		"inboundSyncMode": "selected", "inboundTags": []string{ibARemote.Tag, ibCRemote.Tag},
	})
	{
		dbM, closeM := master.openDB(false)
		if err := dbM.Model(&model.NodePendingClientDelete{}).
			Where("node_id = ? AND email = ?", nodeAID, qEmail).
			Update("last_attempt_at", 0).Error; err != nil {
			closeM()
			t.Fatal(err)
		}
		closeM()
	}
	eventually(t, 2*settleTimeout, "after settlement peer A turns clean with single C and exact traffic", func() (bool, string) {
		dbM, closeM := master.openDB(true)
		defer closeM()
		var n model.Node
		if err := dbM.Where("id = ?", nodeAID).First(&n).Error; err != nil {
			return false, err.Error()
		}
		var pending int64
		_ = dbM.Model(&model.NodePendingClientDelete{}).Where("node_id = ?", nodeAID).Count(&pending).Error
		var cCount int64
		_ = dbM.Model(&model.Inbound{}).Where("node_id = ? AND port = ?", nodeAID, portC).Count(&cCount).Error
		var tr xray.ClientTraffic
		_ = dbM.Where("email = ?", disjointEmail).First(&tr).Error
		return !n.ConfigDirty && n.InboundsAdoptedAt > 0 && pending == 0 && cCount == 1 && tr.Up == 4096 && tr.Down == 8192,
			fmt.Sprintf("dirty=%t adoptedAt=%d pending=%d cCount=%d up=%d down=%d", n.ConfigDirty, n.InboundsAdoptedAt, pending, cCount, tr.Up, tr.Down)
	})
}
