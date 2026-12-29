package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type wireObservation struct {
	method          string
	path            string
	reqAccept       string
	reqContentType  string
	reqEncoding     string
	respContentType string
	respEncoding    string
	respVary        []string
	status          int
}

// wireObservingNode wraps a real production router to inspect wire framing
// and optionally strip protobuf-v1 (simulating a legacy peer).
type wireObservingNode struct {
	srv           *httptest.Server
	stripProtobuf atomic.Bool
	mu            sync.Mutex
	obs           []wireObservation
}

func startWireObservingNode(t *testing.T) (*wireObservingNode, string) {
	t.Helper()
	base := startContractNode(t)
	token := "proto-test-node-admin"
	if err := database.GetDB().Create(&model.ApiToken{
		Name: "proto-test", Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeAdmin,
	}).Error; err != nil {
		t.Fatalf("seed token: %v", err)
	}
	w := &wireObservingNode{}
	w.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		proxyReq := r.Clone(r.Context())
		proxyReq.RequestURI = ""
		proxyReq.URL.Scheme = "http"
		proxyReq.URL.Host = strings.TrimPrefix(base.srv.URL, "http://")
		resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(proxyReq)
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		for k, vals := range resp.Header {
			for _, v := range vals {
				rw.Header().Add(k, v)
			}
		}
		if w.stripProtobuf.Load() {
			if caps := rw.Header().Get(wirecodec.CapsHeader); caps != "" {
				var kept []string
				for _, c := range strings.Split(caps, ",") {
					if strings.TrimSpace(c) != wirecodec.CapProtobuf {
						kept = append(kept, c)
					}
				}
				rw.Header().Set(wirecodec.CapsHeader, strings.Join(kept, ","))
			}
		}
		w.mu.Lock()
		w.obs = append(w.obs, wireObservation{
			method:          r.Method,
			path:            r.URL.Path,
			reqAccept:       r.Header.Get("Accept"),
			reqContentType:  r.Header.Get("Content-Type"),
			reqEncoding:     r.Header.Get("Content-Encoding"),
			respContentType: resp.Header.Get("Content-Type"),
			respEncoding:    resp.Header.Get("Content-Encoding"),
			respVary:        append([]string(nil), resp.Header.Values("Vary")...),
			status:          resp.StatusCode,
		})
		w.mu.Unlock()
		rw.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(rw, resp.Body)
	}))
	t.Cleanup(w.srv.Close)
	return w, token
}

func (w *wireObservingNode) nodeRecord(t *testing.T, id int, token string) *model.Node {
	t.Helper()
	u, err := url.Parse(w.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	return &model.Node{
		Id: id, Name: fmt.Sprintf("obs-%d", id), Scheme: "http", Address: u.Hostname(), Port: port,
		BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
	}
}

func (w *wireObservingNode) takeObs() []wireObservation {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.obs
	w.obs = nil
	return out
}

func TestNodeProtobufNegotiationAndMixedVersionMatrix(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	newPeer := runtime.NewRemote(node.nodeRecord(t, 1, token), nil)

	// 1. New Master + New Node: first contact uses JSON discovery; subsequent calls use Protobuf both ways.
	if _, err := newPeer.ListInboundOptions(ctx); err != nil {
		t.Fatalf("first discovery call: %v", err)
	}
	obs := node.takeObs()
	if len(obs) != 1 || obs[0].reqAccept != "application/json" || wirecodec.IsProtobufMediaType(obs[0].respContentType) {
		t.Fatalf("first contact must stay legacy JSON, got %+v", obs)
	}

	ib := &model.Inbound{
		Tag: "proto-in-1", Remark: "Proto VLESS", Enable: true, Port: 24443,
		Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`,
	}
	if err := newPeer.AddInbound(ctx, ib); err != nil {
		t.Fatalf("AddInbound over Protobuf: %v", err)
	}
	obs = node.takeObs()
	if len(obs) != 1 || !wirecodec.IsProtobufMediaType(obs[0].reqContentType) ||
		!wirecodec.IsProtobufMediaType(obs[0].reqAccept) || !wirecodec.IsProtobufMediaType(obs[0].respContentType) {
		t.Fatalf("second call did not negotiate Protobuf both ways: %+v", obs)
	}
	if !slices.Contains(obs[0].respVary, "Accept") {
		t.Fatalf("Protobuf response missing Vary: Accept, got %v", obs[0].respVary)
	}

	// Verify AddClient, UpdateUser, partial Protobuf client update, FetchHostGroups, GetWebCertFiles, FetchTrafficSnapshot all use Protobuf.
	client := model.Client{ID: "11111111-1111-4111-8111-111111111111", Email: "proto-user@example.com", Enable: true, SubID: "sub-p1", Comment: "initial"}
	if _, err := newPeer.AddClient(ctx, ib, client); err != nil {
		t.Fatalf("AddClient over Protobuf: %v", err)
	}
	// Send an explicit partial Protobuf update (omitting comment and subId) to verify partial-update parity.
	partialPB, err := runtime.ClientJSONToProto(json.RawMessage(`{"email":"proto-user@example.com","enable":false,"limitIp":2}`))
	if err != nil {
		t.Fatal(err)
	}
	partialWire, err := proto.Marshal(&nodepb.ClientUpdateRequest{Client: partialPB})
	if err != nil {
		t.Fatal(err)
	}
	updReq, err := http.NewRequestWithContext(ctx, http.MethodPost, node.srv.URL+"/panel/api/clients/update?email="+url.QueryEscape(client.Email), bytes.NewReader(partialWire))
	if err != nil {
		t.Fatal(err)
	}
	updReq.Header.Set("Authorization", "Bearer "+token)
	updReq.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
	updReq.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	updReq.Header.Set(wirecodec.MasterPushHeader, "1")
	updResp, err := http.DefaultClient.Do(updReq)
	if err != nil {
		t.Fatalf("partial Protobuf update request: %v", err)
	}
	updBody, _ := io.ReadAll(updResp.Body)
	updResp.Body.Close()
	updEnv, err := nodepb.UnmarshalEnvelopeBounded(updBody, nodepb.DefaultEnvelopeLimits)
	if updResp.StatusCode != http.StatusOK || err != nil || !updEnv.Success {
		t.Fatalf("partial Protobuf update failed: status=%d err=%v env=%+v", updResp.StatusCode, err, updEnv)
	}
	var updatedRec model.ClientRecord
	if err := database.GetDB().Where("email = ?", client.Email).First(&updatedRec).Error; err != nil {
		t.Fatalf("load updated client: %v", err)
	}
	if updatedRec.Enable != false || updatedRec.LimitIP != 2 || updatedRec.Comment != "initial" || updatedRec.SubID != "sub-p1" {
		t.Fatalf("partial Protobuf update did not preserve omitted fields or apply explicit ones: %+v", updatedRec)
	}
	// Also exercise Remote.UpdateUser over negotiated Protobuf.
	client.Comment = "updated-via-remote"
	if _, err := newPeer.UpdateUser(ctx, ib, client.Email, client); err != nil {
		t.Fatalf("UpdateUser over Protobuf: %v", err)
	}
	if _, err := newPeer.FetchTrafficSnapshot(ctx); err != nil {
		t.Fatalf("FetchTrafficSnapshot over Protobuf: %v", err)
	}
	if _, err := newPeer.GetWebCertFiles(ctx); err != nil {
		t.Fatalf("GetWebCertFiles over Protobuf: %v", err)
	}
	if _, err := newPeer.FetchHostGroups(ctx); err != nil {
		t.Fatalf("FetchHostGroups over Protobuf: %v", err)
	}
	for _, o := range node.takeObs() {
		if !wirecodec.IsProtobufMediaType(o.reqAccept) || !wirecodec.IsProtobufMediaType(o.respContentType) {
			t.Fatalf("expected Protobuf on negotiated call %s %s: %+v", o.method, o.path, o)
		}
		if o.method == http.MethodPost && o.reqContentType != "" && !wirecodec.IsProtobufMediaType(o.reqContentType) {
			t.Fatalf("expected Protobuf request body on %s %s: %+v", o.method, o.path, o)
		}
	}

	// 2. New Master + Legacy Node (omits protobuf-v1): stays JSON across repeated calls.
	node.stripProtobuf.Store(true)
	legacyPeer := runtime.NewRemote(node.nodeRecord(t, 2, token), nil)
	if _, err := legacyPeer.ListInboundOptions(ctx); err != nil {
		t.Fatalf("legacy peer call 1: %v", err)
	}
	if _, err := legacyPeer.GetWebCertFiles(ctx); err != nil {
		t.Fatalf("legacy peer call 2: %v", err)
	}
	for _, o := range node.takeObs() {
		if o.reqAccept != "application/json" || wirecodec.IsProtobufMediaType(o.respContentType) {
			t.Fatalf("legacy peer unexpectedly used Protobuf: %+v", o)
		}
	}
	node.stripProtobuf.Store(false)

	// 3. Legacy Master + New Node (explicit JSON Accept & wildcard Accept: */* stay JSON).
	for _, accept := range []string{"application/json", "*/*", "application/x-protobuf;q=0"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, node.srv.URL+"/panel/api/inbounds/catalog", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || wirecodec.IsProtobufMediaType(resp.Header.Get("Content-Type")) {
			t.Fatalf("Accept=%q unexpectedly returned Protobuf: status=%d ct=%q", accept, resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		var env struct{ Success bool }
		if err := json.Unmarshal(body, &env); err != nil || !env.Success {
			t.Fatalf("Accept=%q did not return valid JSON envelope: err=%v body=%q", accept, err, body)
		}
	}

	// 4. Browser session cookie (not api_authed) sending Accept: application/x-protobuf stays JSON.
	hashed, err := crypto.HashPasswordAsBcrypt("browser-pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.User{}).Where("id > 0").Updates(map[string]any{"username": "browser-admin", "password": hashed}).Error; err != nil {
		t.Fatal(err)
	}
	jarReq, err := http.NewRequestWithContext(ctx, http.MethodGet, node.srv.URL+"/panel/api/inbounds/catalog", nil)
	if err != nil {
		t.Fatal(err)
	}
	initResp, err := http.Get(node.srv.URL + "/csrf-token")
	if err != nil {
		t.Fatalf("fetch csrf token: %v", err)
	}
	var csrfResp struct{ Obj string }
	if err := json.NewDecoder(initResp.Body).Decode(&csrfResp); err != nil || csrfResp.Obj == "" {
		initResp.Body.Close()
		t.Fatalf("decode csrf token: err=%v obj=%q", err, csrfResp.Obj)
	}
	initResp.Body.Close()
	loginForm := url.Values{"username": {"browser-admin"}, "password": {"browser-pass"}}
	loginReq, err := http.NewRequestWithContext(ctx, http.MethodPost, node.srv.URL+"/login", strings.NewReader(loginForm.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for _, ck := range initResp.Cookies() {
		loginReq.AddCookie(ck)
	}
	loginReq.Header.Set("X-CSRF-Token", csrfResp.Obj)
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("browser login: %v", err)
	}
	loginResp.Body.Close()
	cookies := loginResp.Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie from /login")
	}
	browserReq := jarReq
	for _, ck := range cookies {
		browserReq.AddCookie(ck)
	}
	browserReq.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	browserResp, err := http.DefaultClient.Do(browserReq)
	if err != nil {
		t.Fatal(err)
	}
	browserBody, _ := io.ReadAll(browserResp.Body)
	browserResp.Body.Close()
	if browserResp.StatusCode != http.StatusOK || wirecodec.IsProtobufMediaType(browserResp.Header.Get("Content-Type")) {
		t.Fatalf("cookie session must not receive Protobuf: status=%d ct=%q", browserResp.StatusCode, browserResp.Header.Get("Content-Type"))
	}
	var browserEnv struct{ Success bool }
	if err := json.Unmarshal(browserBody, &browserEnv); err != nil || !browserEnv.Success {
		t.Fatalf("cookie session response was not JSON: err=%v body=%q", err, browserBody)
	}
}

func TestNodeProtobufRestartDowngradeAndIdentityInvalidation(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	mgr := runtime.GetManager()
	rec := node.nodeRecord(t, 10, token)
	peer, err := mgr.RemoteFor(rec)
	if err != nil {
		t.Fatal(err)
	}

	// Negotiate Protobuf.
	if _, err := peer.GetWebCertFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.GetWebCertFiles(ctx); err != nil {
		t.Fatal(err)
	}
	obs := node.takeObs()
	if !wirecodec.IsProtobufMediaType(obs[1].reqAccept) {
		t.Fatalf("expected Protobuf after discovery, got %+v", obs[1])
	}

	// Simulate peer restart / GUID identity change via Manager.InvalidateNodeSnapshot.
	mgr.InvalidateNodeSnapshot(rec.Id)
	if mgr.NodeSupportsProtobuf(rec) {
		t.Fatal("InvalidateNodeSnapshot did not reset Protobuf support")
	}
	if _, err := peer.GetWebCertFiles(ctx); err != nil {
		t.Fatal(err)
	}
	obs = node.takeObs()
	if obs[0].reqAccept != "application/json" {
		t.Fatalf("first call after identity invalidation must re-discover via JSON, got %+v", obs[0])
	}
	if !mgr.NodeSupportsProtobuf(rec) {
		t.Fatal("re-discovery did not re-learn Protobuf support")
	}

	// Simulate downgrade (peer drops protobuf-v1 from X-3x-Node-Caps).
	node.stripProtobuf.Store(true)
	if _, err := peer.GetWebCertFiles(ctx); err != nil {
		t.Fatal(err)
	}
	if mgr.NodeSupportsProtobuf(rec) {
		t.Fatal("peer downgrade did not clear Protobuf support")
	}
	if _, err := peer.GetWebCertFiles(ctx); err != nil {
		t.Fatal(err)
	}
	obs = node.takeObs()
	if obs[1].reqAccept != "application/json" {
		t.Fatalf("call after downgrade did not revert to JSON, got %+v", obs[1])
	}
}

func TestNodeProtobufStrictRejectionsAndNoReplay(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)

	// 1. Server strictly rejects malformed Protobuf requests with zero DB mutation.
	badFrames := []byte{0xff, 0xff, 0xff, 0xff, 0x01, 0x02}
	for _, ep := range []string{
		"/panel/api/inbounds/add",
		"/panel/api/clients/add",
		"/panel/api/clients/update/missing@example.com",
		"/panel/api/inbounds/pushClientTraffics",
		"/panel/api/server/clientIps",
		"/panel/api/server/dropDepletedSessions",
		runtime.InboundMovePeerPath + "/reserve",
	} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, node.srv.URL+ep, bytes.NewReader(badFrames))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
		req.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
		req.Header.Set(wirecodec.MasterPushHeader, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", ep, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			env, perr := nodepb.UnmarshalEnvelopeBounded(body, nodepb.DefaultEnvelopeLimits)
			if perr != nil || env.Success {
				t.Fatalf("%s accepted malformed protobuf: perr=%v env=%+v", ep, perr, env)
			}
		}
	}
	var ibCount int64
	database.GetDB().Model(&model.Inbound{}).Count(&ibCount)
	if ibCount != 0 {
		t.Fatalf("malformed protobuf requests mutated inbounds table: count=%d", ibCount)
	}

	// 2. Client strictly rejects malformed Protobuf response (never falls back to JSON),
	//    and never auto-replays a non-idempotent POST on HTTP 415.
	var mode atomic.Int32
	var postCount atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0: // Discovery
			w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"success":true,"obj":{"webCertFile":"/a","webKeyFile":"/b"}}`)
		case 1: // Malformed Protobuf payload even with JSON bytes inside (must NOT fall back to JSON)
			w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
			_, _ = io.WriteString(w, `{"success":true,"obj":{"webCertFile":"/a","webKeyFile":"/b"}}`)
		case 2: // 415 Unsupported Media Type on non-idempotent POST
			postCount.Add(1)
			w.WriteHeader(http.StatusUnsupportedMediaType)
		case 3: // Follow-up explicit call must have reverted to JSON
			if wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) || wirecodec.IsProtobufMediaType(r.Header.Get("Accept")) {
				t.Errorf("follow-up after 415 still used Protobuf: ct=%q accept=%q", r.Header.Get("Content-Type"), r.Header.Get("Accept"))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"success":true,"obj":{"id":9,"tag":"t"}}`)
		}
	}))
	defer stub.Close()
	u, _ := url.Parse(stub.URL)
	port, _ := strconv.Atoi(u.Port())
	remote := runtime.NewRemote(&model.Node{
		Id: 77, Name: "stub", Scheme: "http", Address: u.Hostname(), Port: port,
		BasePath: "/", ApiToken: "tok", Enable: true, AllowPrivateAddress: true,
	}, nil)

	if _, err := remote.GetWebCertFiles(ctx); err != nil {
		t.Fatalf("discovery failed: %v", err)
	}
	mode.Store(1)
	if _, err := remote.GetWebCertFiles(ctx); err == nil {
		t.Fatal("JSON bytes labeled application/x-protobuf must fail strictly")
	}
	mode.Store(2)
	err := remote.AddInbound(ctx, &model.Inbound{Tag: "t", Protocol: model.VLESS, Settings: `{"clients":[]}`})
	if err == nil {
		t.Fatal("HTTP 415 should fail")
	}
	if postCount.Load() != 1 {
		t.Fatalf("non-idempotent POST was replayed: count=%d", postCount.Load())
	}
	mode.Store(3)
	if err := remote.AddInbound(ctx, &model.Inbound{Tag: "t", Protocol: model.VLESS, Settings: `{"clients":[]}`}); err != nil {
		t.Fatalf("explicit later retry after 415 should succeed over JSON: %v", err)
	}

	// 3. Context cancellation aborts cleanly.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := remote.GetWebCertFiles(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled context returned %v, want context.Canceled", err)
	}
}

func TestNodeProtobufCompressionComposition(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	peer := runtime.NewRemote(node.nodeRecord(t, 3, token), nil)
	if _, err := peer.ListInboundOptions(ctx); err != nil {
		t.Fatal(err)
	}
	node.takeObs()

	// Large inbound (> 1 KiB) exercises zstd request compression over Protobuf + SHA-256 verification.
	clients := make([]map[string]any, 200)
	for i := range clients {
		clients[i] = map[string]any{
			"id":      fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
			"email":   fmt.Sprintf("comp-%04d@example.com", i),
			"enable":  true,
			"comment": strings.Repeat("compressible-padding-", 4),
		}
	}
	settingsBytes, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{
		Tag: "comp-in", Remark: "Compressed", Enable: true, Port: 25443,
		Protocol: model.VLESS, Settings: string(settingsBytes),
		StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{"enabled":true}`,
	}
	if err := peer.AddInbound(ctx, ib); err != nil {
		t.Fatalf("compressed Protobuf AddInbound: %v", err)
	}
	obs := node.takeObs()
	if len(obs) != 1 || !wirecodec.IsProtobufMediaType(obs[0].reqContentType) || obs[0].reqEncoding != wirecodec.EncodingZstd {
		t.Fatalf("expected zstd-compressed Protobuf request, got %+v", obs)
	}

	// Large TrafficSnapshot response exercises gin gzip middleware over Protobuf response.
	snap, err := peer.FetchTrafficSnapshot(ctx)
	if err != nil {
		t.Fatalf("compressed Protobuf FetchTrafficSnapshot: %v", err)
	}
	if len(snap.Inbounds) != 1 || snap.Inbounds[0].Tag != "comp-in" {
		t.Fatalf("decoded snapshot mismatch: %+v", snap.Inbounds)
	}
	obs = node.takeObs()
	if len(obs) == 0 || !wirecodec.IsProtobufMediaType(obs[0].respContentType) || obs[0].respEncoding != "gzip" {
		t.Fatalf("expected gzip-compressed Protobuf response, got %+v", obs)
	}
}

func TestNodeProtobufHeartbeatProbeAndPresence(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	// Seed a sampled status so /server/status returns non-nil obj.
	avail := uint64(4 << 30)
	age := int64(50)
	var sampleStatus service.Status
	sampleStatus.T = time.Now()
	sampleStatus.SampleAgeMillis = &age
	sampleStatus.Cpu = 24.5
	sampleStatus.CpuCores = 4
	sampleStatus.LogicalPro = 8
	sampleStatus.Mem.Current = 2 << 30
	sampleStatus.Mem.Total = 8 << 30
	sampleStatus.Mem.Available = &avail
	sampleStatus.Uptime = 12345
	sampleStatus.Loads = []float64{0.5, 0.75, 1.0}
	sampleStatus.NetIO.Up = 500
	sampleStatus.NetIO.Down = 900
	sampleStatus.Xray.State = service.Running
	sampleStatus.Xray.Version = "25.10.31"
	sampleStatus.PanelVersion = "3.9.0"
	sampleStatus.PanelGuid = "hb-node-guid"

	// Dedicated stub server serving exact ServerStatusResponse to verify probe JSON->Protobuf upgrade and caps.
	var pbReqs atomic.Int32
	var jsonReqs atomic.Int32
	var reportMode atomic.Int32 // 0=normal, 1=oversized, 2=nil, 3=malformed
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.NodeCaps)
		w.Header().Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
		if !wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
			jsonReqs.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success":    true,
				"obj":        sampleStatus,
				"nodeOnline": xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{"hb-node-guid": {AgeMs: 10, Emails: []string{"u1"}, Coverage: true}}},
			})
			return
		}
		pbReqs.Add(1)
		w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
		switch reportMode.Load() {
		case 3:
			_, _ = w.Write([]byte{0xff, 0xff, 0xff, 0xff, 0x01})
			return
		case 1:
			// > 768 KiB (NodeOnlineMaxReportBytes) but < 1 MiB (maxProbeBodyBytes).
			big := make([]string, 24000)
			for i := range big {
				big[i] = fmt.Sprintf("oversized-user-%06d@example.com", i)
			}
			env := &nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_ServerStatus{ServerStatus: &nodepb.ServerStatusResponse{
				Status:     service.ServerStatusToProto(&sampleStatus),
				NodeOnline: runtime.NodeOnlineReportToProto(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{"hb-node-guid": {Emails: big, Coverage: true}}}),
			}}}
			wire, _ := proto.Marshal(env)
			_, _ = w.Write(wire)
			return
		case 2:
			env := &nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_ServerStatus{ServerStatus: &nodepb.ServerStatusResponse{
				Status: service.ServerStatusToProto(&sampleStatus),
			}}}
			wire, _ := proto.Marshal(env)
			_, _ = w.Write(wire)
			return
		}
		env := &nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_ServerStatus{ServerStatus: &nodepb.ServerStatusResponse{
			Status:     service.ServerStatusToProto(&sampleStatus),
			NodeOnline: runtime.NodeOnlineReportToProto(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{"hb-node-guid": {AgeMs: 10, Emails: []string{"u1"}, Active: []string{"in-1"}, Coverage: true}}}),
		}}}
		wire, _ := proto.Marshal(env)
		_, _ = w.Write(wire)
	}))
	defer srv.Close()

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	n := &model.Node{
		Name: "hb-proto", Scheme: "http", Address: u.Hostname(), Port: port,
		BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
		Guid: sampleStatus.PanelGuid,
	}
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := runtime.GetManager().RuntimeFor(&n.Id); err != nil {
		t.Fatal(err)
	}
	nodeSvc := &service.NodeService{}

	// First probe uses JSON. The accepted heartbeat publishes to the existing runtime.
	patch1, err := nodeSvc.Probe(ctx, n)
	if err != nil {
		t.Fatalf("first probe: %v", err)
	}
	patch1.Status = "online"
	if updated, err := nodeSvc.UpdateHeartbeatForEnrollment(ctx, n, patch1); err != nil || !updated {
		t.Fatalf("UpdateHeartbeatForEnrollment: updated=%t err=%v", updated, err)
	}
	// Subsequent scheduled probes use the stored enrollment and its accepted GUID.
	if err := database.GetDB().First(n, n.Id).Error; err != nil {
		t.Fatal(err)
	}
	if jsonReqs.Load() != 1 || pbReqs.Load() != 0 {
		t.Fatalf("expected 1 JSON discovery probe, got json=%d pb=%d", jsonReqs.Load(), pbReqs.Load())
	}

	// Second probe (ProbePresence) negotiates Protobuf and returns identical metrics + online report.
	patch2, err := nodeSvc.ProbePresence(ctx, n)
	if err != nil {
		t.Fatalf("second probe (Protobuf): %v", err)
	}
	if pbReqs.Load() != 1 {
		t.Fatalf("expected second probe to use Protobuf, got pb=%d", pbReqs.Load())
	}
	if patch2.Guid != sampleStatus.PanelGuid || patch2.XrayVersion != sampleStatus.Xray.Version ||
		patch2.CpuPct != sampleStatus.Cpu || patch2.UptimeSecs != sampleStatus.Uptime ||
		patch2.NetUp != sampleStatus.NetIO.Up || patch2.NetDown != sampleStatus.NetIO.Down ||
		patch2.Online == nil || !slices.Equal(patch2.Online.Hosts["hb-node-guid"].Emails, []string{"u1"}) {
		t.Fatalf("Protobuf probe patch mismatch: %+v", patch2)
	}

	// Oversized NodeOnline report triggers ErrNodePresenceReportTooLarge.
	reportMode.Store(1)
	if _, err := nodeSvc.ProbePresence(ctx, n); !errors.Is(err, service.ErrNodePresenceReportTooLarge) {
		t.Fatalf("oversized presence report: got %v, want ErrNodePresenceReportTooLarge", err)
	}

	// Missing NodeOnline report triggers ErrNodePresenceReportUnavailable.
	reportMode.Store(2)
	if _, err := nodeSvc.ProbePresence(ctx, n); !errors.Is(err, service.ErrNodePresenceReportUnavailable) {
		t.Fatalf("nil presence report: got %v, want ErrNodePresenceReportUnavailable", err)
	}

	// Malformed Protobuf frame rejected strictly.
	reportMode.Store(3)
	if _, err := nodeSvc.Probe(ctx, n); err == nil {
		t.Fatal("malformed Protobuf probe response must fail")
	}
	_ = node
}

func TestNodeProtobufMovePeerRoundTrip(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	tlsSrv := httptest.NewTLSServer(node.srv.Config.Handler)
	defer tlsSrv.Close()
	addr := tlsSrv.Listener.Addr().(*net.TCPAddr)
	pin := sha256.Sum256(tlsSrv.Certificate().Raw)
	guid, err := (&service.SettingService{}).GetPanelGuid()
	if err != nil {
		t.Fatal(err)
	}
	peer := runtime.NewRemote(&model.Node{
		Id: 4, Name: "move-proto", Scheme: "https", Address: addr.IP.String(), Port: addr.Port,
		Guid: guid, BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
		TlsVerifyMode: "pin", PinnedCertSha256: hex.EncodeToString(pin[:]),
	}, nil)

	// Discovery call via IdentifyInboundMovePeer (JSON), then enroll + reserve + recovery over Protobuf.
	ident, err := peer.IdentifyInboundMovePeer(ctx)
	if err != nil {
		t.Fatalf("IdentifyInboundMovePeer discovery: %v", err)
	}
	node.takeObs()

	ident2, err := peer.IdentifyInboundMovePeer(ctx)
	if err != nil || ident2 != ident {
		t.Fatalf("IdentifyInboundMovePeer Protobuf: ident2=%+v err=%v", ident2, err)
	}
	coordInc := strings.Repeat("a", 64)
	enrollReq := runtime.InboundMovePeerRequest{
		Peer:                   ident,
		CoordinatorGUID:        "coord-proto-guid",
		CoordinatorIncarnation: coordInc,
	}
	if err := peer.EnrollInboundMovePeer(ctx, enrollReq); err != nil {
		t.Fatalf("EnrollInboundMovePeer Protobuf: err=%v", err)
	}

	opID := uuid.NewString()
	stageBytes, err := json.Marshal(service.MoveStagePayload{Inbound: model.Inbound{
		Tag: "move-proto-1", Port: 29443, Protocol: model.VLESS,
		Settings: `{"clients":[]}`, StreamSettings: `{}`, Sniffing: `{}`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(stageBytes)
	reserveReq := runtime.InboundMovePeerRequest{
		Peer:                   ident,
		CoordinatorGUID:        "coord-proto-guid",
		CoordinatorIncarnation: coordInc,
		OperationID:            opID,
		Epoch:                  1,
		InboundID:              55,
		Role:                   "destination",
		Resource:               "tag:move-proto-1",
		KeepDisabled:           true,
		SnapshotDigest:         hex.EncodeToString(sum[:]),
	}
	reserved, err := peer.ReserveInboundMovePeer(ctx, reserveReq)
	if err != nil || reserved.OperationID != opID {
		t.Fatalf("ReserveInboundMovePeer Protobuf: got=%+v err=%v", reserved, err)
	}
	applyReq := reserveReq
	applyReq.Step = "stage_destination"
	applyReq.Stage = stageBytes
	applyReq.RequestDigest = reserveReq.SnapshotDigest
	staged, err := peer.ApplyInboundMovePeer(ctx, applyReq)
	if err != nil || staged.LocalInboundID <= 0 || staged.EvidenceDigest != applyReq.RequestDigest {
		t.Fatalf("ApplyInboundMovePeer Protobuf: got=%+v err=%v", staged, err)
	}
	lookupReq := applyReq
	lookupReq.Stage = nil
	lookedUp, err := peer.LookupInboundMovePeer(ctx, lookupReq)
	if err != nil || lookedUp != staged {
		t.Fatalf("LookupInboundMovePeer Protobuf: got=%+v want=%+v err=%v", lookedUp, staged, err)
	}
	recStatus, err := peer.ReadInboundMoveRecovery(ctx, runtime.InboundMovePeerRecoveryRequest{
		Peer:            ident,
		CoordinatorGUID: "coord-proto-guid",
		InboundID:       55,
	})
	if err != nil || recStatus.Evidence.OperationID != opID {
		t.Fatalf("ReadInboundMoveRecovery Protobuf: got=%+v err=%v", recStatus, err)
	}
	for _, o := range node.takeObs() {
		if !wirecodec.IsProtobufMediaType(o.reqAccept) || !wirecodec.IsProtobufMediaType(o.respContentType) {
			t.Fatalf("MovePeer call %s %s did not use Protobuf: %+v", o.method, o.path, o)
		}
		if o.method == http.MethodPost && !wirecodec.IsProtobufMediaType(o.reqContentType) {
			t.Fatalf("MovePeer POST %s did not send Protobuf request: %+v", o.path, o)
		}
	}

	// Unknown protobuf field in move peer body must be rejected just like JSON DisallowUnknownFields.
	withUnknown, err := proto.Marshal(runtime.MovePeerRequestToProto(reserveReq))
	if err != nil {
		t.Fatal(err)
	}
	withUnknown = protowire.AppendTag(withUnknown, 999, protowire.VarintType)
	withUnknown = protowire.AppendVarint(withUnknown, 1)
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, tlsSrv.URL+runtime.InboundMovePeerPath+"/reserve", bytes.NewReader(withUnknown))
	badReq.Header.Set("Authorization", "Bearer "+token)
	badReq.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
	badReq.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	badResp, err := tlsSrv.Client().Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown field in move peer Protobuf body returned HTTP %d, want 400", badResp.StatusCode)
	}
}

// SQLite keeps text that is not valid UTF-8, as an older build left it when it cut a remark to length.
// JSON carries it with a replacement sign for each bad byte, and Protobuf must not refuse it for good.
func TestBrokenTextDoesNotStopTheSync(t *testing.T) {
	ctx := t.Context()
	node, token := startWireObservingNode(t)
	master := runtime.NewRemote(node.nodeRecord(t, 1, token), nil)
	if _, err := master.ListInboundOptions(ctx); err != nil {
		t.Fatal(err)
	}
	node.takeObs()

	const broken, clean = "caf\xc3 \xff\xfe", "caf\ufffd \ufffd\ufffd"
	pushed := &model.Inbound{
		Tag: "in-broken", Remark: broken, Enable: true, Port: 24777, Protocol: model.VLESS,
		Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := master.AddInbound(ctx, pushed); err != nil {
		t.Fatalf("push: %v", err)
	}
	row, ok := nodeRow(t, "in-broken")
	if !ok || row.Remark != clean {
		t.Fatalf("the node took %q, want %q", row.Remark, clean)
	}

	db := database.GetDB()
	if err := db.Model(row).Update("remark", broken).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Host{GroupId: "g", InboundId: row.Id, Address: "a.example.com", Remark: broken}).Error; err != nil {
		t.Fatal(err)
	}
	snap, err := master.FetchTrafficSnapshot(ctx)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if got := snap.Inbounds[0].Remark; got != clean {
		t.Fatalf("snapshot remark = %q, want %q", got, clean)
	}
	groups, err := master.FetchHostGroups(ctx)
	if err != nil {
		t.Fatalf("host groups: %v", err)
	}
	if len(groups) != 1 || groups[0].Remark != clean {
		t.Fatalf("host groups = %+v, want one called %q", groups, clean)
	}
	for _, o := range node.takeObs() {
		if !wirecodec.IsProtobufMediaType(o.reqAccept) {
			t.Fatalf("%s did not go over Protobuf", o.path)
		}
	}
}
