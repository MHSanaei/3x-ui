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
	"sync/atomic"
	"testing"
	"time"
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
	mux.HandleFunc("/slow/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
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
	claimed, _, _, _ := xrayGeofileFetches.claim(names)
	if len(claimed) != 1 {
		t.Fatalf("claimed = %v, want [geoip_IR.dat]", claimed)
	}
	wanted := map[string]geofileEntry{"geoip_IR.dat": geofileAllowlist["geoip_IR.dat"]}

	done := make(chan struct{})
	go func() {
		defer close(done)
		(&XrayService{}).fetchGeofiles(claimed, wanted)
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
	if !strings.Contains(failure, context.DeadlineExceeded.Error()) {
		t.Fatalf("failure = %q, want %q", failure, context.DeadlineExceeded.Error())
	}
	if _, err := os.Stat(filepath.Join(binFolder, "geoip_IR.dat")); !os.IsNotExist(err) {
		t.Fatalf("timed-out geofile must not be installed (stat: %v)", err)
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
		_, err := svc.Accept(masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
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
		if _, err := svc.Accept(masterB, []byte(`[{"domain":["b.example"],"outboundTag":"direct"}]`)); err != nil {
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
			_, err := svc.Accept(masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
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
			_, err := svc.Accept(masterA, []byte(`[{"ip":["ext:geoip_IR.dat:ir"],"outboundTag":"blocked"}]`))
			staleDone <- err
		}()

		select {
		case <-downloadStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("geofile download did not start")
		}

		newerHash, err := svc.Accept(masterA, []byte(`[{"domain":["newer.example"],"outboundTag":"direct"}]`))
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
		_, err := svc.Accept(masterA, rules)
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
		_, err := svc.Accept(masterB, rules)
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
			if _, err := svc.Accept(tc.guid, policy); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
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
		if _, err := svc.Accept(guid, policy); err != nil {
			t.Fatalf("Accept(%q) failed before cap: %v", guid, err)
		}
	}

	if _, err := svc.Accept("master-overflow", policy); err == nil || !strings.Contains(err.Error(), "master routing limit reached") {
		t.Fatalf("Accept beyond cap = %v, want limit error", err)
	}

	updated := []byte(`[{"domain":["updated.example"],"outboundTag":"direct"}]`)
	if _, err := svc.Accept("master-00", updated); err != nil {
		t.Fatalf("updating existing master at cap failed: %v", err)
	}

	if hash, err := svc.Accept("master-00", []byte(`[]`)); err != nil || hash != "" {
		t.Fatalf("clearing existing master at cap = (%q, %v), want empty hash and nil err", hash, err)
	}

	if _, err := svc.Accept("master-overflow", policy); err != nil {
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
