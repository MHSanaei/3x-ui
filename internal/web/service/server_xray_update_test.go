package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func fakeXrayCore(version string, acceptsConfig bool) string {
	return testxray.CoreScript(version, acceptsConfig)
}

func xrayReleaseZip(t *testing.T, core string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("xray")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte(core)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// xrayReleaseServer stands in for GitHub. It lists one version and serves asset with a
// matching .dgst, or a 404 when asset is nil.
func xrayReleaseServer(t *testing.T, version string, asset []byte) {
	t.Helper()
	sum := sha256.Sum256(asset)
	mux := http.NewServeMux()
	mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"tag_name":%q}]`, version)
	})
	mux.HandleFunc("/download/"+version+"/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case asset == nil:
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, ".zip.dgst"):
			fmt.Fprintf(w, "SHA2-256= %s\n", hex.EncodeToString(sum[:]))
		case strings.HasSuffix(r.URL.Path, ".zip"):
			_, _ = w.Write(asset)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	releases, download := xrayReleasesURL, xrayDownloadURL
	xrayReleasesURL, xrayDownloadURL = srv.URL+"/releases", srv.URL+"/download"
	t.Cleanup(func() { xrayReleasesURL, xrayDownloadURL = releases, download })
}

// startFakeCore runs the installed core on the panel's own config, as RestartXray
// would, and stops whichever core is current when the test ends.
// useFreeXrayAPIPort moves the template's API inbound off its default port for tests that
// serve that gRPC API themselves: a real core on this host may already hold the default.
func useFreeXrayAPIPort(t *testing.T) {
	t.Helper()
	settings := SettingService{}
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var cfg xray.Config
	if err := json.Unmarshal([]byte(template), &cfg); err != nil {
		t.Fatal(err)
	}
	for i := range cfg.InboundConfigs {
		if cfg.InboundConfigs[i].Tag == "api" {
			cfg.InboundConfigs[i].Port = freeLoopbackPort(t)
		}
	}
	if err := settings.saveSetting("xrayTemplateConfig", string(mustJSON(t, cfg))); err != nil {
		t.Fatal(err)
	}
}

func startFakeCore(t *testing.T) *xray.Process {
	t.Helper()
	if prev := currentXrayProcess(); prev != nil && prev.IsRunning() {
		_ = prev.Stop()
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	p := xray.NewProcess(cfg)
	if err := p.Start(); err != nil {
		t.Fatalf("start fake core: %v", err)
	}
	waitForTestProcessAPIPort(t, p, p.GetAPIPort())
	restore := SetXrayProcessForTest(p)
	t.Cleanup(func() {
		if current := XrayProcess(); current != nil {
			_ = current.Stop()
		}
		_ = p.Stop()
		restore()
		// restore() keeps the hold-back reason that a refused restart sets.
		xrayState.setMismatchCause("")
	})
	return p
}

func TestUpdateXray(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}
	const current, next = "26.6.27", "26.7.1"
	installed := fakeXrayCore(current, true)

	for _, tc := range []struct {
		name        string
		candidate   string // the release's core; empty makes the download 404
		conflict    bool   // two inbounds on one port, added after the old core starts
		wantErr     string
		wantBinary  string
		wantVersion string
	}{
		{
			// The running core hosts the panel egress bridge. Stopping it first made the
			// download bypass the bridge, and when that failed every client stayed offline.
			name:        "failed download leaves the running core alone",
			wantErr:     "unexpected HTTP 404",
			wantBinary:  installed,
			wantVersion: current,
		},
		{
			name:        "core that refuses the config is not installed",
			candidate:   fakeXrayCore(next, false),
			wantErr:     "fake core refuses this config",
			wantBinary:  installed,
			wantVersion: current,
		},
		{
			name:        "accepted core replaces the running one",
			candidate:   fakeXrayCore(next, true),
			wantBinary:  fakeXrayCore(next, true),
			wantVersion: next,
		},
		{
			// A refused restart keeps the old core running, but the new binary is
			// already on disk, so the error has to say the update is installed.
			name:        "refused restart reports the installed core",
			candidate:   fakeXrayCore(next, true),
			conflict:    true,
			wantErr:     "is installed, but the restart failed: xray config refused",
			wantBinary:  fakeXrayCore(next, true),
			wantVersion: current,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbDir := t.TempDir()
			t.Setenv("XUI_DB_FOLDER", dbDir)
			dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			t.Setenv("XUI_LOG_FOLDER", t.TempDir())

			binary := filepath.Join(binFolder, xray.GetBinaryName())
			if err := os.WriteFile(binary, []byte(installed), 0o755); err != nil {
				t.Fatal(err)
			}
			useFreeXrayAPIPort(t)
			running := startFakeCore(t)
			if tc.conflict {
				for _, tag := range []string{"first", "second"} {
					seedInboundConflict(t, tag, "0.0.0.0", 4443, model.VLESS, `{"network":"tcp"}`, `{}`)
				}
			}

			var asset []byte
			if tc.candidate != "" {
				asset = xrayReleaseZip(t, tc.candidate)
			}
			xrayReleaseServer(t, "v"+next, asset)

			err := (&ServerService{}).UpdateXray("v" + next)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("UpdateXray: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("UpdateXray error = %v, want it to contain %q", err, tc.wantErr)
			}
			if tc.wantErr != "" && (XrayProcess() != running || !running.IsRunning()) {
				t.Fatal("a failed update stopped or replaced the running core")
			}
			if got := XrayProcess().GetXrayVersion(); got != tc.wantVersion {
				t.Fatalf("running core version = %q, want %q", got, tc.wantVersion)
			}
			got, err := os.ReadFile(binary)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.wantBinary {
				t.Fatalf("installed core:\n%s\nwant:\n%s", got, tc.wantBinary)
			}
			leftovers, err := filepath.Glob(filepath.Join(binFolder, ".*"))
			if err != nil || len(leftovers) > 0 {
				t.Fatalf("temp files left in the bin folder: %v (glob err %v)", leftovers, err)
			}
		})
	}
}

// A core before 26.10.31 fails its config test while a listed geodata asset is missing,
// with or without a schedule; the installed 26.12.22 runs the same config without the file.
func TestUpdateXrayFetchesTheGeofileAnOlderCoreStats(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}
	const current, older = "26.12.22", "26.10.21"
	installed := fakeXrayCore(current, true)
	candidate := testxray.CoreScriptRequiringAsset(older, "geoip_IR.dat")

	for _, tc := range []struct {
		name        string
		upstream    fakeUpstream
		wantErr     string
		wantBinary  string
		wantVersion string
		wantFile    string
	}{
		{
			name:        "the database is on disk before the staged core is tested",
			upstream:    fakeUpstream{assets: map[string]string{"geoip.dat": "iran ranges"}},
			wantBinary:  candidate,
			wantVersion: older,
			wantFile:    "iran ranges",
		},
		{
			name:        "a database that cannot be downloaded leaves the running core alone",
			upstream:    fakeUpstream{assets: map[string]string{"geoip.dat": "never uploaded"}, emptyRelease: true},
			wantErr:     "xray v26.10.21 was not installed: geo database geoip_IR.dat could not be downloaded: ",
			wantBinary:  installed,
			wantVersion: current,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbDir := t.TempDir()
			t.Setenv("XUI_DB_FOLDER", dbDir)
			dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
			binFolder := t.TempDir()
			t.Setenv("XUI_BIN_FOLDER", binFolder)
			t.Setenv("XUI_LOG_FOLDER", t.TempDir())
			unsetXrayAssetLocation(t)
			clear(xrayGeofileFetches.failures)
			t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
			serveGeoipIR(t, tc.upstream)

			binary := filepath.Join(binFolder, xray.GetBinaryName())
			if err := os.WriteFile(binary, []byte(installed), 0o755); err != nil {
				t.Fatal(err)
			}
			useFreeXrayAPIPort(t)
			setTemplateGeodata(t, unscheduledGeoipIR)
			running := startFakeCore(t)
			t.Cleanup(xrayGeofileFetches.running.Wait)
			xrayReleaseServer(t, "v"+older, xrayReleaseZip(t, candidate))

			err := (&ServerService{}).UpdateXray("v" + older)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("UpdateXray: %v", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("UpdateXray error = %v, want it to contain %q", err, tc.wantErr)
			}
			if tc.wantErr != "" && (XrayProcess() != running || !running.IsRunning()) {
				t.Fatal("a failed update stopped or replaced the running core")
			}
			if got := XrayProcess().GetXrayVersion(); got != tc.wantVersion {
				t.Fatalf("running core version = %q, want %q", got, tc.wantVersion)
			}
			got, err := os.ReadFile(binary)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.wantBinary {
				t.Fatalf("installed core:\n%s\nwant:\n%s", got, tc.wantBinary)
			}
			file, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat"))
			if tc.wantFile == "" && !os.IsNotExist(err) {
				t.Fatalf("geoip_IR.dat = %q, %v; want no file", file, err)
			}
			if tc.wantFile != "" && string(file) != tc.wantFile {
				t.Fatalf("geoip_IR.dat = %q, %v; want %q", file, err, tc.wantFile)
			}
		})
	}
}

func TestRestartXrayPreflightKeepsWorkingCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "preflight-test")
	candidate := filepath.Join(filepath.Dir(xray.GetBinaryPath()), "candidate")
	if err := os.WriteFile(candidate, []byte(fakeXrayCore("99.0.0", false)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidate, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	svc := XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginWatchdog); err == nil || !strings.Contains(err.Error(), "config test") {
		t.Fatalf("forced restart with rejected candidate: %v", err)
	}
	if currentXrayProcess() != first || !first.IsRunning() {
		t.Fatal("rejected candidate replaced the healthy core")
	}
}

func TestRestartXrayReportsEarlyExitAfterPreflight(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "preflight-early-exit")
	candidate := filepath.Join(filepath.Dir(xray.GetBinaryPath()), "candidate")
	exitsOnStart := testxray.CoreScriptWithPreStart("99.0.0", true, "exit 23")
	if err := os.WriteFile(candidate, []byte(exitsOnStart), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidate, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	svc := XrayService{}
	err := svc.RestartXrayFrom(true, XrayOriginWatchdog)
	if err == nil || !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("an unsuccessful startup was not reported: %v", err)
	}
	if svc.IsXrayRunning() || first.IsRunning() {
		t.Fatal("restart failure left a process marked as running")
	}
}

func TestXrayRecoveryRequiresPriorHandlersRemainAuthorized(t *testing.T) {
	prior := &xray.Config{
		InboundConfigs: []xray.InboundConfig{
			{Tag: "existing", Settings: []byte(`{"clients":[{"email":"previous"}]}`)},
		},
	}
	added := *prior
	added.InboundConfigs = append(append([]xray.InboundConfig(nil), prior.InboundConfigs...), xray.InboundConfig{Tag: "new"})
	if !retainsPriorXrayConfig(&added, prior) {
		t.Fatal("an additive config may safely restore still-authorized handlers")
	}
	added.InboundConfigs[0].Settings = []byte(`{"clients":[]}`)
	if retainsPriorXrayConfig(&added, prior) {
		t.Fatal("restore would revive a removed client")
	}
	added.InboundConfigs[0] = prior.InboundConfigs[0]
	added.RouterConfig = []byte(`{"rules":[{"outboundTag":"deny"}]}`)
	if retainsPriorXrayConfig(&added, prior) {
		t.Fatal("restore would replay stale routing policy")
	}
}

func TestRestartXrayRestoresWorkingInboundsAfterAdditiveStartupFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	for _, tc := range []struct {
		name   string
		change func(db *gorm.DB, inboundID int, email string) error
		stale  bool
	}{
		{name: "still authorized"},
		{name: "unrelated commits before launch", change: func(db *gorm.DB, inboundID int, _ string) error {
			for range 4 {
				if err := db.Model(&model.Inbound{}).Where("id = ?", inboundID).
					UpdateColumn("up", gorm.Expr("up + 1")).Error; err != nil {
					return err
				}
			}
			return db.Create(&model.Setting{Key: "fixture-recovery-unrelated", Value: "changed"}).Error
		}},
		{name: "revoked before launch", stale: true, change: func(db *gorm.DB, _ int, email string) error {
			return db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error
		}},
		{name: "inbound disabled before launch", stale: true, change: func(db *gorm.DB, inboundID int, _ string) error {
			return db.Model(&model.Inbound{}).Where("id = ?", inboundID).Update("enable", false).Error
		}},
		{name: "expired before disable is committed", stale: true, change: func(db *gorm.DB, inboundID int, email string) error {
			var stat xray.ClientTraffic
			return db.Where("email = ?", email).Assign(xray.ClientTraffic{
				Email: email, InboundId: inboundID, Enable: true, ExpiryTime: time.Now().Add(-time.Second).UnixMilli(),
			}).FirstOrCreate(&stat).Error
		}},
		{name: "session cutoff requested before launch", stale: true, change: func(_ *gorm.DB, _ int, _ string) error {
			markSessionDropPending()
			return nil
		}},
		{name: "routing changed before launch", stale: true, change: func(db *gorm.DB, _ int, _ string) error {
			var row model.Setting
			if err := db.Where("key = ?", "xrayTemplateConfig").Take(&row).Error; err != nil {
				return err
			}
			var template xray.Config
			if err := json.Unmarshal([]byte(row.Value), &template); err != nil {
				return err
			}
			template.RouterConfig = []byte(`{"domainStrategy":"IPOnDemand","rules":[]}`)
			updated, err := json.Marshal(&template)
			if err != nil {
				return err
			}
			return db.Model(&row).UpdateColumn("value", string(updated)).Error
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var beforeCommit func(int, string)
			if tc.change != nil {
				beforeCommit = func(inboundID int, email string) {
					committed := make(chan error, 1)
					go func() { committed <- tc.change(database.GetDB(), inboundID, email) }()
					if err := <-committed; err != nil {
						t.Fatalf("commit concurrent change before recovery launch: %v", err)
					}
				}
			}
			testRestartXrayRecovery(t, beforeCommit, tc.stale)
		})
	}
}

func TestXrayRecoveryWaitsForTrafficCommitPostgres(t *testing.T) {
	if runtime.GOOS == "windows" || !database.IsPostgres() {
		t.Skip("requires PostgreSQL and a POSIX core fixture")
	}
	testRestartXrayRecovery(t, func(inboundID int, email string) {
		db := database.GetDB()
		held, release := make(chan struct{}), make(chan struct{})
		committed := make(chan error, 1)
		go func() {
			committed <- runSerializedTx(func(tx *gorm.DB) error {
				if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundID).
					UpdateColumn("up", gorm.Expr("up + 1")).Error; err != nil {
					return err
				}
				if err := tx.Model(&xray.ClientTraffic{}).Where("email = ?", email).
					UpdateColumn("up", gorm.Expr("up + 1")).Error; err != nil {
					return err
				}
				close(held)
				<-release
				return nil
			})
		}()
		select {
		case <-held:
		case err := <-committed:
			t.Fatalf("hold traffic writer transaction: %v", err)
		case <-time.After(xrayRecoveryLockWait):
			close(release)
			t.Fatal("traffic writer did not acquire its locks")
		}

		observed := make(chan error, 1)
		go func() {
			defer close(release)
			observed <- waitForXrayRecoveryShareLock(t.Context(), db, "inbounds")
		}()
		t.Cleanup(func() {
			if err := <-observed; err != nil {
				t.Errorf("recovery did not wait for the traffic writer: %v", err)
			}
			if err := <-committed; err != nil {
				t.Errorf("commit traffic counters: %v", err)
			}
		})
	}, false)
}

func waitForXrayRecoveryShareLock(parent context.Context, db *gorm.DB, table string) error {
	ctx, cancel := context.WithTimeout(parent, xrayRecoveryLockWait)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	const query = `SELECT EXISTS (
		SELECT 1 FROM pg_locks
		WHERE relation = to_regclass(?) AND mode = 'ShareLock' AND NOT granted
	)`
	for {
		var waiting bool
		if err := db.WithContext(ctx).Raw(query, table).Row().Scan(&waiting); err != nil || waiting {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func TestXrayRecoveryWaitsForMasterRoutingCommitPostgres(t *testing.T) {
	if runtime.GOOS == "windows" || !database.IsPostgres() {
		t.Skip("requires PostgreSQL and a POSIX core fixture")
	}
	const rules = `[{"type":"field","domain":["full:recovery-policy.example"],"outboundTag":"blocked"}]`
	sum := sha256.Sum256([]byte(rules))
	testRestartXrayRecovery(t, func(_ int, _ string) {
		db := database.GetDB()
		writer := db.Begin()
		if writer.Error != nil {
			t.Fatal(writer.Error)
		}
		if err := writer.Create(&model.MasterRouting{
			MasterGuid: "recovery-master", Rules: rules, Hash: hex.EncodeToString(sum[:]),
		}).Error; err != nil {
			_ = writer.Rollback().Error
			t.Fatal(err)
		}

		// Commit the new policy only after the recovery transaction has tried to lock its table.
		observed, committed := make(chan error, 1), make(chan error, 1)
		go func() {
			observed <- waitForXrayRecoveryShareLock(t.Context(), db, "master_routings")
			committed <- writer.Commit().Error
		}()
		t.Cleanup(func() {
			if err := <-observed; err != nil {
				t.Errorf("recovery did not wait for the master routing writer: %v", err)
			}
			if err := <-committed; err != nil {
				t.Errorf("commit master routing policy: %v", err)
			}
		})
	}, true)
	desired, err := (&XrayService{}).GetXrayConfig()
	if err != nil || !bytes.Contains(desired.RouterConfig, []byte("full:recovery-policy.example")) {
		t.Fatalf("committed master routing policy did not reach the desired config: %v", err)
	}
}

func TestXrayRecoveryWithSingleDBConnection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	t.Setenv("XUI_DB_MAX_OPEN_CONNS", "1")
	testRestartXrayRecovery(t, nil, false)
}

const recoveryTestEmail = "recovery-existing"

func prepareXrayRecoveryTest(t *testing.T) (*model.Inbound, *xray.Process) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("xray_recovery")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	inbound, first := setupDepletionCoreFixture(t, recoveryTestEmail)
	needReconcile := isNeedXrayReconcile.Load()
	t.Cleanup(func() { isNeedXrayReconcile.Store(needReconcile) })
	svc := XrayService{}
	templateText, err := svc.settingService.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var template xray.Config
	if err := json.Unmarshal([]byte(templateText), &template); err != nil {
		t.Fatal(err)
	}
	template.InboundConfigs = append(template.InboundConfigs, xray.InboundConfig{
		Tag: "recovery-added-inbound", Port: freeLoopbackPort(t), Protocol: "vless",
		Listen: []byte(`"127.0.0.1"`), Settings: []byte(`{"clients":[],"decryption":"none"}`),
	})
	if err := svc.settingService.saveSetting("xrayTemplateConfig", string(mustJSON(t, template))); err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(filepath.Dir(xray.GetBinaryPath()), "candidate")
	rejectAddition := testxray.CoreScriptWithPreStart("99.0.0", true, `if grep -q 'recovery-added-inbound' "$2"; then exit 23; fi`)
	if err := os.WriteFile(candidate, []byte(rejectAddition), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(candidate, xray.GetBinaryPath()); err != nil {
		t.Fatal(err)
	}
	return inbound, first
}

func testRestartXrayRecovery(t *testing.T, beforeCommit func(int, string), wantStale bool) {
	t.Helper()
	inbound, first := prepareXrayRecoveryTest(t)
	svc := XrayService{}
	if beforeCommit != nil {
		svc.beforeRecoveryCommit = func() { beforeCommit(inbound.Id, recoveryTestEmail) }
	}
	err := svc.RestartXrayFrom(true, XrayOriginWatchdog)
	if err == nil || !strings.Contains(err.Error(), "exited during startup") {
		t.Fatalf("candidate restart should still report the failure: %v", err)
	}
	if wantStale {
		if !errors.Is(err, errXrayRecoveryStale) || svc.IsXrayRunning() {
			t.Fatalf("recovery admitted a stale launch: %v", err)
		}
		config, err := os.ReadFile(xray.GetConfigPath())
		if err != nil || !bytes.Contains(config, []byte("recovery-added-inbound")) {
			t.Fatalf("stale recovery published its config: %v", err)
		}
		return
	}
	requireXrayRecovered(t, first)
}

func requireXrayRecovered(t *testing.T, first *xray.Process) {
	t.Helper()
	recovered := currentXrayProcess()
	if recovered == first || !recovered.IsRunning() || !recovered.GetConfig().Equals(first.GetConfig()) {
		t.Fatal("recovery did not restore the still-authorized configuration")
	}
	if !strings.Contains(xrayState.heldBackReason(), "were restored") {
		t.Fatal("recovery did not retain the candidate's failed status")
	}
	desired, err := (&XrayService{}).GetXrayConfig()
	if err != nil || !retainsPriorXrayConfig(desired, recovered.GetConfig()) {
		t.Fatalf("recovery modified desired configuration: %v", err)
	}
}
