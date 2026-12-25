package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/util/version"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		latest  string
		current string
		want    bool
	}{
		{"v2.9.4", "2.9.3", true},
		{"v2.10.0", "2.9.9", true},
		{"v2.9.3", "2.9.3", false},
		{"v2.9.2", "2.9.3", false},
		{"v3.0.0", "2.9.3", true},
	}

	for _, tc := range cases {
		if got := isNewerVersion(tc.latest, tc.current); got != tc.want {
			t.Fatalf("isNewerVersion(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("/usr/bin/curl"); got != "'/usr/bin/curl'" {
		t.Fatalf("unexpected quote result: %s", got)
	}
	if got := shellQuote("/tmp/a'b"); got != "'/tmp/a'\\''b'" {
		t.Fatalf("unexpected quote result with single quote: %s", got)
	}
}

// TestUpdateProxyEnvVars covers the bug this function fixes: ambient proxy
// vars must reach update.sh's systemd-run child, which inherits nothing.
func TestUpdateProxyEnvVars(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows env var names are case-insensitive, so both spellings resolve; the updater runs only on Linux")
	}
	allKeys := []string{"https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY", "http_proxy", "HTTP_PROXY", "no_proxy", "NO_PROXY"}
	clearAll := func(t *testing.T) {
		t.Helper()
		for _, key := range allKeys {
			t.Setenv(key, "")
		}
	}

	t.Run("nothing set returns nil", func(t *testing.T) {
		clearAll(t)
		if got := updateProxyEnvVars(); got != nil {
			t.Fatalf("updateProxyEnvVars() = %v, want nil", got)
		}
	})

	t.Run("forwards each set var under its own name", func(t *testing.T) {
		clearAll(t)
		t.Setenv("https_proxy", "socks5://127.0.0.1:10808")
		t.Setenv("no_proxy", "10.0.0.0/8,localhost")
		got := updateProxyEnvVars()
		want := []string{"https_proxy=socks5://127.0.0.1:10808", "no_proxy=10.0.0.0/8,localhost"}
		if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("updateProxyEnvVars() = %v, want %v", got, want)
		}
	})

	// A deliberately HTTP-only proxy config must not silently gain HTTPS traffic.
	t.Run("http_proxy is not promoted to https_proxy", func(t *testing.T) {
		clearAll(t)
		t.Setenv("http_proxy", "http://127.0.0.1:8080")
		got := updateProxyEnvVars()
		want := []string{"http_proxy=http://127.0.0.1:8080"}
		if len(got) != len(want) || got[0] != want[0] {
			t.Fatalf("updateProxyEnvVars() = %v, want %v", got, want)
		}
	})
}

func TestExtractReleaseCommit(t *testing.T) {
	full := "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"
	cases := []struct {
		name    string
		release service.Release
		want    string
	}{
		{
			name:    "from body marker",
			release: service.Release{Body: "Rolling build\n\ncommit=" + full + "\nbuilt=2026-06-24T00:00:00Z"},
			want:    full,
		},
		{
			name:    "body marker is case-insensitive and wins over target",
			release: service.Release{Body: "COMMIT=" + full, TargetCommitish: "deadbeef"},
			want:    full,
		},
		{
			name:    "fallback to target commit sha",
			release: service.Release{Body: "no marker here", TargetCommitish: full},
			want:    full,
		},
		{
			name:    "branch target is not a commit",
			release: service.Release{Body: "no marker", TargetCommitish: "main"},
			want:    "",
		},
	}
	for _, tc := range cases {
		if got := extractReleaseCommit(&tc.release); got != tc.want {
			t.Fatalf("%s: extractReleaseCommit = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCommitsEqual(t *testing.T) {
	full := "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"
	cases := []struct {
		a, b string
		want bool
	}{
		{"1a2b3c4d", full, true},  // injected 8-char prefix matches full release sha
		{full, "1a2b3c4d", true},  // order independent
		{"1A2B3C4D", full, true},  // case insensitive
		{"deadbeef", full, false}, // different commit
		{"", full, false},         // empty current never matches
		{"1a2b3c4d", "", false},   // empty latest never matches
	}
	for _, tc := range cases {
		if got := commitsEqual(tc.a, tc.b); got != tc.want {
			t.Fatalf("commitsEqual(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestShortCommit(t *testing.T) {
	if got := shortCommit("1a2b3c4d5e6f7a8b"); got != "1a2b3c4d" {
		t.Fatalf("shortCommit truncation = %q, want %q", got, "1a2b3c4d")
	}
	if got := shortCommit("abc"); got != "abc" {
		t.Fatalf("shortCommit short input = %q, want %q", got, "abc")
	}
}

func resetUpdateSlot(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		updateMu.Lock()
		updateRunning = false
		updateRunID = 0
		updatePID = 0
		updateMu.Unlock()
	})
}

// writeStatusFile hand-writes the status file in the exact wire format
// update.sh itself produces (a bare printf, not Go's json.Marshal), since
// that's the real cross-language contract this package reads in production.
func writeStatusFile(t *testing.T, path string, runID int64, state string) {
	t.Helper()
	body := fmt.Sprintf(`{"runId":"%d","state":"%s","exitCode":0,"finishedAt":%d}`, runID, state, time.Now().Unix())
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireUpdateSlot(t *testing.T) {
	resetUpdateSlot(t)

	if !acquireUpdateSlot(1) {
		t.Fatal("first acquire: got false, want true")
	}
	if acquireUpdateSlot(2) {
		t.Fatal("second acquire while first is held: got true, want false")
	}
	releaseUpdateSlot()
	if !acquireUpdateSlot(3) {
		t.Fatal("acquire after release: got false, want true")
	}
	releaseUpdateSlot()
}

func TestAcquireUpdateSlotExpiresAfterStaleWindow(t *testing.T) {
	resetUpdateSlot(t)

	if !acquireUpdateSlot(1) {
		t.Fatal("first acquire: got false, want true")
	}
	updateMu.Lock()
	updateStarted = time.Now().Add(-(updateStaleAfter + time.Second))
	updateMu.Unlock()

	if !acquireUpdateSlot(2) {
		t.Fatal("acquire after stale window elapsed: got false, want true")
	}
	releaseUpdateSlot()
}

// TestAcquireUpdateSlotWaitsForAliveProcessPastStaleWindow is the regression
// test for the concurrency bug an upstream review found: past
// updateStaleAfter, the old logic freed the slot purely on elapsed time, even
// if the process it launched was still genuinely running (not crashed) --
// update.sh's own package-manager step plus several downloads can plausibly
// run long on a slow host with nothing actually wrong. Now a confirmed-alive
// PID keeps the slot held past the stale window.
func TestAcquireUpdateSlotWaitsForAliveProcessPastStaleWindow(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("processAlive is a no-op stub on non-Linux; this test only exercises real liveness checking on Linux")
	}
	resetUpdateSlot(t)

	if !acquireUpdateSlot(1) {
		t.Fatal("first acquire: got false, want true")
	}
	recordUpdatePID(os.Getpid()) // the test process itself: guaranteed alive
	updateMu.Lock()
	updateStarted = time.Now().Add(-(updateStaleAfter + time.Second))
	updateMu.Unlock()

	if acquireUpdateSlot(2) {
		t.Fatal("acquire past the stale window while the recorded PID is still alive: got true, want false")
	}
	releaseUpdateSlot()
}

// TestAcquireUpdateSlotHardCeilingOverridesLiveness confirms the absolute
// backstop: even a confirmed-alive process can't hold the slot forever, so a
// genuinely wedged run can't lock out retries permanently.
func TestAcquireUpdateSlotHardCeilingOverridesLiveness(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("processAlive is a no-op stub on non-Linux; this test only exercises real liveness checking on Linux")
	}
	resetUpdateSlot(t)

	if !acquireUpdateSlot(1) {
		t.Fatal("first acquire: got false, want true")
	}
	recordUpdatePID(os.Getpid())
	updateMu.Lock()
	updateStarted = time.Now().Add(-(updateHardCeiling + time.Second))
	updateMu.Unlock()

	if !acquireUpdateSlot(2) {
		t.Fatal("acquire past the hard ceiling despite a live PID: got false, want true")
	}
	releaseUpdateSlot()
}

// TestAcquireUpdateSlotReleasesOnTerminalStatus is the regression test for the
// bug adversarial review found: a fast failure used to still lock out retries
// for the full updateStaleAfter window, because acquireUpdateSlot only looked
// at the in-memory started-at timestamp, never at the status file's own
// terminal state.
func TestAcquireUpdateSlotReleasesOnTerminalStatus(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	resetUpdateSlot(t)
	path := config.GetUpdateStatusFilePath()

	if !acquireUpdateSlot(111) {
		t.Fatal("first acquire: got false, want true")
	}
	writeStatusFile(t, path, 111, updateStateFailed)

	if !acquireUpdateSlot(222) {
		t.Fatal("acquire after the in-flight run reported failed: got false, want true (should not wait out updateStaleAfter)")
	}
	releaseUpdateSlot()
}

// TestAcquireUpdateSlotIgnoresStaleUnrelatedStatus confirms the terminal-state
// check is scoped to the run it actually launched: a status file left behind
// by some earlier, unrelated run (different runID) must not be mistaken for
// this run finishing.
func TestAcquireUpdateSlotIgnoresStaleUnrelatedStatus(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	resetUpdateSlot(t)
	path := config.GetUpdateStatusFilePath()

	writeStatusFile(t, path, 999, updateStateSuccess)
	if !acquireUpdateSlot(111) {
		t.Fatal("first acquire: got false, want true")
	}

	if acquireUpdateSlot(222) {
		t.Fatal("acquire while status file only reflects an unrelated older runID: got true, want false")
	}
	releaseUpdateSlot()
}

// TestAcquireUpdateSlotConcurrency proves the check-then-set is actually
// atomic under real concurrent access, not just correct when called
// sequentially. A prior version of this test suite only ever called
// acquireUpdateSlot from a single goroutine, so it gave no signal if the
// mutex's core promise (only one concurrent launch wins) were broken.
func TestAcquireUpdateSlotConcurrency(t *testing.T) {
	resetUpdateSlot(t)

	const attempts = 200
	var wins atomic.Int32
	var wg sync.WaitGroup
	wg.Add(attempts)
	for i := range attempts {
		go func(runID int64) {
			defer wg.Done()
			if acquireUpdateSlot(runID) {
				wins.Add(1)
			}
		}(int64(i))
	}
	wg.Wait()

	if got := wins.Load(); got != 1 {
		t.Fatalf("concurrent acquireUpdateSlot: %d of %d attempts won, want exactly 1", got, attempts)
	}
	releaseUpdateSlot()
}

func TestGetUpdateStatus(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	path := config.GetUpdateStatusFilePath()
	svc := &PanelService{}

	if got := svc.GetUpdateStatus(); got.State != updateStatePending {
		t.Fatalf("missing status file: State = %q, want %q", got.State, updateStatePending)
	}

	writeStatusFile(t, path, 1735689600123456789, updateStateSuccess)
	got := svc.GetUpdateStatus()
	if got.RunID != "1735689600123456789" {
		t.Fatalf("RunID = %q, want %q (must round-trip as a decimal string, not a JSON number, or it loses precision past 2^53 in JS)", got.RunID, "1735689600123456789")
	}
	if got.State != updateStateSuccess {
		t.Fatalf("State = %q, want %q", got.State, updateStateSuccess)
	}

	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := svc.GetUpdateStatus(); got.State != updateStatePending {
		t.Fatalf("corrupt status file: State = %q, want %q", got.State, updateStatePending)
	}

	writeStatusFile(t, path, 1, "some-unrecognized-state")
	if got := svc.GetUpdateStatus(); got.State != updateStatePending {
		t.Fatalf("unrecognized state normalizes to pending: State = %q, want %q", got.State, updateStatePending)
	}
}

func TestStartDetachedUpdateRecordsAndReapsPID(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("detached update launcher only runs on Linux")
	}
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	resetUpdateSlot(t)
	if !acquireUpdateSlot(1) {
		t.Fatal("first acquire: got false, want true")
	}
	defer releaseUpdateSlot()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	cmd := exec.Command("sh", "-c", "read _")
	cmd.Stdin = r
	pid, err := startDetachedUpdate(cmd, 1)
	_ = r.Close()
	if err != nil {
		t.Fatalf("startDetachedUpdate: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("startDetachedUpdate returned pid %d, want > 0", pid)
	}

	updateMu.Lock()
	gotPID := updatePID
	updateStarted = time.Now().Add(-(updateStaleAfter + time.Second))
	updateMu.Unlock()
	if gotPID != pid {
		t.Fatalf("recorded updatePID = %d, want %d", gotPID, pid)
	}
	if acquireUpdateSlot(2) {
		t.Fatal("acquire past stale window while updater is alive: got true, want false")
	}

	_ = w.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		updateMu.Lock()
		gotPID = updatePID
		updateMu.Unlock()
		if gotPID == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if gotPID != 0 {
		t.Fatalf("updatePID after child exited = %d, want 0 (child was not reaped/cleared)", gotPID)
	}
	if !acquireUpdateSlot(2) {
		t.Fatal("acquire past stale window after updater exited without status: got false, want true")
	}
}

func TestStartUpdateRefusesDockerImage(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	t.Setenv("XUI_IN_DOCKER", "true")
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	resetUpdateSlot(t)

	statusPath := config.GetUpdateStatusFilePath()
	sentinel := `{"runId":"88","state":"success","exitCode":0,"finishedAt":1700000000}`
	if err := os.WriteFile(statusPath, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	var downloads atomic.Int32
	origDownload := downloadPanelUpdaterFn
	downloadPanelUpdaterFn = func() (string, error) {
		downloads.Add(1)
		return "", errors.New("unexpected downloader call")
	}
	t.Cleanup(func() { downloadPanelUpdaterFn = origDownload })

	svc := &PanelService{}
	settings := &service.SettingService{}
	for _, tc := range []struct {
		name string
		call func() (int64, error)
	}{
		{
			name: "default_stable",
			call: func() (int64, error) {
				if err := settings.SetDevChannelEnable(false); err != nil {
					t.Fatal(err)
				}
				return svc.StartUpdate()
			},
		},
		{
			name: "default_dev",
			call: func() (int64, error) {
				if err := settings.SetDevChannelEnable(true); err != nil {
					t.Fatal(err)
				}
				return svc.StartUpdate()
			},
		},
		{name: "explicit_stable", call: func() (int64, error) { return svc.StartUpdateChannel(false) }},
		{name: "explicit_dev", call: func() (int64, error) { return svc.StartUpdateChannel(true) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID, err := tc.call()
			if !errors.Is(err, errDockerImageUpdate) {
				t.Fatalf("error = %v, want %v", err, errDockerImageUpdate)
			}
			if runID != 0 {
				t.Fatalf("run ID = %d, want 0", runID)
			}
		})
	}

	if got := downloads.Load(); got != 0 {
		t.Fatalf("downloadPanelUpdater called %d times, want 0", got)
	}
	if !acquireUpdateSlot(99) {
		t.Fatal("update slot was held after Docker refusal, want free")
	}
	releaseUpdateSlot()
	gotStatus, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotStatus) != sentinel {
		t.Fatalf("status file mutated on refusal: got %s, want %s", gotStatus, sentinel)
	}
}

func TestGetUpdateInfoDockerImage(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/latest":
			_, _ = w.Write([]byte(`{"tag_name":"v99.0.0"}`))
		case "/tags/" + devReleaseTag:
			_, _ = w.Write([]byte(`{"tag_name":"dev-latest","body":"commit=deadbeef1234567890abcdef1234567890abcdef"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	origURL := githubReleaseBaseURL
	githubReleaseBaseURL = srv.URL
	t.Cleanup(func() { githubReleaseBaseURL = origURL })

	svc := &PanelService{}
	settings := &service.SettingService{}
	for _, tc := range []struct {
		name      string
		dev       bool
		dockerEnv string
		wantDock  bool
		wantChan  string
		wantJSON  string
	}{
		{name: "stable_docker", dev: false, dockerEnv: "true", wantDock: true, wantChan: "stable", wantJSON: `"dockerImage":true`},
		{name: "stable_host", dev: false, dockerEnv: "", wantDock: false, wantChan: "stable", wantJSON: `"dockerImage":false`},
		{name: "dev_docker", dev: true, dockerEnv: "true", wantDock: true, wantChan: "dev", wantJSON: `"dockerImage":true`},
		{name: "dev_host", dev: true, dockerEnv: "", wantDock: false, wantChan: "dev", wantJSON: `"dockerImage":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XUI_IN_DOCKER", tc.dockerEnv)
			if err := settings.SetDevChannelEnable(tc.dev); err != nil {
				t.Fatal(err)
			}
			info, err := svc.GetUpdateInfo()
			if err != nil {
				t.Fatalf("GetUpdateInfo: %v", err)
			}
			if info.Channel != tc.wantChan || info.DockerImage != tc.wantDock {
				t.Fatalf("info = %+v, want channel=%q dockerImage=%v", info, tc.wantChan, tc.wantDock)
			}
			if tc.dev {
				if info.LatestCommit != "deadbeef" || info.LatestVersion != "dev+deadbeef" {
					t.Fatalf("dev info = %+v, want commit deadbeef", info)
				}
			} else if info.LatestVersion != "v99.0.0" || !info.UpdateAvailable {
				t.Fatalf("stable info = %+v, want v99.0.0 updateAvailable=true", info)
			}
			raw, err := json.Marshal(info)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), tc.wantJSON) {
				t.Fatalf("json = %s, want %s", raw, tc.wantJSON)
			}
		})
	}
}

func TestGetUpdateInfoForChannelReadsFreshMetadataAndIsolatesErrors(t *testing.T) {
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	t.Setenv("XUI_IN_DOCKER", "true")
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))

	var stableTag, devBody atomic.Value
	stableTag.Store("v9.8.7")
	devBody.Store(`{"tag_name":"dev-latest","body":"no commit marker","target_commitish":"main"}`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/latest":
			_, _ = fmt.Fprintf(w, `{"tag_name":%q}`, stableTag.Load().(string))
		case "/tags/" + devReleaseTag:
			_, _ = w.Write([]byte(devBody.Load().(string)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	origURL := githubReleaseBaseURL
	githubReleaseBaseURL = srv.URL
	t.Cleanup(func() { githubReleaseBaseURL = origURL })

	svc := &PanelService{}

	// Malformed dev release must fail without blocking stable lookup.
	if _, err := svc.GetUpdateInfoForChannel(version.ChannelDev); err == nil {
		t.Fatal("malformed dev release: got nil error, want error")
	}
	stableInfo, err := svc.GetUpdateInfoForChannel(version.ChannelStable)
	if err != nil {
		t.Fatalf("stable lookup while dev malformed: %v", err)
	}
	if stableInfo.Channel != "stable" || stableInfo.LatestVersion != "v9.8.7" || !stableInfo.DockerImage {
		t.Fatalf("stable info = %+v, want stable v9.8.7 dockerImage=true", stableInfo)
	}

	// Newly published stable release is observed immediately (no stale Overview or dispatch cache).
	stableTag.Store("v9.9.0")
	overviewInfo, err := svc.GetUpdateInfo()
	if err != nil || overviewInfo.LatestVersion != "v9.9.0" || !overviewInfo.DockerImage {
		t.Fatalf("Overview GetUpdateInfo after new publication = %+v, %v; want v9.9.0 dockerImage=true", overviewInfo, err)
	}
	if ver, err := svc.LatestPublishedVersion(context.Background(), version.ChannelStable); err != nil || ver != "v9.9.0" {
		t.Fatalf("LatestPublishedVersion(stable) = %q, %v; want v9.9.0", ver, err)
	}

	// Valid dev release succeeds and includes dockerImage.
	devBody.Store(`{"tag_name":"dev-latest","body":"commit=a1b2c3d4e5f6a7b8c9d01234567890abcdef1234"}`)
	devInfo, err := svc.GetUpdateInfoForChannel(version.ChannelDev)
	if err != nil {
		t.Fatalf("valid dev lookup: %v", err)
	}
	if devInfo.Channel != "dev" || devInfo.LatestCommit != "a1b2c3d4" || devInfo.LatestVersion != "dev+a1b2c3d4" || !devInfo.DockerImage {
		t.Fatalf("dev info = %+v, want dev+a1b2c3d4 dockerImage=true", devInfo)
	}
	if ver, err := svc.LatestPublishedVersion(context.Background(), version.ChannelDev); err != nil || ver != "dev+a1b2c3d4" {
		t.Fatalf("LatestPublishedVersion(dev) = %q, %v; want dev+a1b2c3d4", ver, err)
	}
	if _, err := svc.GetUpdateInfoForChannel(version.ChannelUnknown); err == nil {
		t.Fatal("unknown channel should fail")
	}
}
