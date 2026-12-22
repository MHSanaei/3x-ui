package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/middleware"
)

// TestRemoteSendsEnvelopeWhenNodeAdvertisesCap: once a node has advertised the
// zstd capability (via a response header on any prior call), a large push is
// sent zstd-compressed with an X-Config-Sha256 of the *uncompressed* body.
func TestRemoteSendsEnvelopeWhenNodeAdvertisesCap(t *testing.T) {
	var capturedEnc, capturedHash string
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapZstd) // advertise on every response
		if r.Method == http.MethodPost {
			capturedEnc = r.Header.Get("Content-Encoding")
			capturedHash = r.Header.Get(wirecodec.HashHeader)
			capturedBody, _ = io.ReadAll(r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)

	// Prime: a prior call learns the cap from the response header.
	if _, err := r.do(context.Background(), http.MethodGet, "ping", nil); err != nil {
		t.Fatalf("prime call: %v", err)
	}

	body := url.Values{}
	body.Set("settings", strings.Repeat("x", 4096))
	if _, err := r.do(context.Background(), http.MethodPost, "panel/api/inbounds/add", body); err != nil {
		t.Fatalf("push: %v", err)
	}

	if capturedEnc != wirecodec.EncodingZstd {
		t.Fatalf("Content-Encoding = %q, want %q", capturedEnc, wirecodec.EncodingZstd)
	}
	if len(capturedHash) != 64 {
		t.Fatalf("missing/short X-Config-Sha256: %q", capturedHash)
	}
	raw, err := wirecodec.Decompress(capturedBody, 1<<20)
	if err != nil {
		t.Fatalf("server could not decompress the body: %v", err)
	}
	if string(raw) != body.Encode() {
		t.Fatalf("decompressed body mismatch: %q != %q", string(raw), body.Encode())
	}
	if wirecodec.Sha256Hex(raw) != capturedHash {
		t.Fatal("X-Config-Sha256 does not match the decompressed body")
	}
}

// TestRemoteSendsPlainWhenNoCap: a node that never advertises the cap (old
// build) receives a plain body — but the integrity hash is still attached
// (harmless to old nodes, verified by new ones).
func TestRemoteSendsPlainWhenNoCap(t *testing.T) {
	var capturedEnc, capturedHash string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			capturedEnc = r.Header.Get("Content-Encoding")
			capturedHash = r.Header.Get(wirecodec.HashHeader)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	body := url.Values{}
	body.Set("settings", strings.Repeat("x", 4096))
	if _, err := r.do(context.Background(), http.MethodPost, "panel/api/inbounds/add", body); err != nil {
		t.Fatalf("push: %v", err)
	}

	if capturedEnc != "" {
		t.Fatalf("a no-cap node must receive a plain body, got Content-Encoding=%q", capturedEnc)
	}
	if len(capturedHash) != 64 {
		t.Fatalf("integrity hash should always be sent, got %q", capturedHash)
	}
}

func TestRemoteRequiresSupportForInboundOnlyScheduledReset(t *testing.T) {
	for _, caps := range []string{wirecodec.CapZstd, wirecodec.NodeCaps} {
		t.Run(caps, func(t *testing.T) {
			var pushed bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, caps)
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					pushed = true
				}
				_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			}))
			defer srv.Close()

			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			ib := &model.Inbound{TrafficReset: "monthly", PreserveClientTraffic: new(true)}
			err := r.AddInbound(context.Background(), ib)
			if caps == wirecodec.NodeCaps {
				if err != nil || !pushed {
					t.Fatalf("capable node: pushed = %v, error = %v", pushed, err)
				}
			} else if pushed || err == nil || !strings.Contains(err.Error(), "does not support inbound-only scheduled traffic resets") {
				t.Fatalf("older node: pushed = %v, error = %v", pushed, err)
			}
		})
	}
}

// An older node ignores wireguardDevices and serves only each client's first peer, so
// the master must not push device configs that node would never back.
func TestRemoteRequiresSupportForWireguardDevices(t *testing.T) {
	const older = wirecodec.CapZstd + "," + wirecodec.CapAmneziaWGKernel + "," + wirecodec.CapPreserveClientTraffic
	const withDevices = `{"clients":[{"email":"a","wireguardDevices":[{"id":"d1"}]}]}`
	cases := []struct {
		name, caps, settings string
		wantPushed           bool
	}{
		{"capable node", wirecodec.NodeCaps, withDevices, true},
		{"older node, client with devices", older, withDevices, false},
		{"older node, no devices", older, `{"clients":[{"email":"a","wireguardDevices":[]}]}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pushed bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(wirecodec.CapsHeader, tc.caps)
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					pushed = true
				}
				_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			}))
			defer srv.Close()

			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			err := r.AddInbound(context.Background(), &model.Inbound{Protocol: model.WireGuard, Settings: tc.settings})
			if tc.wantPushed {
				if err != nil || !pushed {
					t.Fatalf("pushed = %v, error = %v", pushed, err)
				}
			} else if pushed || err == nil || !strings.Contains(err.Error(), "does not support WireGuard client devices") {
				t.Fatalf("pushed = %v, error = %v", pushed, err)
			}
		})
	}
}

// TestRemoteRefusesKernelAmneziaWGOnNodeWithoutCap: an older node drops the
// kernelMode flag and silently runs the inbound on the embedded datapath.
func TestRemoteRefusesKernelAmneziaWGOnNodeWithoutCap(t *testing.T) {
	cases := []struct {
		name       string
		caps       string
		kernel     bool
		wantRefuse bool
	}{
		{"old node, kernel inbound", wirecodec.CapZstd, true, true},
		{"node without any caps, kernel inbound", "", true, true},
		{"kernel-capable node, kernel inbound", wirecodec.NodeCaps, true, false},
		{"old node, embedded inbound", wirecodec.CapZstd, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pushed bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.caps != "" {
					w.Header().Set(wirecodec.CapsHeader, tc.caps)
				}
				if r.Method == http.MethodPost {
					pushed = true
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			}))
			defer srv.Close()

			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			err := r.AddInbound(context.Background(), datapathInbound(t, 1, 51820, tc.kernel))
			if refused := err != nil && strings.Contains(err.Error(), "does not support AmneziaWG kernel mode"); refused != tc.wantRefuse {
				t.Fatalf("refused = %v (err %v), want %v", refused, err, tc.wantRefuse)
			}
			if pushed == tc.wantRefuse {
				t.Fatalf("inbound pushed = %v, want %v", pushed, !tc.wantRefuse)
			}
		})
	}
}

func TestInboundEnvelopeCompactsOnlyWireJSON(t *testing.T) {
	const label = "unknown field with + signs"
	const raw = `{
		"clients": [], "future": { "counter": 9007199254740993, "label": "` + label + `" }
	}`
	const compact = `{"clients":[],"future":{"counter":9007199254740993,"label":"` + label + `"}}`
	ib := &model.Inbound{Settings: raw, StreamSettings: `{ "network": "tcp" }`}
	wire := wireInbound(ib, 0)
	if wire.Get("settings") != compact || ib.Settings != raw {
		t.Fatalf("wire settings = %q, stored settings = %q", wire.Get("settings"), ib.Settings)
	}
	same := *ib
	same.Settings = compact
	if wireFingerprint(wire) != wireFingerprint(wireInbound(&same, 0)) {
		t.Fatal("whitespace-only changes altered the reconcile fingerprint")
	}
}

func TestInboundEnvelopeKeepsIncompressibleBodyWithinWireLimit(t *testing.T) {
	raw := make([]byte, wirecodec.MaxDecodedConfigBytes)
	entropy := rand.NewChaCha8([32]byte{1})
	if _, err := entropy.Read(raw); err != nil {
		t.Fatal(err)
	}
	if compressed := wirecodec.Compress(raw); len(compressed) <= len(raw) {
		t.Fatalf("fixture did not expand under zstd: %d <= %d", len(compressed), len(raw))
	}
	body, compressed, err := compressConfigIfSmaller(t.Context(), raw)
	if err != nil || compressed || !bytes.Equal(body, raw) {
		t.Fatalf("exact-limit request did not keep the original body: compressed=%t bytes=%d err=%v", compressed, len(body), err)
	}
}

func TestInboundEnvelopeRejectsOversizeBeforeSending(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(wirecodec.ConfigLimitHeader, "64")
		if r.Method == http.MethodPost {
			requests.Add(1)
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	path := "panel/api/inbounds/add"
	// Each + becomes three bytes after form encoding.
	if _, err := r.do(ctx, http.MethodPost, path, url.Values{"settings": {strings.Repeat("+", 18) + "a"}}); err != nil {
		t.Fatalf("exact 64-byte request: %v", err)
	}
	_, err := r.do(ctx, http.MethodPost, path, url.Values{"settings": {strings.Repeat("+", 18) + "aa"}})
	requireConfigSizeError(t, err, 65, 64, inboundConfigLimitPreflight)
	if requests.Load() != 1 {
		t.Fatalf("server received %d requests, want 1", requests.Load())
	}
}

func TestInboundEnvelopeProtobufDecodedLimit(t *testing.T) {
	const limit = 64
	var configPosts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set(wirecodec.ConfigLimitHeader, "64")
		if isInboundConfigPush(req.Method, strings.TrimPrefix(req.URL.Path, "/")) {
			configPosts.Add(1)
		}
		writeFakeProto(w, http.StatusOK, &nodepb.Envelope{Success: true})
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	// A short bytes field takes one tag byte and one length byte.
	body := &nodepb.InboundConfigPushRequest{Settings: strings.Repeat("a", limit-2)}
	if got := proto.Size(body); got != limit {
		t.Fatalf("fixture size = %d, want %d", got, limit)
	}
	const path = "panel/api/inbounds/add"
	if _, err := r.do(ctx, http.MethodPost, path, body); err != nil {
		t.Fatalf("exact-limit protobuf: %v", err)
	}
	body.Settings += "a"
	_, err := r.do(ctx, http.MethodPost, path, body)
	requireConfigSizeError(t, err, limit+1, limit, inboundConfigLimitPreflight)
	if got := configPosts.Load(); got != 1 {
		t.Fatalf("server received %d config requests, want 1", got)
	}
	if _, err := r.do(ctx, http.MethodPost, "other-protobuf-route", body); err != nil {
		t.Fatalf("non-inbound protobuf was rejected: %v", err)
	}
}

func requireConfigSizeError(t *testing.T, err error, size, limit int, origin string) {
	t.Helper()
	var outcome *InboundConfigTooLargeError
	want := InboundConfigTooLargeError{EncodedBytes: size, LimitBytes: limit, Origin: origin}
	if !errors.As(err, &outcome) || *outcome != want {
		t.Fatalf("size error = %v, want %+v", err, want)
	}
}

func TestInboundEnvelopeRefreshesAdvertisement(t *testing.T) {
	var advertised atomic.Pointer[string]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if value := *advertised.Load(); value != "" {
			w.Header().Set(wirecodec.ConfigLimitHeader, value)
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapZstd)
		}
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ceiling := wirecodec.MaxDecodedConfigBytes
	if r.inboundConfigLimit() != ceiling {
		t.Fatal("new peer did not start at the default limit")
	}
	for _, tc := range []struct {
		header string
		want   int
	}{
		{"2048", 2048},
		{"1024", 1024},
		{"4096", 4096},
		{"", ceiling},
		{"1024", 1024},
		{"invalid", ceiling},
		{"-5", ceiling},
		{"0", ceiling},
		{strconv.Itoa(ceiling + 1), ceiling},
		{"9999999999999999999999999999", ceiling},
	} {
		advertised.Store(&tc.header)
		if _, err := r.do(t.Context(), http.MethodGet, "ping", nil); err != nil {
			t.Fatal(err)
		}
		if got := r.inboundConfigLimit(); got != tc.want || r.nodeSupportsZstd() != (tc.header != "") {
			t.Fatalf("advertisement %q: limit=%d zstd=%t", tc.header, got, r.nodeSupportsZstd())
		}
	}
}

func TestInboundEnvelopeOnlyLearnsConfirmedRejection(t *testing.T) {
	const response = `{"success":false,"code":"CONFIG_TOO_LARGE","limitBytes":64}`
	for _, tc := range []struct {
		name, header, body string
		confirmed          bool
	}{
		{"no header", "", response, true},
		{"proxy reply", "64", "too large", false},
		{"mismatched header", "63", response, false},
		{"invalid header", "-1", response, false},
		{"missing success", "64", `{"code":"CONFIG_TOO_LARGE","limitBytes":64}`, false},
		{"oversized reply", "64", response + strings.Repeat(" ", errBodyDiagBytes), false},
		{"not smaller than request", "128", `{"success":false,"code":"CONFIG_TOO_LARGE","limitBytes":128}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(wirecodec.ConfigLimitHeader, tc.header)
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			payload := url.Values{"settings": {strings.Repeat("x", 100)}}
			_, err := r.do(t.Context(), http.MethodPost, "panel/api/inbounds/add", payload)
			if tc.confirmed {
				requireConfigSizeError(t, err, len(payload.Encode()), 64, inboundConfigLimitReceiver)
				if r.inboundConfigLimit() != 64 {
					t.Fatal("confirmed limit was not learned")
				}
			} else {
				var status *remoteHTTPError
				if !errors.As(err, &status) || status.code != http.StatusRequestEntityTooLarge ||
					r.inboundConfigLimit() != wirecodec.MaxDecodedConfigBytes {
					t.Fatalf("unconfirmed 413 changed classification or limit: %v", err)
				}
			}
		})
	}
}

func TestInboundEnvelopeRejectedUpdateDoesNotAdvanceFingerprint(t *testing.T) {
	old := model.Inbound{Tag: "edge", Protocol: model.VLESS, Settings: `{"clients":[]}`}
	desired := old
	desired.Settings = `{"clients":[],"note":"` + strings.Repeat("+", 2048) + `"}`
	limit := len(wireInbound(&old, 0).Encode()) + 64
	var maxSize, updates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		current := int(maxSize.Load())
		if current > 0 {
			w.Header().Set(wirecodec.ConfigLimitHeader, strconv.Itoa(current))
		}
		if req.URL.Path == "/panel/api/inbounds/update/7" {
			updates.Add(1)
			if current > 0 && req.ContentLength > int64(current) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = fmt.Fprintf(w, `{"success":false,"code":"CONFIG_TOO_LARGE","limitBytes":%d,"msg":"untrusted peer text"}`, current)
				return
			}
		}
		_, _ = io.WriteString(w, `{"success":true,"obj":{"id":7,"tag":"edge"}}`)
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ctx := t.Context()
	if err := r.AddInbound(ctx, &old); err != nil {
		t.Fatal(err)
	}
	original := r.pushedFP[old.Tag].fingerprint
	maxSize.Store(int32(limit))
	clock := time.Unix(123, 0)
	reconcile := func() (bool, error) {
		return r.reconcileInboundAt(ctx, &desired, true, func() time.Time { return clock })
	}
	for i, origin := range []string{inboundConfigLimitReceiver, inboundConfigLimitPreflight} {
		pushed, err := reconcile()
		requireConfigSizeError(t, err, len(wireInbound(&desired, r.node.Id).Encode()), limit, origin)
		if pushed || strings.Contains(err.Error(), "untrusted peer text") || updates.Load() != 1 ||
			original == "" || r.pushedFP[old.Tag].fingerprint != original {
			t.Fatalf("attempt %d changed successful state or retried over the network: %v", i, err)
		}
		retry := r.inboundRetries[desired.Tag]
		wantDelay := 15 * time.Second << i
		if delay := retry.next.Sub(clock); retry.attempt != i+1 || delay < wantDelay || delay >= wantDelay+2*time.Second {
			t.Fatalf("size rejection %s got retry %d after %s, want attempt %d and %s plus jitter", origin, retry.attempt, delay, i+1, wantDelay)
		}
		if pushed, err := reconcile(); pushed || !errors.Is(err, ErrInboundReconcileCoolingDown) || updates.Load() != 1 {
			t.Fatalf("size rejection %s bypassed cooldown: pushed=%t, err=%v, updates=%d", origin, pushed, err, updates.Load())
		}
		clock = retry.next
	}
	old.Remark = "smaller edit"
	if pushed, err := r.ReconcileInbound(ctx, &old, true); err != nil || !pushed || updates.Load() != 2 {
		t.Fatalf("smaller desired payload did not recover: pushed=%t err=%v", pushed, err)
	}
	maxSize.Store(0)
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	if pushed, err := r.ReconcileInbound(ctx, &desired, true); err != nil || !pushed || updates.Load() != 3 {
		t.Fatalf("capability refresh did not unblock update: pushed=%t err=%v", pushed, err)
	}
	if pushed, err := r.ReconcileInbound(ctx, &desired, true); err != nil || pushed || updates.Load() != 3 {
		t.Fatalf("success was not stamped: pushed=%t err=%v", pushed, err)
	}
}

func TestInboundEnvelopeLargeAddAndUpdate(t *testing.T) {
	const members = 4000
	clients := make([]map[string]string, 0, members)
	for i := range members {
		clients = append(clients, map[string]string{
			"email":   fmt.Sprintf("fixture-%04d@example.test", i),
			"id":      fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
			"comment": strings.Repeat("synthetic member + ", 12),
		})
	}
	settings, err := json.MarshalIndent(map[string]any{"clients": clients}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{Tag: "edge", Protocol: model.VLESS, Settings: string(settings)}
	var received atomic.Int32
	router := gin.New()
	router.Use(middleware.ConfigEnvelopeMiddleware())
	router.GET("/ping", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"success": true}) })
	check := func(c *gin.Context) {
		var settingsText string
		var raw []byte
		if wirecodec.IsProtobufMediaType(c.GetHeader("Content-Type")) {
			body, rerr := io.ReadAll(c.Request.Body)
			if rerr != nil {
				t.Error(rerr)
				return
			}
			var pbReq nodepb.InboundConfigPushRequest
			if uerr := proto.Unmarshal(body, &pbReq); uerr != nil {
				t.Error(uerr)
				return
			}
			raw = body
			settingsText = pbReq.Settings
		} else {
			if err := c.Request.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			form := c.Request.PostForm
			raw = []byte(form.Encode())
			settingsText = form.Get("settings")
		}
		var roster struct{ Clients []map[string]string }
		if err := json.Unmarshal([]byte(settingsText), &roster); err != nil ||
			len(roster.Clients) != members || roster.Clients[members-1]["email"] != clients[members-1]["email"] {
			t.Errorf("receiver lost roster data: clients=%d err=%v", len(roster.Clients), err)
		}
		if got := c.Request.ContentLength; got != int64(len(raw)) || got < 1<<20 ||
			c.GetHeader(wirecodec.HashHeader) != wirecodec.Sha256Hex(raw) {
			t.Errorf("invalid decoded body, decoded bytes=%d expected bytes=%d", got, len(raw))
		}
		received.Add(1)
		c.JSON(http.StatusOK, gin.H{"success": true, "obj": gin.H{"id": 7, "tag": ib.Tag}})
	}
	router.POST("/panel/api/inbounds/add", check)
	router.POST("/panel/api/inbounds/update/7", check)
	srv := httptest.NewServer(router)
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	if _, err := r.do(t.Context(), http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	if err := r.AddInbound(t.Context(), ib); err != nil {
		t.Fatal(err)
	}
	update := *ib
	update.Remark = "edited"
	if err := r.UpdateInbound(t.Context(), ib, &update); err != nil {
		t.Fatal(err)
	}
	if received.Load() != 2 || ib.Settings != string(settings) || update.Settings != string(settings) {
		t.Fatalf("add/update changed stored settings or skipped handler: received=%d", received.Load())
	}
}

func TestInboundEnvelopePreservesTLSNumbersAndMalformedJSON(t *testing.T) {
	const stream = `{"tlsSettings":{"certificates":[
		{"certificate":["inline"],"key":["inline"],"certificateFile":"/master.crt","keyFile":"/master.key"},
		{"certificateFile":"/node.crt","keyFile":"/node.key"}]},"counter":9007199254740993}`
	const want = `{"counter":9007199254740993,"tlsSettings":{"certificates":[{"certificate":["inline"],"key":["inline"]},{"certificateFile":"/node.crt","keyFile":"/node.key"}]}}`
	const sniffing = `{ "enabled": true }`
	const malformed = ` { "invalid": ] `
	ib := &model.Inbound{Settings: malformed, StreamSettings: stream, Sniffing: sniffing}
	form := wireInbound(ib, 0)
	if form.Get("streamSettings") != want || ib.StreamSettings != stream ||
		form.Get("sniffing") != `{"enabled":true}` || ib.Sniffing != sniffing || form.Get("settings") != malformed {
		t.Fatalf("wire transformations changed data: %v", form)
	}
	bad := wireInbound(&model.Inbound{StreamSettings: malformed, Sniffing: malformed}, 0)
	if bad.Get("streamSettings") != malformed || bad.Get("sniffing") != malformed {
		t.Fatal("malformed JSON did not pass through unchanged")
	}
}

func TestInboundEnvelopePeerChangeClearsNegotiation(t *testing.T) {
	m := NewManager(LocalDeps{})
	node := &model.Node{Id: 1, Guid: "old"}
	old, err := m.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	headers := make(http.Header)
	headers.Set(wirecodec.ConfigLimitHeader, "1024")
	headers.Set(wirecodec.CapsHeader, wirecodec.CapZstd)
	old.recordCaps(headers)

	replaced := *node
	replaced.Guid = "new"
	next, err := m.RemoteFor(&replaced)
	if err != nil {
		t.Fatal(err)
	}
	if next == old || next.inboundConfigLimit() != wirecodec.MaxDecodedConfigBytes || next.nodeSupportsZstd() {
		t.Fatal("replacement peer inherited old capabilities")
	}
}

func TestRemotePinsRequestFormatAndIgnoresOldIdentityCaps(t *testing.T) {
	var peer *Remote
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		wantProto := wirecodec.IsProtobufMediaType(req.Header.Get("Content-Type"))
		if got := wirecodec.AcceptsProtobuf(req.Header.Get("Accept")); got != wantProto {
			t.Errorf("request %s picked inconsistent formats", req.URL.Path)
		}
		w.Header().Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
		if req.URL.Path == "/old-identity" {
			peer.invalidateSnapshotIdentity()
			w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
			wire, err := proto.Marshal(&nodepb.Envelope{Success: true})
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = w.Write(wire)
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	peer = NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	caps := http.Header{}
	caps.Set(wirecodec.CapsHeader, wirecodec.CapProtobuf)
	peer.recordCaps(caps)
	// A body already encoded as form stays JSON even if a heartbeat now allows Protobuf.
	if _, err := peer.do(t.Context(), http.MethodPost, "legacy-body", url.Values{"tag": {"x"}}); err != nil {
		t.Fatal(err)
	}
	// A request built while Protobuf was supported stays typed during a capability drop.
	peer.clearProtobufSupport()
	if _, err := peer.do(t.Context(), http.MethodPost, "old-identity", &nodepb.GuardedRemarkRequest{Tag: "x"}); err != nil {
		t.Fatal(err)
	}
	if peer.nodeSupportsProtobuf() {
		t.Fatal("response from an invalidated peer republished its capability")
	}
}
