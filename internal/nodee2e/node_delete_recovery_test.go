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
	"net/url"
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
	t.Run("historical_earlier_created_at_drift_deletes_cleanly", func(t *testing.T) {
		testNodeHistoricalEarlierCreatedAtDriftDeletesCleanly(t, bin)
	})
	t.Run("offline_subid_edit_before_delete_quarantines_fail_closed", func(t *testing.T) {
		testNodeOfflineSubIDEditBeforeDeleteQuarantinesFailClosed(t, bin)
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
		if strings.Contains(string(raw), `"remoteVersion"`) || strings.Contains(string(raw), `"identity"`) || strings.Contains(string(raw), `"fallbackIdentity"`) {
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

func importInboundForm(p *panel, payload map[string]any) {
	p.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		p.t.Fatalf("%s marshal import: %v", p.name, err)
	}
	form := url.Values{"data": {string(raw)}}
	req, err := http.NewRequest(http.MethodPost, p.url()+"/panel/api/inbounds/import", strings.NewReader(form.Encode()))
	if err != nil {
		p.t.Fatalf("%s request import: %v", p.name, err)
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		p.t.Fatalf("%s post import: %v", p.name, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatalf("%s read import: %v", p.name, err)
	}
	var env envelope
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &env) != nil || !env.Success {
		p.t.Fatalf("%s import failed: status=%d body=%s", p.name, resp.StatusCode, body)
	}
}

func testNodeHistoricalEarlierCreatedAtDriftDeletesCleanly(t *testing.T, bin string) {
	master := newPanel(t, bin, "hist-master")
	peerA := newPanel(t, bin, "hist-peer-a")
	peerB := newPanel(t, bin, "hist-peer-b")
	tokenA := peerA.mintToken("hist-a", "node-sync")
	tokenB := peerB.mintToken("hist-b", "node-sync")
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
	nodeAID := addNode("hist-peer-a", peerA, tokenA)
	nodeBID := addNode("hist-peer-b", peerB, tokenB)

	portA, portA2, portB, portBImport := freePort(t), freePort(t), freePort(t), freePort(t)
	var ibA, ibA2, ibB inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("hist-a-in", portA, &nodeAID)), &ibA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("hist-a-in-2", portA2, &nodeAID)), &ibA2); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("hist-b-in", portB, &nodeBID)), &ibB); err != nil {
		t.Fatal(err)
	}
	eventually(t, settleTimeout, "both peers receive base inbounds", func() (bool, string) {
		_, okA := peerA.inboundOnPort(portA)
		_, okA2 := peerA.inboundOnPort(portA2)
		_, okB := peerB.inboundOnPort(portB)
		return okA && okA2 && okB, fmt.Sprintf("peerA=%t peerA2=%t peerB=%t", okA, okA2, okB)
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

	const (
		laterTS        = int64(1750000000000)
		earlierTS      = int64(1700000000000)
		singleEmail    = "hist-single@example.test"
		bulkEmail      = "hist-bulk@example.test"
		detachedXEmail = "hist-detached-x@example.test"
	)
	singleUUID := uuid.NewString()
	bulkUUID := uuid.NewString()
	detachedXUUID := uuid.NewString()
	for _, spec := range []struct {
		email, sub, uid string
	}{
		{singleEmail, "sub-hist-single", singleUUID},
		{bulkEmail, "sub-hist-bulk", bulkUUID},
		{detachedXEmail, "sub-hist-detx", detachedXUUID},
	} {
		c := vlessClient(spec.email)
		c["id"] = spec.uid
		c["subId"] = spec.sub
		c["created_at"] = laterTS
		master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
			"client": c, "inboundIds": []int{ibA.Id, ibB.Id},
		})
	}

	apiA := &xray.XrayAPI{}
	if err := apiA.Init(peerA.corePort); err != nil {
		t.Fatalf("peerA XrayAPI init: %v", err)
	}
	t.Cleanup(apiA.Close)
	apiB := &xray.XrayAPI{}
	if err := apiB.Init(peerB.corePort); err != nil {
		t.Fatalf("peerB XrayAPI init: %v", err)
	}
	t.Cleanup(apiB.Close)

	eventually(t, settleTimeout, "both peers sync both clients into Settings, DB, and live Xray", func() (bool, string) {
		pA, okA := peerA.inboundOnPort(portA)
		pB, okB := peerB.inboundOnPort(portB)
		if !okA || !okB || pA.client(singleEmail) == nil || pA.client(bulkEmail) == nil || pB.client(singleEmail) == nil || pB.client(bulkEmail) == nil {
			return false, "waiting for peer Settings"
		}
		presentA1, errA1 := apiA.HasInboundUser(t.Context(), singleEmail)
		presentA2, errA2 := apiA.HasInboundUser(t.Context(), bulkEmail)
		db, closeDB := master.openDB(true)
		defer closeDB()
		var dirty int64
		_ = db.Model(&model.Node{}).Where("config_dirty = ?", true).Count(&dirty).Error
		return errA1 == nil && errA2 == nil && presentA1 && presentA2 && dirty == 0,
			fmt.Sprintf("presentA=(%t,%t) dirty=%d", presentA1, presentA2, dirty)
	})

	// Historical import onto peer B carries earlier positive CreatedAt for all three clients.
	importSettings, err := json.Marshal(map[string]any{
		"decryption": "none",
		"clients": []map[string]any{
			{"id": singleUUID, "email": singleEmail, "subId": "sub-hist-single", "enable": true, "created_at": earlierTS},
			{"id": bulkUUID, "email": bulkEmail, "subId": "sub-hist-bulk", "enable": true, "created_at": earlierTS},
			{"id": detachedXUUID, "email": detachedXEmail, "subId": "sub-hist-detx", "enable": true, "created_at": earlierTS},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	importInboundForm(master, map[string]any{
		"remark":         "hist-b-import",
		"enable":         true,
		"listen":         "127.0.0.1",
		"port":           portBImport,
		"protocol":       "vless",
		"nodeId":         nodeBID,
		"settings":       string(importSettings),
		"streamSettings": `{"network":"tcp","security":"none","tcpSettings":{}}`,
		"sniffing":       `{"enabled":false}`,
	})

	eventually(t, settleTimeout, "peer B receives historical import while peer A keeps laterTS", func() (bool, string) {
		_, okB := peerB.inboundOnPort(portBImport)
		if !okB {
			return false, "waiting for imported inbound on peer B"
		}
		return getRecord(master, singleEmail).CreatedAt == earlierTS &&
			getRecord(master, bulkEmail).CreatedAt == earlierTS &&
			getRecord(peerB, singleEmail).CreatedAt == earlierTS &&
			getRecord(peerA, singleEmail).CreatedAt == laterTS, "checking timestamps"
	})

	// Attach detachedXEmail to ibA2 (lowering peer A to earlierTS) then detach ibA2 so only ibA (laterTS) remains.
	master.call(http.MethodPost, "/panel/api/clients/"+detachedXEmail+"/attach", map[string]any{"inboundIds": []int{ibA2.Id}})
	eventually(t, settleTimeout, "peer A lowers detachedXEmail to earlierTS via ibA2", func() (bool, string) {
		pA2, okA2 := peerA.inboundOnPort(portA2)
		return okA2 && pA2.client(detachedXEmail) != nil && getRecord(peerA, detachedXEmail).CreatedAt == earlierTS, "waiting for ibA2 attach"
	})
	master.call(http.MethodPost, "/panel/api/clients/"+detachedXEmail+"/detach", map[string]any{"inboundIds": []int{ibA2.Id}})
	eventually(t, settleTimeout, "peer A detaches detachedXEmail from ibA2 while retaining earlierTS", func() (bool, string) {
		pA2, okA2 := peerA.inboundOnPort(portA2)
		return okA2 && pA2.client(detachedXEmail) == nil && getRecord(peerA, detachedXEmail).CreatedAt == earlierTS, "waiting for ibA2 detach"
	})

	oldPeerARec := getRecord(peerA, singleEmail)
	oldPeerAIdentity := oldPeerARec.ClientDeleteIdentity()

	master.call(http.MethodPost, "/panel/api/clients/del/"+singleEmail, nil)
	master.call(http.MethodPost, "/panel/api/clients/del/"+detachedXEmail, nil)
	master.call(http.MethodPost, "/panel/api/clients/bulkDel", map[string]any{"emails": []string{bulkEmail}})

	eventually(t, 2*settleTimeout, "both peers remove drifted clients from Settings and live Xray with zero quarantine", func() (bool, string) {
		db, closeDB := master.openDB(true)
		defer closeDB()
		var rows []model.NodePendingClientDelete
		if err := db.Find(&rows).Error; err != nil {
			return false, err.Error()
		}
		for _, row := range rows {
			if row.RecoveryState == "receiver_identity_mismatch" {
				t.Fatalf("unexpected receiver_identity_mismatch on node=%d email=%q", row.NodeId, row.Email)
			}
		}
		pA, okA := peerA.inboundOnPort(portA)
		pB, okB := peerB.inboundOnPort(portB)
		pBImp, okBImp := peerB.inboundOnPort(portBImport)
		if !okA || !okB || !okBImp {
			return false, "missing peer inbound"
		}
		if pA.client(singleEmail) != nil || pA.client(bulkEmail) != nil || pA.client(detachedXEmail) != nil ||
			pB.client(singleEmail) != nil || pB.client(bulkEmail) != nil || pB.client(detachedXEmail) != nil ||
			pBImp.client(singleEmail) != nil || pBImp.client(bulkEmail) != nil || pBImp.client(detachedXEmail) != nil {
			return false, "client still present in peer Settings"
		}
		var dirty int64
		_ = db.Model(&model.Node{}).Where("config_dirty = ?", true).Count(&dirty).Error
		return len(rows) == 0 && dirty == 0, fmt.Sprintf("pending=%d dirty=%d", len(rows), dirty)
	})

	for _, pair := range []struct {
		name string
		api  *xray.XrayAPI
	}{{"peerA", apiA}, {"peerB", apiB}} {
		for _, email := range []string{singleEmail, bulkEmail, detachedXEmail} {
			present, err := pair.api.HasInboundUser(t.Context(), email)
			if err != nil || present {
				t.Fatalf("%s live Xray still holds %s: present=%t err=%v", pair.name, email, present, err)
			}
		}
	}

	// Negative control: recreating the same email must reject the previous delete identity.
	recreated := vlessClient(singleEmail)
	recreated["subId"] = "sub-hist-single"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": recreated, "inboundIds": []int{ibA.Id}})
	eventually(t, settleTimeout, "peer A stores recreated client", func() (bool, string) {
		pA, okA := peerA.inboundOnPort(portA)
		return okA && pA.client(singleEmail) != nil, "waiting for recreated client"
	})
	remoteA := runtime.NewRemote(&model.Node{
		Name: "check-hist-a", Scheme: "http", Address: "127.0.0.1", Port: peerA.port,
		BasePath: "/", ApiToken: tokenA, Enable: true, AllowPrivateAddress: true,
	}, nil)
	if _, _, err := remoteA.BindClientDelete(t.Context(), singleEmail, oldPeerAIdentity); !errors.Is(err, runtime.ErrNodeDeleteBindingMismatch) {
		t.Fatalf("stale identity on recreated client = %v, want ErrNodeDeleteBindingMismatch", err)
	}
}

func testNodeOfflineSubIDEditBeforeDeleteQuarantinesFailClosed(t *testing.T, bin string) {
	master := newPanel(t, bin, "offsub-master")
	peerA := newPanel(t, bin, "offsub-peer-a")
	peerB := newPanel(t, bin, "offsub-peer-b")
	tokenA := peerA.mintToken("offsub-a", "node-sync")
	tokenB := peerB.mintToken("offsub-b", "node-sync")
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
	nodeAID := addNode("offsub-peer-a", peerA, tokenA)
	nodeBID := addNode("offsub-peer-b", peerB, tokenB)

	portA, portB := freePort(t), freePort(t)
	var ibA, ibB inboundView
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("offsub-a-in", portA, &nodeAID)), &ibA); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(master.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("offsub-b-in", portB, &nodeBID)), &ibB); err != nil {
		t.Fatal(err)
	}
	eventually(t, settleTimeout, "both peers receive inbounds", func() (bool, string) {
		_, okA := peerA.inboundOnPort(portA)
		_, okB := peerB.inboundOnPort(portB)
		return okA && okB, fmt.Sprintf("peerA=%t peerB=%t", okA, okB)
	})

	const email = "offsub-client@example.test"
	client := vlessClient(email)
	client["subId"] = "sub-off-v1"
	master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
		"client": client, "inboundIds": []int{ibA.Id, ibB.Id},
	})
	eventually(t, settleTimeout, "both peers sync initial subId cleanly", func() (bool, string) {
		pA, okA := peerA.inboundOnPort(portA)
		pB, okB := peerB.inboundOnPort(portB)
		db, closeDB := master.openDB(true)
		defer closeDB()
		var dirty int64
		_ = db.Model(&model.Node{}).Where("config_dirty = ?", true).Count(&dirty).Error
		return okA && okB && pA.client(email) != nil && pB.client(email) != nil && dirty == 0,
			fmt.Sprintf("okA=%t okB=%t dirty=%d", okA, okB, dirty)
	})

	var recResp struct {
		Client model.ClientRecord `json:"client"`
	}
	if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &recResp); err != nil {
		t.Fatal(err)
	}

	// Stop peer A, commit legitimate SubID edit reaching master + peer B, then permanently delete.
	peerA.stop()
	edited := vlessClient(email)
	edited["id"] = recResp.Client.UUID
	edited["subId"] = "sub-off-v2"
	master.call(http.MethodPost, "/panel/api/clients/update/"+email, edited)
	var afterMaster, afterPeerB struct {
		Client model.ClientRecord `json:"client"`
	}
	if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &afterMaster); err != nil {
		t.Fatal(err)
	}
	if afterMaster.Client.SubID != "sub-off-v2" {
		t.Fatalf("master subId after update = %q, want sub-off-v2", afterMaster.Client.SubID)
	}
	eventually(t, settleTimeout, "peer B receives edited subId before permanent delete", func() (bool, string) {
		if err := json.Unmarshal(peerB.call(http.MethodGet, "/panel/api/clients/get/"+email, nil), &afterPeerB); err != nil {
			return false, err.Error()
		}
		return afterPeerB.Client.SubID == "sub-off-v2", fmt.Sprintf("peerB subId=%q", afterPeerB.Client.SubID)
	})
	master.call(http.MethodPost, "/panel/api/clients/del/"+email, nil)

	peerA.start()
	apiA := &xray.XrayAPI{}
	if err := apiA.Init(peerA.corePort); err != nil {
		t.Fatalf("peer A XrayAPI init: %v", err)
	}
	t.Cleanup(apiA.Close)
	eventually(t, 2*settleTimeout, "peer B deletes cleanly while peer A quarantines fail-closed on offline SubID mismatch", func() (bool, string) {
		pB, okB := peerB.inboundOnPort(portB)
		if !okB || pB.client(email) != nil {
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

	apiB := &xray.XrayAPI{}
	if err := apiB.Init(peerB.corePort); err != nil {
		t.Fatalf("peer B XrayAPI init: %v", err)
	}
	t.Cleanup(apiB.Close)
	if present, err := apiB.HasInboundUser(t.Context(), email); err != nil || present {
		t.Fatalf("peer B live Xray still holds %s: present=%t err=%v", email, present, err)
	}
	pA, okA := peerA.inboundOnPort(portA)
	if !okA || pA.client(email) == nil {
		t.Fatal("peer A should fail closed and retain mismatched pre-edit record in quarantine")
	}
	if present, err := apiA.HasInboundUser(t.Context(), email); err != nil || !present {
		t.Fatalf("peer A live Xray presence for quarantined mismatch = (%t, %v), want (true, nil)", present, err)
	}
}
