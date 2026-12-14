package runtime

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const coldFullSnapshot = `{"success":true,"obj":{"version":1,"revision":"cold","structure":{"inbounds":[],"attachments":[]},"clients":[],"inboundTraffic":[]}}`

// A cold peer's first compact response is its whole snapshot. Cutting it off at the
// normal window only discards the transfer and repeats it on a doubled one.
func TestColdFullSnapshotIsSizedFromItsFirstTransfer(t *testing.T) {
	const normal = 300 * time.Millisecond
	const transfer = 700 * time.Millisecond
	var transfers atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
		transfers.Add(1)
		select {
		case <-req.Context().Done():
		case <-time.After(transfer):
			fmt.Fprint(w, coldFullSnapshot)
		}
	}))
	t.Cleanup(server.Close)
	remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
	remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
	fetch := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), remote.SnapshotFetchBudget(normal))
		defer cancel()
		_, err := remote.FetchTrafficSnapshot(ctx)
		return err
	}

	if err := fetch(); err != nil || transfers.Load() != 1 {
		t.Fatalf("cold fetch: err=%v after %d transfers, want the first transfer to complete", err, transfers.Load())
	}
	sized := remote.SnapshotFetchBudget(normal)
	if sized <= transfer || sized > normal<<5 {
		t.Fatalf("window after a %v transfer = %v, want one learned from it", transfer, sized)
	}
	if err := fetch(); err != nil {
		t.Fatalf("the learned window cut off the same transfer: %v", err)
	}
}

func TestSnapshotBudgetKeepsTheNormalWindowWithoutCompactSnapshots(t *testing.T) {
	const normal = 4 * time.Second
	t.Run("peer never advertised them", func(t *testing.T) {
		if got := (&Remote{}).SnapshotFetchBudget(normal); got != normal {
			t.Fatalf("window = %v, want %v", got, normal)
		}
	})
	t.Run("peer advertises them but the endpoint is missing", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-3x-Node-Caps", "traffic-snapshot-v1")
			if strings.Contains(req.URL.Path, "trafficSnapshot") {
				http.NotFound(w, req)
				return
			}
			fmt.Fprint(w, `{"success":true,"obj":[]}`)
		}))
		t.Cleanup(server.Close)
		remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
		remote.recordCaps(http.Header{"X-3x-Node-Caps": []string{"traffic-snapshot-v1"}})
		if _, err := remote.FetchTrafficSnapshot(t.Context()); err != nil {
			t.Fatalf("legacy fallback fetch: %v", err)
		}
		if got := remote.SnapshotFetchBudget(normal); got != normal {
			t.Fatalf("window during the legacy fallback = %v, want %v", got, normal)
		}
	})
}

// A window that only just fits the measured transfer would cut off the next one
// of the same size, so the first transfer must leave a quarter of it spare.
func TestFirstFullSnapshotSizesTheWindowWithSpareTime(t *testing.T) {
	const normal = time.Second
	for _, tc := range []struct{ transfer, want time.Duration }{
		{200 * time.Millisecond, normal},
		{800 * time.Millisecond, 2 * normal},
		{25 * time.Second, maxSnapshotFetchTimeout},
	} {
		remote := &Remote{}
		remote.SnapshotFetchBudget(normal)
		remote.observeSnapshotSuccess(tc.transfer, maxSnapshotFetchTimeout)
		if got := remote.SnapshotFetchBudget(normal); got != tc.want {
			t.Errorf("window after a %v transfer = %v, want %v", tc.transfer, got, tc.want)
		}
	}
}
