package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
)

func TestInstallGeofilesStalledBodyTimesOutAndReleasesInFlight(t *testing.T) {
	prevIdle := geofileReadIdleTimeout
	geofileReadIdleTimeout = 120 * time.Millisecond
	t.Cleanup(func() { geofileReadIdleTimeout = prevIdle })

	wasPending := isNeedXrayReconcile.Load()
	t.Cleanup(func() { isNeedXrayReconcile.Store(wasPending) })

	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/slow/releases/download/v1/geoip.dat", http.StatusFound)
	})
	var releaseHits, branchHits atomic.Int32
	stall := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	mux.HandleFunc("/slow/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		releaseHits.Add(1)
		stall(w, r)
	})
	mux.HandleFunc("/slow/release/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		branchHits.Add(1)
		stall(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip_IR.dat": {srv.URL + "/slow", "geoip.dat", "geoip_IR.dat"},
	})
	unsetXrayAssetLocation(t)

	xrayGeofileFetches.mu.Lock()
	clear(xrayGeofileFetches.inFlight)
	clear(xrayGeofileFetches.failures)
	xrayGeofileFetches.mu.Unlock()
	t.Cleanup(func() {
		xrayGeofileFetches.running.Wait()
		xrayGeofileFetches.mu.Lock()
		clear(xrayGeofileFetches.inFlight)
		clear(xrayGeofileFetches.failures)
		xrayGeofileFetches.mu.Unlock()
	})
	t.Cleanup(func() { close(release) })

	names := []string{"geoip_IR.dat"}
	claimed, own, _, _ := xrayGeofileFetches.claim(names, true)
	if len(claimed) != 1 {
		t.Fatalf("claimed = %v, want [geoip_IR.dat]", claimed)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&XrayService{}).fetchGeofiles(claimed, own)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("fetchGeofiles hung instead of honoring geofileReadIdleTimeout")
	}

	xrayGeofileFetches.mu.Lock()
	_, stillInFlight := xrayGeofileFetches.inFlight["geoip_IR.dat"]
	failure := xrayGeofileFetches.failures["geoip_IR.dat"]
	xrayGeofileFetches.mu.Unlock()

	if stillInFlight {
		t.Fatal("geoip_IR.dat remained stuck in inFlight after idle timeout")
	}
	if !strings.Contains(failure, context.DeadlineExceeded.Error()) || !strings.Contains(failure, "release branch failed as well") {
		t.Fatalf("failure = %q, want both attempts and their timeout", failure)
	}
	if releaseHits.Load() != 1 || branchHits.Load() != 1 {
		t.Fatalf("release/branch hits = %d/%d, want 1/1", releaseHits.Load(), branchHits.Load())
	}
	if _, err := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(err) {
		t.Fatalf("timed-out geofile must not be installed (stat: %v)", err)
	}
	dest := filepath.Join(binFolder, "geoip_IR.dat")
	if err := os.WriteFile(dest, []byte("old verified geofile"), 0o600); err != nil {
		t.Fatal(err)
	}
	var restarted bool
	restartStub(t, &restarted)
	if err := (&ServerService{}).UpdateGeofile("geoip_IR.dat"); err == nil {
		t.Fatal("both stalled attempts unexpectedly succeeded")
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != "old verified geofile" || restarted {
		t.Fatalf("failed refresh changed destination or restarted Xray: %q, %v, %t", got, err, restarted)
	}
}

func TestInstallGeofilesFallsBackToBranchOnPerAttemptTimeout(t *testing.T) {
	previousMeta, previousIdle := geofileMetadataTimeout, geofileReadIdleTimeout
	geofileMetadataTimeout, geofileReadIdleTimeout = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { geofileMetadataTimeout, geofileReadIdleTimeout = previousMeta, previousIdle })
	for _, stallMetadata := range []bool{true, false} {
		t.Run(fmt.Sprintf("metadata=%t", stallMetadata), func(t *testing.T) {
			const payload = "verified branch data"
			var hits atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				if stallMetadata {
					<-r.Context().Done()
					return
				}
				http.Redirect(w, r, "/a/releases/download/v1/geoip.dat", http.StatusFound)
			})
			mux.HandleFunc("/a/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})
			mux.HandleFunc("/a/release/geoip.dat", func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				_, _ = w.Write([]byte(payload))
			})
			mux.HandleFunc("/a/release/geoip.dat.sha256sum", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprintf(w, "%x  geoip.dat\n", sha256.Sum256([]byte(payload)))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			bin := geofileTestEnv(t, map[string]geofileEntry{"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"}})
			var restarted bool
			restartStub(t, &restarted)
			if err := (&ServerService{}).UpdateGeofile("geoip.dat"); err != nil {
				t.Fatalf("healthy parent did not fall back after attempt timeout: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(bin, "geoip.dat")); err != nil || string(got) != payload || hits.Load() != 1 {
				t.Fatalf("branch payload = %q, err=%v hits=%d", got, err, hits.Load())
			}
		})
	}
}

func TestInstallGeofilesSkipsBranchFallbackWhenParentCanceled(t *testing.T) {
	started := make(chan struct{})
	var branchHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	mux.HandleFunc("/a/release/geoip.dat", func(w http.ResponseWriter, _ *http.Request) {
		branchHits.Add(1)
		http.Error(w, "unexpected fallback", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (&ServerService{}).stageGeofileRelease(ctx, srv.Client(), []geofileEntry{{srv.URL + "/a", "geoip.dat", "geoip.dat"}}, dir, dir)
		done <- err
	}()
	awaitGeofileBarrier(t, started, "release metadata request")
	cancel()
	if err := awaitGeofileResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled parent error = %v", err)
	}
	if branchHits.Load() != 0 {
		t.Fatalf("canceled parent started %d fallback requests", branchHits.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "geoip.dat")); !os.IsNotExist(err) {
		t.Fatalf("canceled download staged a file: %v", err)
	}
}

func awaitGeofileBarrier(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func awaitGeofileResult(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("geofile waiter did not complete")
		return nil
	}
}

// Done observes the waiter's select after it has claimed or joined a flight.
type geofileWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *geofileWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func sharedGeofileCoreFixture(t *testing.T) (*XrayService, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake Xray core requires POSIX /bin/sh")
	}
	launches := filepath.Join(t.TempDir(), "launches")
	svc, _ := setupStageBReadinessFixture(t, testxray.CoreScriptWithPreStart("26.10.21", true, fmt.Sprintf("echo x >> %q", launches)))
	unsetXrayAssetLocation(t)
	if err := database.GetDB().Where("1 = 1").Delete(&model.MasterRouting{}).Error; err != nil {
		t.Fatal(err)
	}
	coreAccepts(t)
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	routed := strings.Replace(template, `"rules":[`, `"rules":[{"type":"field","ip":["`+geofileRule+`"],"outboundTag":"direct"},`, 1)
	if routed == template {
		t.Fatal("fixture config has no routing rules")
	}
	if err := settings.saveSetting("xrayTemplateConfig", routed); err != nil {
		t.Fatal(err)
	}
	xrayGeofileFetches.mu.Lock()
	clear(xrayGeofileFetches.failures)
	xrayGeofileFetches.mu.Unlock()
	t.Cleanup(func() {
		xrayGeofileFetches.mu.Lock()
		clear(xrayGeofileFetches.failures)
		xrayGeofileFetches.mu.Unlock()
	})
	return svc, launches
}

func TestGeofileSharedFetchMasterCanceledStillTriggersLocalXrayCompletion(t *testing.T) {
	xraySvc, launches := sharedGeofileCoreFixture(t)
	started, release, hits := heldGeoipIRServer(t, "iran ranges")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	master := &MasterRoutingService{}
	done := make(chan error, 1)
	go func() {
		_, err := master.AcceptContext(ctx, masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"direct"}]`))
		done <- err
	}()
	awaitGeofileBarrier(t, started, "master-owned download")
	if err := xraySvc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("local Xray did not join the master download: %v", err)
	}
	cancel()
	if err := awaitGeofileResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("master cancellation = %v", err)
	}
	release()
	xrayGeofileFetches.running.Wait()
	if !xraySvc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
		t.Fatalf("local Xray did not start after the master-owned download: launches=%d, error=%v", coreLaunches(t, launches), xraySvc.GetXrayErr())
	}
	if rows, err := master.List(); err != nil || len(rows) != 0 || hits.Load() != 1 {
		t.Fatalf("canceled master committed or download repeated: rows=%v err=%v hits=%d", rows, err, hits.Load())
	}
}

func TestGeofileSharedFetchLocalOwnerMasterWaiter(t *testing.T) {
	xraySvc, launches := sharedGeofileCoreFixture(t)
	started, release, hits := heldGeoipIRServer(t, "iran ranges")
	if err := xraySvc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("local Xray did not start geofile download: %v", err)
	}
	awaitGeofileBarrier(t, started, "local-owned download")
	ctx := &geofileWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	master := &MasterRoutingService{}
	done := make(chan error, 1)
	go func() {
		_, err := master.AcceptContext(ctx, masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"direct"}]`))
		done <- err
	}()
	awaitGeofileBarrier(t, ctx.waiting, "master waiting on the local flight")
	// Hold lifecycle work until the master has been notified and committed.
	// Publishing completion after that work would deadlock this interleaving.
	lock.Lock()
	release()
	select {
	case err := <-done:
		lock.Unlock()
		if err != nil {
			t.Fatalf("master waiter failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		lock.Unlock()
		t.Fatal("master waiter was blocked by the local Xray completion action")
	}
	xrayGeofileFetches.running.Wait()
	if rows, err := master.List(); err != nil || len(rows) != 1 || rows[0].MasterGuid != masterA || hits.Load() != 1 {
		t.Fatalf("master commit/download mismatch: rows=%v err=%v hits=%d", rows, err, hits.Load())
	}
	if !xraySvc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
		t.Fatalf("local completion launched %d cores, want one", coreLaunches(t, launches))
	}
}

func TestGeofileSharedFetchPartialBatchFailureAllowsSuccessfulUpstreamWaiter(t *testing.T) {
	xraySvc, launches := sharedGeofileCoreFixture(t)
	bin := config.GetBinFolderPath()
	started, releaseCh := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCh) })
	var aHits atomic.Int32
	const payload = "verified A"
	mux := http.NewServeMux()
	mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/a/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		if aHits.Add(1) == 1 {
			close(started)
		}
		select {
		case <-releaseCh:
			_, _ = w.Write([]byte(payload))
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/a/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "%x  geoip.dat\n", sha256.Sum256([]byte(payload)))
	})
	mux.HandleFunc("/b/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable B", http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := geofileAllowlist
	geofileAllowlist = map[string]geofileEntry{
		"geoip_IR.dat": {srv.URL + "/a", "geoip.dat", "geoip_IR.dat"},
		"geoip_B.dat":  {srv.URL + "/b", "geoip.dat", "geoip_B.dat"},
	}
	t.Cleanup(func() {
		xrayGeofileFetches.running.Wait()
		geofileAllowlist = old
		xrayGeofileFetches.mu.Lock()
		clear(xrayGeofileFetches.failures)
		xrayGeofileFetches.mu.Unlock()
	})
	t.Cleanup(release)

	master := &MasterRoutingService{}
	const (
		onlyA   = `[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"direct"}]`
		onlyB   = `[{"ip":["ext:geoip_B.dat:b"],"outboundTag":"direct"}]`
		both    = `[{"ip":["ext:geoip_IR.dat:ir","ext:geoip_B.dat:b"],"outboundTag":"direct"}]`
		masterC = "cccccccc-0000-4000-8000-000000000003"
	)
	startAccept := func(ctx context.Context, guid, rules string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := master.AcceptContext(ctx, guid, []byte(rules))
			done <- err
		}()
		return done
	}
	owner := startAccept(t.Context(), masterA, both)
	awaitGeofileBarrier(t, started, "A download started")
	if err := xraySvc.RestartXray(true); !errors.Is(err, ErrGeofileDownloading) {
		t.Fatalf("local Xray did not join the flight for A: %v", err)
	}
	waitA := &geofileWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	waitB := &geofileWaitContext{Context: t.Context(), waiting: make(chan struct{})}
	resultA := startAccept(waitA, masterB, onlyA)
	resultB := startAccept(waitB, masterC, onlyB)
	awaitGeofileBarrier(t, waitA.waiting, "A-only waiter")
	awaitGeofileBarrier(t, waitB.waiting, "B-only waiter")
	func() {
		lock.Lock()
		defer lock.Unlock()
		release()
		if err := awaitGeofileResult(t, owner); err == nil {
			t.Error("batch requiring unavailable B was accepted")
		}
		if err := awaitGeofileResult(t, resultA); err != nil {
			t.Errorf("A-only waiter inherited the unrelated B failure: %v", err)
		}
		if err := awaitGeofileResult(t, resultB); err == nil {
			t.Error("B-only waiter succeeded without B")
		}
	}()
	xrayGeofileFetches.running.Wait()
	if !xraySvc.IsXrayRunning() || coreLaunches(t, launches) != 1 {
		t.Fatalf("local Xray inherited B's unrelated failure: launched %d cores", coreLaunches(t, launches))
	}
	rows, err := master.List()
	if err != nil || len(rows) != 1 || rows[0].MasterGuid != masterB {
		t.Errorf("stored rows = %v err=%v, want only the A-only waiter", rows, err)
	}
	if got, err := os.ReadFile(filepath.Join(bin, "geoip_IR.dat")); err != nil || string(got) != payload || aHits.Load() != 1 {
		t.Fatalf("A payload=%q err=%v downloads=%d", got, err, aHits.Load())
	}
}

func TestGeofileClaimRechecksPresenceAndSkipsDuplicateDownload(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", bin)
	unsetXrayAssetLocation(t)
	cfg := configNamingGeofiles(t, geofileRule, "")
	names := missingGeofiles(cfg)
	if len(names) != 1 || names[0] != "geoip_IR.dat" {
		t.Fatalf("initial missing names = %v", names)
	}
	if err := os.WriteFile(filepath.Join(bin, names[0]), []byte("already downloaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	fetches := &geofileFetches{inFlight: map[string]*geofileFetch{}, failures: map[string]string{}}
	claimed, own, waits, _ := fetches.claim(names, true)
	if len(claimed) > 0 {
		fetches.release(claimed, own, "")
		fetches.running.Done()
	}
	if len(claimed) != 0 || len(waits) != 0 {
		t.Fatalf("file installed before claim was still claimed or joined: %v, %d", claimed, len(waits))
	}
	if err := (&XrayService{}).awaitGeofiles(cfg); err != nil {
		t.Fatalf("local Xray returned a pending error for an installed file: %v", err)
	}
}

func TestMasterRoutingCanceledAfterLockDoesNotMutate(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	master := &MasterRoutingService{}
	existing := []byte(`[{"domain":["a.example"],"outboundTag":"direct"}]`)
	hash, err := master.AcceptContext(t.Context(), masterA, existing)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{`[]`, `[{"domain":["b.example"],"outboundTag":"direct"}]`} {
		ctx, cancel := context.WithCancel(t.Context())
		masterRoutingMu.Lock()
		entered := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			close(entered)
			_, err := master.AcceptContext(ctx, masterA, []byte(raw))
			done <- err
		}()
		<-entered
		cancel()
		masterRoutingMu.Unlock()
		if err := awaitGeofileResult(t, done); !errors.Is(err, context.Canceled) {
			t.Errorf("canceled AcceptContext returned %v", err)
		}
		rows, err := master.List()
		if err != nil || len(rows) != 1 || rows[0].Hash != hash {
			t.Fatalf("canceled request changed stored policy: %v (%v)", rows, err)
		}
	}
}

func TestStageGeofileSlowSteadyStreamExceedingSingleIdleWindowSucceeds(t *testing.T) {
	prevIdle := geofileReadIdleTimeout
	geofileReadIdleTimeout = 150 * time.Millisecond
	t.Cleanup(func() { geofileReadIdleTimeout = prevIdle })

	const (
		chunks   = 10
		interval = 40 * time.Millisecond
	)
	chunk := strings.Repeat("G", 64)
	payload := strings.Repeat(chunk, chunks)
	sum := sha256.Sum256([]byte(payload))
	sumLine := fmt.Sprintf("%s  geoip.dat\n", hex.EncodeToString(sum[:]))

	mux := http.NewServeMux()
	mux.HandleFunc("/slow/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/slow/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/slow/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		flusher, _ := w.(http.Flusher)
		for range chunks {
			if _, err := w.Write([]byte(chunk)); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case <-time.After(interval):
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/slow/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sumLine))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	binFolder := geofileTestEnv(t, map[string]geofileEntry{
		"geoip.dat": {srv.URL + "/slow", "geoip.dat", "geoip.dat"},
	})
	var restarted bool
	restartStub(t, &restarted)

	start := time.Now()
	if err := (&ServerService{}).UpdateGeofile("geoip.dat"); err != nil {
		t.Fatalf("slow-but-steady UpdateGeofile failed after %v: %v", time.Since(start), err)
	}
	if elapsed := time.Since(start); elapsed <= geofileReadIdleTimeout {
		t.Fatalf("download finished in %v, expected longer than single idle window %v", elapsed, geofileReadIdleTimeout)
	}
	got, err := os.ReadFile(filepath.Join(binFolder, "geoip.dat"))
	if err != nil || string(got) != payload {
		t.Fatalf("installed geofile len=%d err=%v, want len=%d", len(got), err, len(payload))
	}
	if !restarted {
		t.Fatal("expected xray restart after installing geofile")
	}
}

func TestStageGeofileRejectsOversizedBody(t *testing.T) {
	prevLimit := maxGeofileBytes
	maxGeofileBytes = 1024
	t.Cleanup(func() { maxGeofileBytes = prevLimit })

	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
		wantErr bool
	}{
		{name: "exact limit succeeds", size: 1024, wantErr: false},
		{name: "over limit with content-length rejected", size: 1025, wantErr: true},
		{name: "over limit chunked stream rejected", size: 2048, chunked: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := strings.Repeat("A", tc.size)
			sum := sha256.Sum256([]byte(payload))
			sumLine := fmt.Sprintf("%s  geoip.dat\n", hex.EncodeToString(sum[:]))

			mux := http.NewServeMux()
			mux.HandleFunc("/a/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/a/releases/download/v1/geoip.dat", http.StatusFound)
			})
			mux.HandleFunc("/a/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				if tc.chunked {
					flusher, _ := w.(http.Flusher)
					for off := 0; off < len(payload); off += 256 {
						end := min(off+256, len(payload))
						_, _ = w.Write([]byte(payload[off:end]))
						if flusher != nil {
							flusher.Flush()
						}
					}
					return
				}
				_, _ = w.Write([]byte(payload))
			})
			mux.HandleFunc("/a/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(sumLine))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			binFolder := geofileTestEnv(t, map[string]geofileEntry{
				"geoip.dat": {srv.URL + "/a", "geoip.dat", "geoip.dat"},
			})
			var restarted bool
			restartStub(t, &restarted)

			err := (&ServerService{}).UpdateGeofile("geoip.dat")
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
					t.Fatalf("UpdateGeofile error = %v, want oversized-file rejection", err)
				}
				if _, statErr := os.Stat(filepath.Join(binFolder, "geoip.dat")); !os.IsNotExist(statErr) {
					t.Fatalf("oversized geofile must not be installed (stat: %v)", statErr)
				}
				if restarted {
					t.Fatal("xray must not restart when oversized download is rejected")
				}
				return
			}
			if err != nil {
				t.Fatalf("UpdateGeofile at exact limit failed: %v", err)
			}
			got, readErr := os.ReadFile(filepath.Join(binFolder, "geoip.dat"))
			if readErr != nil || len(got) != tc.size {
				t.Fatalf("installed geofile len = %d (err %v), want %d", len(got), readErr, tc.size)
			}
		})
	}
}

func heldGeoipIRServer(t *testing.T, payload string) (downloadStarted <-chan struct{}, release func(), downloadHits *atomic.Int32) {
	t.Helper()
	started := make(chan struct{})
	releaseCh := make(chan struct{})
	closeRelease := func() {
		select {
		case <-releaseCh:
		default:
			close(releaseCh)
		}
	}
	hits := &atomic.Int32{}

	sum := sha256.Sum256([]byte(payload))
	sumLine := fmt.Sprintf("%s  geoip.dat\n", hex.EncodeToString(sum[:]))

	mux := http.NewServeMux()
	mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-releaseCh:
			_, _ = w.Write([]byte(payload))
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sumLine))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	origAllowlist := geofileAllowlist
	geofileAllowlist = map[string]geofileEntry{
		"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"},
	}
	// Register release last (LIFO) so it unblocks downloads before Wait runs.
	t.Cleanup(func() {
		xrayGeofileFetches.running.Wait()
		geofileAllowlist = origAllowlist
	})
	t.Cleanup(closeRelease)

	return started, closeRelease, hits
}

func TestHardenedMasterRoutingAcceptDoesNotHoldLockAcrossGeofileDownload(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)

	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	unsetXrayAssetLocation(t)

	downloadStarted, closeRelease, _ := heldGeoipIRServer(t, "iran geo ranges")

	svc := &MasterRoutingService{}
	acceptADone := make(chan error, 1)
	go func() {
		_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
		acceptADone <- err
	}()

	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("geofile download did not start")
	}

	// While masterA downloads, masterB's Accept and Remove must not block on masterRoutingMu.
	concurrentDone := make(chan error, 1)
	go func() {
		if _, err := svc.AcceptContext(t.Context(), masterB, []byte(`[{"domain":["b.example"],"outboundTag":"direct"}]`)); err != nil {
			concurrentDone <- fmt.Errorf("concurrent Accept: %w", err)
			return
		}
		if err := svc.Remove(masterB); err != nil {
			concurrentDone <- fmt.Errorf("concurrent Remove: %w", err)
			return
		}
		concurrentDone <- nil
	}()

	select {
	case err := <-concurrentDone:
		if err != nil {
			t.Fatalf("concurrent master routing op failed while download was in flight: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("masterRoutingMu was held across geofile download network I/O")
	}

	closeRelease()
	select {
	case err := <-acceptADone:
		if err != nil {
			t.Fatalf("masterA Accept failed after release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("masterA Accept did not finish after download released")
	}

	rows, err := svc.List()
	if err != nil || len(rows) != 1 || rows[0].MasterGuid != masterA {
		t.Fatalf("stored rows = %+v, err = %v; want only masterA", rows, err)
	}
}

func TestHardenedMasterRoutingStalePushDoesNotOverwriteRemoval(t *testing.T) {
	t.Run("superseded by Remove", func(t *testing.T) {
		initRoutingDB(t)
		coreAccepts(t)
		t.Setenv("XUI_BIN_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)

		downloadStarted, closeRelease, _ := heldGeoipIRServer(t, "iran geo ranges")

		svc := &MasterRoutingService{}
		pushDone := make(chan error, 1)
		go func() {
			_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
			pushDone <- err
		}()

		select {
		case <-downloadStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("geofile download did not start")
		}

		if err := svc.Remove(masterA); err != nil {
			t.Fatalf("Remove(masterA) failed: %v", err)
		}

		closeRelease()
		select {
		case err := <-pushDone:
			if !errors.Is(err, ErrMasterRoutingSuperseded) {
				t.Fatalf("stale Accept error = %v, want ErrMasterRoutingSuperseded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stale Accept did not finish after download released")
		}

		rows, err := svc.List()
		if err != nil || len(rows) != 0 {
			t.Fatalf("stale push re-inserted removed rules: rows=%+v err=%v", rows, err)
		}
	})

	t.Run("superseded by newer Accept", func(t *testing.T) {
		initRoutingDB(t)
		coreAccepts(t)
		t.Setenv("XUI_BIN_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)

		downloadStarted, closeRelease, _ := heldGeoipIRServer(t, "iran geo ranges")

		svc := &MasterRoutingService{}
		staleDone := make(chan error, 1)
		go func() {
			_, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
			staleDone <- err
		}()

		select {
		case <-downloadStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("geofile download did not start")
		}

		newerHash, err := svc.AcceptContext(t.Context(), masterA, []byte(`[{"domain":["newer.example"],"outboundTag":"direct"}]`))
		if err != nil {
			t.Fatalf("newer Accept failed: %v", err)
		}

		closeRelease()
		select {
		case err := <-staleDone:
			if !errors.Is(err, ErrMasterRoutingSuperseded) {
				t.Fatalf("stale Accept error = %v, want ErrMasterRoutingSuperseded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("stale Accept did not finish after download released")
		}

		rows, err := svc.List()
		if err != nil || len(rows) != 1 || rows[0].Hash != newerHash {
			t.Fatalf("stored rows = %+v (err=%v), want newer hash %q", rows, err, newerHash)
		}
	})
}

func TestHardenedMasterRoutingDeduplicatesConcurrentGeofileDownloads(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	unsetXrayAssetLocation(t)

	downloadStarted, closeRelease, hits := heldGeoipIRServer(t, "iran geo ranges")

	svc := &MasterRoutingService{}
	rules := []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`)

	errA := make(chan error, 1)
	go func() {
		_, err := svc.AcceptContext(t.Context(), masterA, rules)
		errA <- err
	}()

	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first geofile download did not start")
	}

	// Start a second concurrent Accept needing the exact same missing geofile.
	errB := make(chan error, 1)
	go func() {
		_, err := svc.AcceptContext(t.Context(), masterB, rules)
		errB <- err
	}()

	// Wait until masterB is parked on the shared in-flight fetch before releasing.
	deadline := time.Now().Add(2 * time.Second)
	for {
		masterRoutingMu.Lock()
		_, bWaiting := masterRoutingGen[masterB]
		masterRoutingMu.Unlock()
		if bWaiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("masterB did not enter geofile wait state")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A canceled waiter must abort promptly without interrupting the shared download.
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancelWait()
	if _, err := svc.AcceptContext(waitCtx, "cccccccc-0000-4000-8000-000000000003", rules); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timed-out AcceptContext error = %v, want context.DeadlineExceeded", err)
	}

	closeRelease()

	for name, ch := range map[string]chan error{"masterA": errA, "masterB": errB} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s Accept failed: %v", name, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s Accept timed out after release", name)
		}
	}

	if got := hits.Load(); got != 1 {
		t.Fatalf("geofile HTTP download count = %d, want 1", got)
	}

	rows, err := svc.List()
	if err != nil || len(rows) != 2 {
		t.Fatalf("stored rows = %+v (err=%v), want 2 rows", rows, err)
	}
}

func TestHardenedMasterRoutingAcceptRejectsInvalidMasterGuid(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	svc := &MasterRoutingService{}
	policy := []byte(`[{"domain":["a.example"],"outboundTag":"blocked"}]`)

	invalid := []struct {
		name    string
		guid    string
		wantErr string
	}{
		{name: "empty", guid: "", wantErr: "masterGuid is required"},
		{name: "spaces only", guid: "   ", wantErr: "masterGuid is required"},
		{name: "too long", guid: strings.Repeat("a", maxPanelGuidLen+1), wantErr: "masterGuid is too long"},
		{name: "newline control char", guid: "master\ninject", wantErr: "invalid characters"},
		{name: "carriage return", guid: "master\rinject", wantErr: "invalid characters"},
		{name: "nul byte", guid: "master\x00id", wantErr: "invalid characters"},
		{name: "tab char", guid: "master\tid", wantErr: "invalid characters"},
		{name: "inner space", guid: "master one", wantErr: "invalid characters"},
		{name: "slash", guid: "../master", wantErr: "invalid characters"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.AcceptContext(t.Context(), tc.guid, policy); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Accept(%q) = %v, want error containing %q", tc.guid, err, tc.wantErr)
			}
		})
	}

	rows, err := svc.List()
	if err != nil || len(rows) != 0 {
		t.Fatalf("invalid masterGuids stored rows: %+v (%v)", rows, err)
	}
}

func TestHardenedMasterRoutingAcceptEnforcesRowCapAndAllowsUpdatesAndDeletes(t *testing.T) {
	initRoutingDB(t)
	coreAccepts(t)
	svc := &MasterRoutingService{}
	policy := []byte(`[{"domain":["a.example"],"outboundTag":"blocked"}]`)

	for i := range maxMasterRoutingEntries {
		guid := fmt.Sprintf("master-%02d", i)
		if _, err := svc.AcceptContext(t.Context(), guid, policy); err != nil {
			t.Fatalf("Accept(%q) failed before cap: %v", guid, err)
		}
	}

	if _, err := svc.AcceptContext(t.Context(), "master-overflow", policy); err == nil || !strings.Contains(err.Error(), "master routing limit reached") {
		t.Fatalf("Accept beyond cap = %v, want limit error", err)
	}

	updated := []byte(`[{"domain":["updated.example"],"outboundTag":"direct"}]`)
	if _, err := svc.AcceptContext(t.Context(), "master-00", updated); err != nil {
		t.Fatalf("updating existing master at cap failed: %v", err)
	}

	if hash, err := svc.AcceptContext(t.Context(), "master-00", []byte(`[]`)); err != nil || hash != "" {
		t.Fatalf("clearing existing master at cap = (%q, %v), want empty hash and nil err", hash, err)
	}

	if _, err := svc.AcceptContext(t.Context(), "master-overflow", policy); err != nil {
		t.Fatalf("Accept after freeing a slot failed: %v", err)
	}
}

func TestSaveUploadedFileUsesRestrictedPermissions(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "upload.src")
	want := []byte("sensitive sqlite database bytes")
	if err := os.WriteFile(srcPath, want, 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatalf("open source file: %v", err)
	}
	defer src.Close()

	dstPath := filepath.Join(dir, "staged.db")
	if err := saveUploadedFile(src, dstPath); err != nil {
		t.Fatalf("saveUploadedFile: %v", err)
	}

	got, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatalf("read staged file: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("staged content = %q, want %q", got, want)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dstPath)
		if err != nil {
			t.Fatalf("stat staged file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("staged file permissions = %04o, want 0600", perm)
		}
	}
}
