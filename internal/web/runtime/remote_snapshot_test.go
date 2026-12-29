package runtime

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
)

// A poll over the list tells no counter epochs. When every new connection began with one, the panel lost the
// epochs it had on record each time.
func TestRemoteSnapshotNegotiatesUnchangedStructure(t *testing.T) {
	full, compact := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		switch r.URL.Path {
		case "/panel/api/inbounds/list":
			full++
			fmt.Fprint(w, `{"success":true,"obj":[{"id":7,"tag":"edge","settings":{"clients":[]},"clientStats":[]}]}`)
		case "/panel/api/inbounds/trafficSnapshot":
			compact++
			structure := `{"inbounds":[{"id":7,"tag":"edge","settings":{"clients":[]}}],"attachments":[]}`
			if r.URL.Query().Get("revision") == "revision1" {
				structure = "null"
			}
			fmt.Fprintf(w, `{"success":true,"obj":{"version":1,"revision":"revision1","structure":%s,"inboundTraffic":[{"id":7,"up":%d,"down":0,"counterEpoch":4}],"clients":[],"lastOnlineMap":{},"onlineTree":{},"activeInboundTree":{}}}`, structure, compact)
		default:
			fmt.Fprint(w, `{"success":true,"obj":{}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	for i := range 3 {
		snapshot, err := remote.FetchTrafficSnapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(snapshot.Inbounds) != 1 || snapshot.Inbounds[0].Tag != "edge" {
			t.Fatalf("lost structure: %+v", snapshot)
		}
		if got := snapshot.Inbounds[0]; got.Up != int64(i+1) || got.CounterEpoch != 4 {
			t.Fatalf("poll %d counted %d of epoch %d, want %d of epoch 4", i, got.Up, got.CounterEpoch, i+1)
		}
		snapshot.Inbounds[0].Tag = "caller-modified"
	}
	if full != 0 || compact != 3 {
		t.Fatalf("full=%d compact=%d, want 3 compact snapshots", full, compact)
	}
}

func TestRemoteSnapshotOnlyUnsupportedFallsBack(t *testing.T) {
	for _, code := range []int{404, 405, 401, 403, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			full, compact := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
				switch req.URL.Path {
				case "/panel/api/inbounds/trafficSnapshot":
					compact++
					http.Error(w, "blocked", code)
				case "/panel/api/inbounds/list":
					full++
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
				default:
					fmt.Fprint(w, `{"success":true,"obj":{}}`)
				}
			}))
			defer server.Close()
			remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
			remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
			for range 3 {
				snap, err := remote.FetchTrafficSnapshot(context.Background())
				if code == 404 || code == 405 {
					if err != nil || len(snap.Inbounds) != 0 {
						t.Fatalf("fallback: %v %+v", err, snap)
					}
				} else {
					var status *remoteHTTPError
					if snap != nil || !errors.As(err, &status) || status.code != code {
						t.Fatalf("masked error: %+v %v", snap, err)
					}
				}
			}
			if code == 404 || code == 405 {
				if compact != 1 || full != 3 {
					t.Fatalf("404 storm or no fallback: compact=%d full=%d", compact, full)
				}
			} else if full != 0 || compact != 3 {
				t.Fatalf("auth/server error downgraded: compact=%d full=%d", compact, full)
			}
		})
	}
}

func TestRemoteSnapshotRejectsUnknownPartialAndRecovers(t *testing.T) {
	var tick atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		switch tick.Add(1) {
		case 1:
			w.Header().Set(wirecodec.ConfigLimitHeader, "1024")
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		case 2:
			w.Header().Set(wirecodec.ConfigLimitHeader, "2048")
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"unknown","clients":[],"inboundTraffic":[]}}`)
		default:
			if req.URL.Query().Get("revision") != "" {
				t.Error("failed snapshot retained revision")
			}
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"two","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(context.Background())
	if err != nil || first.Inbounds == nil || len(first.Inbounds) != 0 {
		t.Fatalf("valid empty rejected: %+v %v", first, err)
	}
	if got := remote.inboundConfigLimit(); got != 1024 {
		t.Fatalf("valid snapshot limit = %d", got)
	}
	bad, err := remote.FetchTrafficSnapshot(context.Background())
	if bad != nil || err == nil || !strings.Contains(err.Error(), "no matching structure") {
		t.Fatalf("unknown partial trusted: %+v %v", bad, err)
	}
	if got := remote.inboundConfigLimit(); got != 1024 {
		t.Fatalf("invalid snapshot published limit = %d", got)
	}
	last, err := remote.FetchTrafficSnapshot(context.Background())
	if err != nil || last.Inbounds == nil || last.StructuralRevision == first.StructuralRevision {
		t.Fatalf("recovery failed: %+v %v", last, err)
	}
	if got := remote.inboundConfigLimit(); got != wirecodec.MaxDecodedConfigBytes {
		t.Fatalf("missing advertisement did not restore default: %d", got)
	}
}

func TestRemoteSnapshotConcurrentWaitHonorsDeadline(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		close(entered)
		<-release
		fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	done := make(chan error, 1)
	go func() { _, err := remote.FetchTrafficSnapshot(context.Background()); done <- err }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	snap, err := remote.FetchTrafficSnapshot(ctx)
	close(release)
	if snap != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait ignored cancellation: %+v %v", snap, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRemoteSnapshotRetainsRevisionAcrossInterruptedBody(t *testing.T) {
	var tick atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		switch tick.Add(1) {
		case 1:
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		case 2:
			w.Header().Del("X-3x-Node-Caps")
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `{"success":true`)
		case 3:
			if got := req.URL.Query().Get("revision"); got != "one" {
				t.Errorf("recovery requested revision %q, want one", got)
			}
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","clients":[],"inboundTraffic":[]}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if partial, err := remote.FetchTrafficSnapshot(t.Context()); err == nil || partial != nil {
		t.Fatalf("accepted interrupted body: %+v %v", partial, err)
	}
	last, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil || last.StructuralRevision != first.StructuralRevision {
		t.Fatalf("compact recovery failed: %+v %v", last, err)
	}
}

func TestRemoteSnapshotRetainsRevisionAcrossHeaderTimeout(t *testing.T) {
	var tick atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		switch tick.Add(1) {
		case 1:
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"known","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		case 2:
			<-req.Context().Done()
		default:
			if got := req.URL.Query().Get("revision"); got != "known" {
				t.Errorf("recovery revision = %q, want known", got)
			}
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"known","clients":[],"inboundTraffic":[]}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if snapshot, err := remote.FetchTrafficSnapshot(ctx); snapshot != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("header timeout: %+v %v", snapshot, err)
	}
	recovered, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil || recovered.StructuralRevision != first.StructuralRevision {
		t.Fatalf("compact recovery: %+v %v", recovered, err)
	}
}

func TestSnapshotExpansionRequiresCompleteCounters(t *testing.T) {
	structure := &NodeSnapshotStructure{Inbounds: []*model.Inbound{{Id: 1}, {Id: 2}}, Attachments: []NodeSnapshotAttachment{{InboundID: 2, Email: "shared"}}}
	wire := NodeTrafficSnapshotV1{InboundTraffic: []NodeInboundTraffic{{ID: 1}}, Clients: []NodeClientTraffic{}}
	if snap, err := wire.expand(t.Context(), structure); snap != nil || err == nil || err.Error() != "missing snapshot inbound counters" {
		t.Fatalf("incomplete accepted: %+v %v", snap, err)
	}
	wire.InboundTraffic = append(wire.InboundTraffic, NodeInboundTraffic{ID: 2})
	wire.Clients = []NodeClientTraffic{{InboundID: 1, Email: "shared", Up: 50}, {InboundID: 1, Email: ""}, {InboundID: 2, Email: ""}}
	snap, err := wire.expand(t.Context(), structure)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Inbounds[0].ClientStats) != 2 || len(snap.Inbounds[1].ClientStats) != 2 || snap.Inbounds[1].ClientStats[1].Up != 50 {
		t.Fatalf("lost shared/orphan stats: %+v", snap.Inbounds)
	}
}

// Interrupted cold transfers teach nothing about the peer's size, so the full
// window stays until a complete one arrives; a fast one sizes it to normal.
func TestColdSnapshotKeepsTheFullWindowUntilACompleteFetch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		if calls.Add(1) <= 3 {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `{"success":true`)
			return
		}
		fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"cold","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	const normal = 5 * time.Second
	for range 3 {
		if snap, err := remote.FetchTrafficSnapshot(t.Context()); err == nil || snap != nil {
			t.Fatalf("accepted interrupted cold snapshot: %+v %v", snap, err)
		}
		if got := remote.SnapshotFetchBudget(normal); got != maxSnapshotFetchTimeout {
			t.Fatalf("cold budget = %v, want the full window %v", got, maxSnapshotFetchTimeout)
		}
	}
	if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remote.SnapshotFetchBudget(normal); got != normal {
		t.Fatalf("budget after a fast complete fetch = %v, want %v", got, normal)
	}
}

func TestRemoteSnapshotRejectsTruncatedUnchangedCounters(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		if calls.Add(1) == 1 {
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[{"id":1,"tag":"edge","settings":{"clients":[]}}],"attachments":[]},"inboundTraffic":[{"id":1}],"clients":[{"id":1,"inboundId":1,"email":"one","up":100}]}}`)
		} else {
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","inboundTraffic":[{"id":1}],"clients":[]}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(context.Background())
	if err != nil || len(first.Inbounds[0].ClientStats) != 1 {
		t.Fatalf("initial counters: %+v %v", first, err)
	}
	partial, err := remote.FetchTrafficSnapshot(context.Background())
	if partial != nil || err == nil || err.Error() != "traffic snapshot omitted client counters" {
		t.Fatalf("partial counters could reach full merge: %+v %v", partial, err)
	}
}

func TestLegacySnapshotOnlyUnsupportedActivityEnablesNodeWideAttribution(t *testing.T) {
	for _, code := range []int{200, 404, 405, 403, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/panel/api/inbounds/list", "/panel/api/clients/onlines":
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
				case "/panel/api/clients/onlinesByGuid":
					http.NotFound(w, req)
				case "/panel/api/clients/activeInbounds":
					if code == http.StatusOK {
						fmt.Fprint(w, `{"success":true,"obj":{"online-guid":[],"legacy-descendant":null}}`)
					} else {
						w.WriteHeader(code)
					}
				default:
					fmt.Fprint(w, `{"success":true,"obj":{}}`)
				}
			}))
			defer server.Close()
			remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
			snapshot, err := remote.FetchTrafficSnapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if want := code == 404 || code == 405; snapshot.LegacyInboundActivity != want {
				t.Fatalf("legacy activity=%v, want %v", snapshot.LegacyInboundActivity, want)
			}
			if code == http.StatusOK {
				if idle := snapshot.ActiveInboundTree["online-guid"]; idle == nil || len(idle) != 0 {
					t.Fatalf("lost successful idle sample: %v", snapshot.ActiveInboundTree)
				}
				if legacy, present := snapshot.ActiveInboundTree["legacy-descendant"]; !present || legacy != nil {
					t.Fatalf("lost confirmed legacy descendant: %v", snapshot.ActiveInboundTree)
				}
			}
		})
	}
}

// The warm cache must survive repeated transport failures and earn a bounded
// retry budget even when the peer's next response has a different revision.
func TestWarmSnapshotRetryBudgetRecoversChangedRevision(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		tick := calls.Add(1)
		if tick > 1 && tick <= 6 && req.URL.Query().Get("revision") != "one" {
			t.Errorf("cached revision lost on attempt %d", tick)
		}
		switch {
		case tick == 1:
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		case tick <= 5:
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `{"success":true`)
		default:
			fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"two","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
		}
	}))
	defer server.Close()
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const normal = 4 * time.Second
	for _, want := range []time.Duration{8 * time.Second, 16 * time.Second, 30 * time.Second, 30 * time.Second} {
		if snap, err := remote.FetchTrafficSnapshot(t.Context()); err == nil || snap != nil {
			t.Fatalf("accepted interrupted warm response: %+v %v", snap, err)
		}
		if got := remote.SnapshotFetchBudget(normal); got != want {
			t.Fatalf("warm budget = %v, want %v", got, want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := remote.FetchTrafficSnapshot(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	recovered, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil || recovered.StructuralRevision == first.StructuralRevision {
		t.Fatalf("changed revision recovery: %+v %v", recovered, err)
	}
	for range 11 {
		ctx, cancel := context.WithTimeout(t.Context(), remote.SnapshotFetchBudget(normal))
		_, err := remote.FetchTrafficSnapshot(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := remote.SnapshotFetchBudget(normal); got != normal {
		t.Fatalf("fast recovery did not decay to normal: %v, want %v", got, normal)
	}
}

func TestSnapshotAdaptiveDeadlinesCoverHeadersBodyAndChangedResponse(t *testing.T) {
	const first = `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`
	const changed = `{"success":true,"obj":{"version":1,"revision":"two","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`
	var calls atomic.Int32
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		attempt := calls.Add(1)
		if attempt > 1 && req.URL.Query().Get("revision") != "one" {
			t.Errorf("attempt %d lost the warm revision", attempt)
		}
		switch attempt {
		case 1:
			fmt.Fprint(w, first)
		case 2:
			<-req.Context().Done()
		case 3:
			fmt.Fprint(w, `{"success":true`)
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			<-req.Context().Done()
		case 4:
			close(entered)
			<-req.Context().Done()
		case 5:
			timer := time.NewTimer(225 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-req.Context().Done():
			case <-timer.C:
				fmt.Fprint(w, changed)
			}
		}
	}))
	t.Cleanup(server.Close)
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	initial, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	const normal = 150 * time.Millisecond
	for i, stage := range []string{"headers", "body"} {
		base, diagnostic := snapshotdiag.New(t.Context())
		ctx, cancel := context.WithTimeout(base, remote.SnapshotFetchBudget(normal))
		snap, err := remote.FetchTrafficSnapshot(ctx)
		cancel()
		if snap != nil || SnapshotFetchFailure(err) != "deadline" || diagnostic.Stage != stage ||
			remote.SnapshotFetchBudget(normal) != normal<<uint(i+1) {
			t.Fatalf("attempt %d: phase=%s err=%v budget=%v", i, diagnostic.Stage, err, remote.SnapshotFetchBudget(normal))
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := remote.FetchTrafficSnapshot(ctx); done <- err }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("request did not reach cancellation point")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || remote.SnapshotFetchBudget(normal) != 4*normal {
		t.Fatalf("active cancellation changed the budget: %v", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), remote.SnapshotFetchBudget(normal))
	defer cancel()
	started := time.Now()
	snap, err := remote.FetchTrafficSnapshot(ctx)
	if err != nil || snap.StructuralRevision == initial.StructuralRevision || remote.SnapshotFetchBudget(normal) != 4*normal {
		t.Fatalf("changed full response did not recover: %v", err)
	}
	t.Logf("warm recovery after 2 deadline failures and 1 cancellation: %v (normal deadline %v)", time.Since(started), normal)
}

func TestSnapshotEpochChangeInvalidatesInterruptedFetch(t *testing.T) {
	for _, kind := range []string{"capability", "identity"} {
		t.Run(kind, func(t *testing.T) {
			entered := make(chan struct{})
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
				switch calls.Add(1) {
				case 1, 3:
					if rev := req.URL.Query().Get("revision"); rev != "" {
						t.Errorf("expected a cold revision after epoch invalidation, got %s", rev)
					}
					fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
				case 2:
					close(entered)
					<-req.Context().Done()
				}
			}))
			t.Cleanup(server.Close)
			node := nodeForPlainServer(t, server, "verify", "token")
			mgr := NewManager(LocalDeps{})
			remote, err := mgr.RemoteFor(node)
			if err != nil {
				t.Fatal(err)
			}
			header := http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}}
			remote.recordCaps(header)
			if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { _, err := remote.FetchTrafficSnapshot(ctx); done <- err }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("fetch did not enter server")
			}
			if kind == "identity" {
				mgr.InvalidateNodeSnapshot(node.Id)
			} else {
				remote.recordCaps(http.Header{})
				remote.recordCaps(header)
			}
			cancel()
			if err := <-done; SnapshotFetchFailure(err) != kind || remote.SnapshotFetchBudget(time.Second) != maxSnapshotFetchTimeout {
				t.Fatalf("interruption obscured %s change: %v", kind, err)
			}
			if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := remote.SnapshotFetchBudget(time.Second); got != time.Second {
				t.Fatalf("budget after the %s change settled = %v, want %v", kind, got, time.Second)
			}
		})
	}
}

func TestSnapshotNonDeadlineFailureDoesNotGrowBudget(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusOK} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if !strings.HasSuffix(req.URL.Path, "/trafficSnapshot") {
					t.Error("invalid compact response triggered legacy fallback")
				}
				w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
				if calls.Add(1) == 1 {
					fmt.Fprint(w, `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`)
					return
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{"success":true,"obj":{"clients":`)
			}))
			t.Cleanup(server.Close)
			remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
			remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
			if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := "auth"
			if status == http.StatusOK {
				want = "protocol"
			}
			if _, err := remote.FetchTrafficSnapshot(t.Context()); SnapshotFetchFailure(err) != want ||
				remote.snapshotRevision != "" || remote.SnapshotFetchBudget(time.Second) != time.Second {
				t.Fatalf("semantic failure: want %s, got %v", want, err)
			}
		})
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&remoteRequestError{errors.New("permanent transport failure")}, "transport"},
		{&remoteRequestError{&tls.CertificateVerificationError{Err: errors.New("certificate verification failed")}}, "auth"},
	} {
		if got := SnapshotFetchFailure(tc.err); got != tc.want || retryableSnapshotInterruption(tc.err) {
			t.Errorf("request failure classification = %s, want %s", got, tc.want)
		}
	}
	for _, err := range []error{syscall.ECONNREFUSED, syscall.ECONNRESET, context.Canceled} {
		if interrupted := remoteIOError(err); retryableSnapshotInterruption(interrupted) {
			t.Errorf("fast or canceled interruption increased budget: %v", interrupted)
		}
	}
}

func TestSnapshotBudgetHoldsForSlowSuccessesAndDecaysWithHeadroom(t *testing.T) {
	remote := &Remote{}
	remote.snapshotBudgetSteps.Store(1)
	for range 10 {
		remote.observeSnapshotSuccess(1200*time.Millisecond, 2*time.Second)
	}
	if got := remote.SnapshotFetchBudget(time.Second); got != 2*time.Second {
		t.Fatalf("slow successes lost their learned budget: %v", got)
	}
	for range 2 {
		remote.observeSnapshotSuccess(200*time.Millisecond, 2*time.Second)
	}
	remote.observeSnapshotSuccess(800*time.Millisecond, 2*time.Second)
	for range 2 {
		remote.observeSnapshotSuccess(200*time.Millisecond, 2*time.Second)
	}
	if got := remote.SnapshotFetchBudget(time.Second); got != 2*time.Second {
		t.Fatalf("a slow success did not restart the decay streak: %v", got)
	}
	remote.observeSnapshotSuccess(200*time.Millisecond, 2*time.Second)
	if got := remote.SnapshotFetchBudget(time.Second); got != time.Second {
		t.Fatalf("three fast successes did not decay the learned budget: %v", got)
	}
}

func TestSnapshotBudgetSurvivesCountersAndCacheInvalidation(t *testing.T) {
	const full = `{"success":true,"obj":{"version":1,"revision":"one","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`
	const counters = `{"success":true,"obj":{"version":1,"revision":"one","clients":[],"inboundTraffic":[]}}`
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		switch calls.Add(1) {
		case 2:
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, `{"success":true`)
		case 1, 9:
			if req.URL.Query().Get("revision") != "" {
				t.Error("cold request carried an old revision")
			}
			fmt.Fprint(w, full)
		case 8:
			fmt.Fprint(w, `{"success":true,"obj":null}`)
		default:
			fmt.Fprint(w, counters)
		}
	}))
	t.Cleanup(server.Close)
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	const normal = time.Second
	poll := func(wantKind, wantFailure string, wantBudget time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), remote.SnapshotFetchBudget(normal))
		defer cancel()
		ctx, diag := snapshotdiag.New(ctx)
		_, err := remote.FetchTrafficSnapshot(ctx)
		failure := ""
		if err != nil {
			failure = SnapshotFetchFailure(err)
		}
		if diag.Response != wantKind || failure != wantFailure {
			t.Fatalf("response=%s failure=%s (%v), want %s/%s", diag.Response, failure, err, wantKind, wantFailure)
		}
		if budget := remote.SnapshotFetchBudget(normal); budget != wantBudget {
			t.Fatalf("budget = %v, want %v", budget, wantBudget)
		}
	}
	poll("full", "", normal)
	poll("unknown", "interrupted", 2*normal)
	for range 5 {
		poll("counters", "", 2*normal)
	}
	poll("unknown", "protocol", 2*normal)
	poll("full", "", 2*normal)
	remote.invalidateSnapshotIdentity()
	if budget := remote.SnapshotFetchBudget(normal); budget != maxSnapshotFetchTimeout {
		t.Fatalf("identity change kept old budget: %v", budget)
	}
}

func TestSnapshotReusesNegotiatedStructureOnlyForMatchingBase(t *testing.T) {
	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		base := req.URL.Query().Get("structureRevision")
		tick := calls.Add(1)
		if tick == 1 || tick == 4 {
			if base != "0" || req.URL.Query().Get("revision") != "" {
				t.Error("cold recovery did not clear the old base")
			}
			fmt.Fprintf(w, `{"success":true,"obj":{"version":1,"revision":"one","structureRevision":%q,"structure":{"inbounds":[{"id":1,"settings":{"clients":[{"email":"one","custom":true}]}}],"attachments":[]},"inboundTraffic":[{"id":1}],"clients":[{"id":1,"inboundId":1,"email":"one","enable":true,"up":10}]}}`, token)
			return
		}
		if base != token {
			t.Error("warm request did not carry the validated structure token")
		}
		next := token
		if tick == 3 {
			next = other
		}
		fmt.Fprintf(w, `{"success":true,"obj":{"version":1,"revision":"two","structureRevision":%q,"inboundTraffic":[{"id":1}],"clients":[{"id":1,"inboundId":1,"email":"one","enable":false,"up":42}]}}`, next)
	}))
	t.Cleanup(server.Close)
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	first, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	warm, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil || warm.StructuralRevision == first.StructuralRevision ||
		warm.Inbounds[0].Settings != first.Inbounds[0].Settings ||
		warm.Inbounds[0].ClientStats[0].Enable || warm.Inbounds[0].ClientStats[0].Up != 42 {
		t.Fatalf("cached structure lost config or lifecycle changes: %v", err)
	}
	if bad, err := remote.FetchTrafficSnapshot(t.Context()); bad != nil || SnapshotFetchFailure(err) != "protocol" {
		t.Fatalf("accepted counters with a different base: %v", err)
	}
	if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotTraceAcknowledgementRetainsPartialBodyMetrics(t *testing.T) {
	for _, selected := range []bool{true, false} {
		t.Run(strconv.FormatBool(selected), func(t *testing.T) {
			ctx, trace := snapshotdiag.New(t.Context())
			trace.Selected = selected
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if header := r.Header.Get(snapshotdiag.Header); header != "" {
					if !selected || header != trace.Traceparent() {
						t.Error("unexpected trace sent")
					}
					w.Header().Set(snapshotdiag.Header, header)
				}
				w.Header().Set("Content-Length", "1000")
				fmt.Fprint(w, `{"success":true`)
			}))
			t.Cleanup(server.Close)
			remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
			remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
			_, err := remote.FetchTrafficSnapshot(ctx)
			want := "unrequested"
			if selected {
				want = "admitted"
			}
			if SnapshotFetchFailure(err) != "interrupted" || trace.ServerSample() != want || trace.Body == 0 ||
				trace.Bytes != len(`{"success":true`) || trace.Envelope != 0 || trace.BodyRead != "partial" || trace.Response != "unknown" {
				t.Fatalf("truncated body lost its trace or partial metrics: %v, server=%s body=%s bytes=%d envelope=%s",
					err, trace.ServerSample(), trace.Body, trace.Bytes, trace.Envelope)
			}
		})
	}
}
