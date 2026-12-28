package nodee2e

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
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
