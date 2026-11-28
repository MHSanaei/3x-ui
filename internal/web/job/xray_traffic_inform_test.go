package job

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func redirectExternalInformToTestServer(t *testing.T, server *httptest.Server) {
	t.Helper()
	old := externalInformClient
	externalInformClient = &http.Client{
		Timeout: externalInformTimeout,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}},
	}
	t.Cleanup(func() {
		externalInformClient.CloseIdleConnections()
		externalInformClient = old
	})
}

func TestExternalInformClient_StalledReceiverCancels(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	redirectExternalInformToTestServer(t, server)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	delivered := make(chan bool, 1)
	delivery := &trafficInformDelivery{id: "test", body: []byte(`{}`)}
	go func() { delivered <- (delivery.send(ctx, "http://192.0.2.1/inform") != 0) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the receiver did not start")
	}
	cancel()
	select {
	case ok := <-delivered:
		if ok {
			t.Fatal("a canceled stalled request must not acknowledge a batch")
		}
	case <-time.After(time.Second):
		t.Fatal("notification ignored cancellation")
	}
}

func TestExternalInformClient_BlocksPrivateAddress(t *testing.T) {
	delivery := &trafficInformDelivery{id: "test", body: []byte(`{}`)}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if delivery.send(ctx, "http://"+listener.Addr().String()+"/inform") != 0 {
		t.Fatal("private address accepted")
	}
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if conn, err := listener.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("notification dialed a private listener")
	}
}

func TestInformSkippedWhenNothingToReport(t *testing.T) {
	job := NewXrayTrafficJob()
	job.externalInform.enqueue(t.Context(), nil, nil)
	if job.externalInform.pending != nil {
		t.Fatal("empty traffic created a batch")
	}
}

func TestExternalInformAggregatesAndRetriesAnIdenticalBatch(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "webhook.db"))
	inform := new(externalTrafficInform)
	if err := inform.settingService.SetExternalTrafficInformEnable(true); err != nil {
		t.Fatal(err)
	}
	if err := inform.settingService.SetExternalTrafficInformURI("http://192.0.2.1/traffic"); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Setting{Key: "externalTrafficInformInterval", Value: "60"}).Error; err != nil {
		t.Fatal(err)
	}
	type request struct {
		id   string
		body []byte
	}
	requests := make(chan request, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		fail := len(requests) == 0
		requests <- request{r.Header.Get("Idempotency-Key"), body}
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	redirectExternalInformToTestServer(t, server)

	first := time.Now()
	inform.enqueue(t.Context(), []*xray.Traffic{{Tag: "shared", IsInbound: true, Up: 3}}, []*xray.ClientTraffic{{Email: "x@test", Up: 8}})
	inform.enqueue(t.Context(), []*xray.Traffic{{Tag: "shared", IsOutbound: true, Down: 4}}, []*xray.ClientTraffic{{Email: "x@test", Up: 6, Down: 2}})
	inform.deliver(t.Context(), first.Add(59*time.Second))
	if len(requests) != 0 {
		t.Fatal("notification ran before the configured interval")
	}
	inform.deliver(t.Context(), first.Add(61*time.Second))
	if len(requests) != 1 {
		t.Fatalf("requests after the due time = %d, want 1", len(requests))
	}
	inform.enqueue(t.Context(), nil, []*xray.ClientTraffic{{Email: "x@test", Up: 100}})
	inform.deliver(t.Context(), first.Add(119*time.Second))
	if len(requests) != 1 {
		t.Fatal("retry ignored backoff")
	}
	inform.deliver(t.Context(), first.Add(122*time.Second))
	if len(requests) != 2 {
		t.Fatalf("requests after backoff = %d, want 2", len(requests))
	}
	inform.deliver(t.Context(), first.Add(183*time.Second))
	if len(requests) != 3 {
		t.Fatalf("queued traffic was lost during retry, requests = %d", len(requests))
	}
	sent, retried, queued := <-requests, <-requests, <-requests
	if sent.id == "" || sent.id != retried.id || !bytes.Equal(sent.body, retried.body) || queued.id == sent.id {
		t.Fatal("delivery identities or retried bodies changed")
	}
	var payload struct {
		Clients []xray.ClientTraffic `json:"clientTraffics"`
		Traffic []xray.Traffic       `json:"inboundTraffics"`
	}
	if err := json.Unmarshal(sent.body, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Clients) != 1 || payload.Clients[0].Up != 14 || payload.Clients[0].Down != 2 || len(payload.Traffic) != 2 {
		t.Fatalf("wrong aggregate: %s", sent.body)
	}
}

func TestExternalInformContinuesAfterUnacknowledgedBatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		sends  int
	}{
		{"rejected payload", http.StatusRequestEntityTooLarge, 1},
		{"persistent server error", http.StatusServiceUnavailable, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "webhook.db"))
			inform := new(externalTrafficInform)
			if err := inform.settingService.SetExternalTrafficInformEnable(true); err != nil {
				t.Fatal(err)
			}
			if err := inform.settingService.SetExternalTrafficInformURI("http://192.0.2.1/traffic"); err != nil {
				t.Fatal(err)
			}
			requests := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				requests <- string(body)
				if bytes.Contains(body, []byte("first@test")) {
					w.WriteHeader(tc.status)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(server.Close)
			redirectExternalInformToTestServer(t, server)

			inform.enqueue(t.Context(), nil, []*xray.ClientTraffic{{Email: "first@test", Up: 1}})
			first := time.Now().Add(time.Minute)
			inform.deliver(t.Context(), first)
			inform.enqueue(t.Context(), nil, []*xray.ClientTraffic{{Email: "next@test", Up: 2}})
			for i := 1; i < 6; i++ {
				inform.deliver(t.Context(), first.Add(time.Duration(i)*time.Minute))
			}
			if len(requests) != tc.sends+1 {
				t.Fatalf("delivery attempts = %d, want %d", len(requests), tc.sends+1)
			}
			for i := 0; i < tc.sends; i++ {
				if got := <-requests; !bytes.Contains([]byte(got), []byte("first@test")) {
					t.Fatalf("attempt %d sent %s, want failed batch", i+1, got)
				}
			}
			if got := <-requests; !bytes.Contains([]byte(got), []byte("next@test")) {
				t.Fatalf("following batch lost: %s", got)
			}
		})
	}
}
