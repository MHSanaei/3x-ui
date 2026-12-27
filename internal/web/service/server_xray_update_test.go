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
	"sync"
	"sync/atomic"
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
	prevPatchBuild := xrayCorePatchBuild
	xrayCorePatchBuild = nil
	t.Cleanup(func() { xrayCorePatchBuild = prevPatchBuild })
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

func TestUpdateXrayRecordsCutoffDigestOnlyForPatchedCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}
	const current, next = "26.6.27", "26.7.1"
	for _, tc := range []struct {
		name        string
		patch       func(staged string) (string, error)
		staleDigest bool
		wantErr     string
		wantPatched bool
	}{
		{
			name: "patched core records the installed digest",
			patch: func(staged string) (string, error) {
				data, err := os.ReadFile(staged)
				if err != nil {
					return "", err
				}
				patched := staged + ".patched"
				if err := os.WriteFile(patched, append(data, []byte("\n# cutoff patch\n")...), 0o755); err != nil {
					return "", err
				}
				return patched, nil
			},
			staleDigest: true,
			wantPatched: true,
		},
		{
			name:        "unpatched official core removes the recorded digest",
			staleDigest: true,
		},
		{
			name: "failed patch leaves no recorded digest",
			patch: func(string) (string, error) {
				return "", errors.New("patch unavailable")
			},
			wantErr: "targeted-cutoff patch failed",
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
			if err := os.WriteFile(binary, []byte(fakeXrayCore(current, true)), 0o755); err != nil {
				t.Fatal(err)
			}
			useFreeXrayAPIPort(t)
			startFakeCore(t)

			digestPath := filepath.Join(binFolder, installedCutoffDigestFile)
			if tc.staleDigest {
				if err := os.WriteFile(digestPath, []byte("stale\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			prevPatch := xrayCorePatchBuild
			if tc.patch != nil {
				xrayCorePatchBuild = func(_ string, staged string) (string, error) {
					return tc.patch(staged)
				}
			} else {
				xrayCorePatchBuild = nil
			}
			t.Cleanup(func() { xrayCorePatchBuild = prevPatch })

			xrayReleaseServer(t, "v"+next, xrayReleaseZip(t, fakeXrayCore(next, true)))
			err := (&ServerService{}).UpdateXray("v" + next)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("UpdateXray error = %v, want it to contain %q", err, tc.wantErr)
				}
			} else if err != nil {
				t.Fatalf("UpdateXray: %v", err)
			}

			if tc.wantPatched {
				wantData, err := os.ReadFile(binary)
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256(wantData)
				want := hex.EncodeToString(sum[:])
				if got := readInstalledCutoffDigest(); got != want {
					t.Fatalf("recorded digest = %q, want %q", got, want)
				}
				rawDigest, err := os.ReadFile(digestPath)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.TrimSpace(string(rawDigest)); got != want {
					t.Fatalf("digest file = %q, want %q", got, want)
				}
			} else if _, err := os.Stat(digestPath); !os.IsNotExist(err) {
				t.Fatalf("digest file still exists: %v", err)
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
			wantErr:     "geo database geoip_IR.dat could not be downloaded: ",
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

func fakeLegacyGeodataCore(version string, requireAsset bool, badVersionOutput bool) string {
	verOut := "Xray " + version + " (fake)"
	if badVersionOutput {
		verOut = "unknown-core"
	}
	check := "if grep -q 'incompatible-staged-marker' \"$4\"; then echo 'incompatible marker'; exit 23; fi; "
	if requireAsset {
		check += "if grep -q 'geoip_IR.dat' \"$4\" && [ ! -f \"$(dirname \"$0\")/geoip_IR.dat\" ]; then echo 'invalid geodata asset file: geoip_IR.dat'; exit 23; fi; "
	}
	check += "exit 0"
	runCmd := "exec sleep 60"
	if bin, err := testxray.FakeCoreBinary(); err == nil && bin != "" {
		runCmd = fmt.Sprintf("exec %q -c \"$2\"", bin)
	}
	return "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"-version) echo '" + verOut + "' ;;\n" +
		"'run -test -c '*) [ \"$4\" = \"stdin:\" ] || [ -s \"$4\" ] || exit 98; " + check + " ;;\n" +
		"'-c '*) " + runCmd + " ;;\n" +
		"*) exit 99 ;;\n" +
		"esac\n"
}

func TestUpdateXrayUnscheduledGeodata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}

	setupUpdateEnv := func(t *testing.T, currentScript string) (string, string, *xray.Process) {
		t.Helper()
		dbDir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dbDir)
		dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
		resetXrayAdmissionGlobals(t)
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		t.Cleanup(xrayGeofileFetches.running.Wait)

		binary := filepath.Join(binFolder, xray.GetBinaryName())
		if err := os.WriteFile(binary, []byte(currentScript), 0o755); err != nil {
			t.Fatal(err)
		}
		useFreeXrayAPIPort(t)
		writeTemplateGeodata(t, unscheduledGeoipIR)
		running := startFakeCore(t)
		return binFolder, binary, running
	}

	assertNoTempLeftovers := func(t *testing.T, binFolder string) {
		t.Helper()
		leftovers, err := filepath.Glob(filepath.Join(binFolder, ".*"))
		if err != nil || len(leftovers) > 0 {
			t.Fatalf("temp files left in bin folder: %v (err %v)", leftovers, err)
		}
	}

	t.Run("modern to legacy downloads unscheduled asset while modern core stays up", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		legacy := fakeLegacyGeodataCore("26.10.21", true, false)
		binFolder, binary, running := setupUpdateEnv(t, modern)

		dlStarted := make(chan struct{})
		release := make(chan struct{})
		closeRelease := sync.OnceFunc(func() { close(release) })
		t.Cleanup(closeRelease)

		const body = "iran ranges"
		sum := sha256.Sum256([]byte(body))
		mux := http.NewServeMux()
		mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
		})
		mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-dlStarted:
			default:
				close(dlStarted)
			}
			<-release
			_, _ = w.Write([]byte(body))
		})
		mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
		})
		geoSrv := httptest.NewServer(mux)
		t.Cleanup(geoSrv.Close)
		origAllowlist := geofileAllowlist
		geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {geoSrv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
		t.Cleanup(func() { geofileAllowlist = origAllowlist })

		xrayReleaseServer(t, "v26.10.21", xrayReleaseZip(t, legacy))

		done := make(chan error, 1)
		go func() { done <- (&ServerService{}).UpdateXray("v26.10.21") }()

		<-dlStarted
		// Running modern core must stay up untouched while staged download is blocked.
		if XrayProcess() != running || !running.IsRunning() {
			t.Fatal("running modern core stopped during staged geofile download")
		}
		if got, err := os.ReadFile(binary); err != nil || string(got) != modern {
			t.Fatal("target binary was replaced before download and check finished")
		}
		closeRelease()

		if err := <-done; err != nil {
			t.Fatalf("UpdateXray: %v", err)
		}
		if got := XrayProcess().GetXrayVersion(); got != "26.10.21" {
			t.Fatalf("running version = %q, want 26.10.21", got)
		}
		if got, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat")); err != nil || string(got) != body {
			t.Fatalf("geoip_IR.dat = %q, %v", got, err)
		}
		assertNoTempLeftovers(t, binFolder)
	})

	t.Run("legacy to modern makes zero geofile HTTP requests", func(t *testing.T) {
		legacy := fakeLegacyGeodataCore("26.10.21", false, false)
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		binFolder, _, _ := setupUpdateEnv(t, legacy)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		origAllowlist := geofileAllowlist
		geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
		t.Cleanup(func() { geofileAllowlist = origAllowlist })

		xrayReleaseServer(t, "v26.12.22", xrayReleaseZip(t, modern))
		if err := (&ServerService{}).UpdateXray("v26.12.22"); err != nil {
			t.Fatalf("UpdateXray: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("geofile HTTP requests = %d, want 0", hits.Load())
		}
		assertNoTempLeftovers(t, binFolder)
	})

	t.Run("unknown probe downloads nothing and preserves running core", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		unknown := fakeLegacyGeodataCore("26.10.21", true, true)
		binFolder, binary, running := setupUpdateEnv(t, modern)

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)
		origAllowlist := geofileAllowlist
		geofileAllowlist = map[string]geofileEntry{"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"}}
		t.Cleanup(func() { geofileAllowlist = origAllowlist })

		xrayReleaseServer(t, "v26.10.21", xrayReleaseZip(t, unknown))
		err := (&ServerService{}).UpdateXray("v26.10.21")
		if err == nil || !strings.Contains(err.Error(), "failed the config check") {
			t.Fatalf("UpdateXray err = %v, want config check failure", err)
		}
		if hits.Load() != 0 || XrayProcess() != running || !running.IsRunning() {
			t.Fatalf("hits=%d running=%v", hits.Load(), running.IsRunning())
		}
		if got, err := os.ReadFile(binary); err != nil || string(got) != modern {
			t.Fatal("target binary was altered after unknown probe rejection")
		}
		assertNoTempLeftovers(t, binFolder)
	})

	t.Run("failed download preserves running core and cleans temp files", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		legacy := fakeLegacyGeodataCore("26.10.21", true, false)
		binFolder, binary, running := setupUpdateEnv(t, modern)

		serveGeoipIR(t, fakeUpstream{assets: map[string]string{"geoip.dat": "never"}, emptyRelease: true})
		xrayReleaseServer(t, "v26.10.21", xrayReleaseZip(t, legacy))

		err := (&ServerService{}).UpdateXray("v26.10.21")
		if err == nil || !strings.Contains(err.Error(), "failed preparing required geo databases") {
			t.Fatalf("UpdateXray err = %v, want geo database failure", err)
		}
		if XrayProcess() != running || !running.IsRunning() {
			t.Fatal("running core was stopped after failed download")
		}
		if got, err := os.ReadFile(binary); err != nil || string(got) != modern {
			t.Fatal("target binary changed after failed download")
		}
		assertNoTempLeftovers(t, binFolder)
	})

	for _, tc := range []struct {
		name    string
		mutate  func(t *testing.T)
		wantErr string
	}{
		{
			name: "incompatible template saved during held download is rejected on fresh check",
			mutate: func(t *testing.T) {
				writeTemplateGeodata(t, `{"assets":[{"url":"https://example.com/incompatible-staged-marker","file":"geoip_IR.dat"}]}`)
			},
			wantErr: "failed the config check",
		},
		{
			name: "newly referenced missing geofile during held download fails cleanly without looping",
			mutate: func(t *testing.T) {
				writeTemplateGeodata(t, `{"assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"}]}`)
			},
			wantErr: "requires newly referenced geo database geoip_RU.dat",
		},
		{
			name: "manual stop during held download aborts before swap",
			mutate: func(t *testing.T) {
				if err := (&XrayService{}).StopXray(); err != nil {
					t.Fatalf("StopXray: %v", err)
				}
			},
			wantErr: "panel state changed during geo database download",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modern := fakeLegacyGeodataCore("26.12.22", false, false)
			legacy := fakeLegacyGeodataCore("26.10.21", true, false)
			binFolder, binary, running := setupUpdateEnv(t, modern)

			dlStarted := make(chan struct{})
			release := make(chan struct{})
			closeRelease := sync.OnceFunc(func() { close(release) })
			t.Cleanup(closeRelease)

			const body = "iran ranges"
			sum := sha256.Sum256([]byte(body))
			mux := http.NewServeMux()
			mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-dlStarted:
				default:
					close(dlStarted)
				}
				<-release
				_, _ = w.Write([]byte(body))
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
			})
			geoSrv := httptest.NewServer(mux)
			t.Cleanup(geoSrv.Close)
			origAllowlist := geofileAllowlist
			geofileAllowlist = map[string]geofileEntry{
				"geoip_IR.dat": {geoSrv.URL + "/ir", "geoip.dat", "geoip_IR.dat"},
				"geoip_RU.dat": {geoSrv.URL + "/ru", "geoip.dat", "geoip_RU.dat"},
			}
			t.Cleanup(func() { geofileAllowlist = origAllowlist })

			xrayReleaseServer(t, "v26.10.21", xrayReleaseZip(t, legacy))
			done := make(chan error, 1)
			go func() { done <- (&ServerService{}).UpdateXray("v26.10.21") }()

			<-dlStarted
			tc.mutate(t)
			closeRelease()

			err := <-done
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UpdateXray err = %v, want %q", err, tc.wantErr)
			}
			if got, err := os.ReadFile(binary); err != nil || string(got) != modern {
				t.Fatal("target binary was replaced despite concurrent mutation")
			}
			if !strings.Contains(tc.name, "manual stop") && (XrayProcess() != running || !running.IsRunning()) {
				t.Fatal("running modern core was disrupted")
			}
			assertNoTempLeftovers(t, binFolder)
		})
	}

	t.Run("unrelated config edit during non-geodata check does not abort switch", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		binFolder, _, _ := setupUpdateEnv(t, modern)
		writeTemplateGeodata(t, "")

		barrierDir := t.TempDir()
		entered := filepath.Join(barrierDir, "entered")
		proceed := filepath.Join(barrierDir, "proceed")
		runCmd := "exec sleep 60"
		if bin, err := testxray.FakeCoreBinary(); err == nil && bin != "" {
			runCmd = fmt.Sprintf("exec %q -c \"$2\"", bin)
		}
		slowCheckCore := fmt.Sprintf("#!/bin/sh\n"+
			"case \"$*\" in\n"+
			"-version) echo 'Xray 26.12.23 (fake)' ;;\n"+
			"'run -test -c '*) touch %q; while [ ! -f %q ]; do sleep 0.01; done; exit 0 ;;\n"+
			"'-c '*) %s ;;\n"+
			"*) exit 99 ;;\n"+
			"esac\n", entered, proceed, runCmd)
		xrayReleaseServer(t, "v26.12.23", xrayReleaseZip(t, slowCheckCore))

		done := make(chan error, 1)
		go func() { done <- (&ServerService{}).UpdateXray("v26.12.23") }()

		waitForFileBarrier(t, entered, 5*time.Second)
		xrayState.noteConfigChange()
		if err := os.WriteFile(proceed, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatalf("UpdateXray aborted on unrelated config edit: %v", err)
		}
		if got := XrayProcess().GetXrayVersion(); got != "26.12.23" {
			t.Fatalf("running version = %q, want 26.12.23", got)
		}
		assertNoTempLeftovers(t, binFolder)
	})

	t.Run("modern staged core auto-fetches missing scheduled asset and guards mutations", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			cancel        bool
			mutate        func(t *testing.T)
			wantErr       string
			expectStopped bool
		}{
			{name: "succeeds with single fetch"},
			{
				name: "newly referenced scheduled asset during wait aborts before swap",
				mutate: func(t *testing.T) {
					writeTemplateGeodata(t, `{"cron":"0 4 * * *","assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"}]}`)
				},
				wantErr: "requires newly referenced geo database geoip_RU.dat",
			},
			{
				name: "manual stop during wait aborts without restarting stopped core",
				mutate: func(t *testing.T) {
					if err := (&XrayService{}).StopXray(); err != nil {
						t.Fatalf("StopXray: %v", err)
					}
				},
				wantErr:       "panel state changed during geo database download",
				expectStopped: true,
			},
			{
				name:    "request cancel during wait aborts before swap",
				cancel:  true,
				wantErr: context.Canceled.Error(),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				modernOld := fakeLegacyGeodataCore("26.12.22", false, false)
				modernNew := testxray.CoreScriptRequiringAsset("26.12.23", "geoip_IR.dat")
				binFolder, binary, running := setupUpdateEnv(t, modernOld)
				writeTemplateGeodata(t, scheduledGeoipIR)

				dlStarted := make(chan struct{})
				releaseDL := make(chan struct{})
				closeDL := sync.OnceFunc(func() { close(releaseDL) })
				t.Cleanup(closeDL)
				var irHits, ruHits atomic.Int32

				const body = "scheduled iran ranges"
				sum := sha256.Sum256([]byte(body))
				mux := http.NewServeMux()
				mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
				})
				mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
					irHits.Add(1)
					select {
					case <-dlStarted:
					default:
						close(dlStarted)
					}
					<-releaseDL
					_, _ = w.Write([]byte(body))
				})
				mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
					_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
				})
				mux.HandleFunc("/ru/", func(w http.ResponseWriter, r *http.Request) {
					ruHits.Add(1)
					http.Error(w, "unexpected secondary download", http.StatusInternalServerError)
				})
				geoSrv := httptest.NewServer(mux)
				t.Cleanup(geoSrv.Close)
				origAllowlist := geofileAllowlist
				geofileAllowlist = map[string]geofileEntry{
					"geoip_IR.dat": {geoSrv.URL + "/ir", "geoip.dat", "geoip_IR.dat"},
					"geoip_RU.dat": {geoSrv.URL + "/ru", "geoip.dat", "geoip_RU.dat"},
				}
				t.Cleanup(func() { geofileAllowlist = origAllowlist })

				xrayReleaseServer(t, "v26.12.23", xrayReleaseZip(t, modernNew))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- (&ServerService{}).UpdateXrayContext(ctx, "v26.12.23") }()

				<-dlStarted
				if tc.cancel {
					cancel()
				}
				if tc.mutate != nil {
					tc.mutate(t)
				}
				closeDL()

				err := <-done
				if tc.wantErr == "" {
					if err != nil {
						t.Fatalf("UpdateXrayContext: %v", err)
					}
					if irHits.Load() != 1 || ruHits.Load() != 0 {
						t.Fatalf("geofile fetches ir=%d ru=%d, want 1 and 0", irHits.Load(), ruHits.Load())
					}
					if got := XrayProcess().GetXrayVersion(); got != "26.12.23" {
						t.Fatalf("running version = %q, want 26.12.23", got)
					}
					if got, err := os.ReadFile(filepath.Join(binFolder, "geoip_IR.dat")); err != nil || string(got) != body {
						t.Fatalf("geoip_IR.dat = %q, %v", got, err)
					}
				} else {
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("UpdateXrayContext err = %v, want %q", err, tc.wantErr)
					}
					if ruHits.Load() != 0 {
						t.Fatalf("unexpected secondary downloads = %d, want 0", ruHits.Load())
					}
					if got, err := os.ReadFile(binary); err != nil || string(got) != modernOld {
						t.Fatal("target binary changed despite aborted modern scheduled fetch")
					}
					if tc.expectStopped {
						if !isManuallyStopped.Load() || (XrayProcess() != nil && XrayProcess().IsRunning()) {
							t.Fatal("manually stopped core was unexpectedly restarted")
						}
					} else if XrayProcess() != running || !running.IsRunning() {
						t.Fatal("running modern core PID changed or stopped")
					}
				}
				xrayGeofileFetches.running.Wait()
				assertNoTempLeftovers(t, binFolder)
			})
		}
	})

	for _, tc := range []struct {
		name          string
		mutate        func(t *testing.T)
		wantErr       string
		expectStopped bool
	}{
		{
			name: "post-download config edit during slow check aborts before swap",
			mutate: func(t *testing.T) {
				writeTemplateGeodata(t, `{"assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"}]}`)
			},
			wantErr: "panel configuration changed during validation",
		},
		{
			name: "post-download revocation during slow check aborts before swap",
			mutate: func(t *testing.T) {
				xrayState.noteLocalRevocation()
			},
			wantErr: "panel configuration changed during validation",
		},
		{
			name: "post-download manual stop during slow check aborts without restarting core",
			mutate: func(t *testing.T) {
				if err := (&XrayService{}).StopXray(); err != nil {
					t.Fatalf("StopXray: %v", err)
				}
			},
			wantErr:       "panel core state changed during validation",
			expectStopped: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modern := fakeLegacyGeodataCore("26.12.22", false, false)
			binFolder, binary, running := setupUpdateEnv(t, modern)

			barrierDir := t.TempDir()
			entered := filepath.Join(barrierDir, "entered")
			proceed := filepath.Join(barrierDir, "proceed")
			runCmd := "exec sleep 60"
			if bin, err := testxray.FakeCoreBinary(); err == nil && bin != "" {
				runCmd = fmt.Sprintf("exec %q -c \"$2\"", bin)
			}
			slowLegacyCore := fmt.Sprintf("#!/bin/sh\n"+
				"case \"$*\" in\n"+
				"-version) echo 'Xray 26.10.21 (fake)' ;;\n"+
				"'run -test -c '*) touch %q; while [ ! -f %q ]; do sleep 0.01; done; "+
				"if grep -q 'geoip_IR.dat' \"$4\" && [ ! -f \"$(dirname \"$0\")/geoip_IR.dat\" ]; then exit 23; fi; exit 0 ;;\n"+
				"'-c '*) %s ;;\n"+
				"*) exit 99 ;;\n"+
				"esac\n", entered, proceed, runCmd)

			dlStarted := make(chan struct{})
			releaseDL := make(chan struct{})
			closeDL := sync.OnceFunc(func() { close(releaseDL) })
			t.Cleanup(closeDL)
			var ruHits atomic.Int32

			const body = "iran ranges"
			sum := sha256.Sum256([]byte(body))
			mux := http.NewServeMux()
			mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-dlStarted:
				default:
					close(dlStarted)
				}
				<-releaseDL
				_, _ = w.Write([]byte(body))
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
			})
			mux.HandleFunc("/ru/", func(w http.ResponseWriter, r *http.Request) {
				ruHits.Add(1)
				http.Error(w, "unexpected secondary download", http.StatusInternalServerError)
			})
			geoSrv := httptest.NewServer(mux)
			t.Cleanup(geoSrv.Close)
			origAllowlist := geofileAllowlist
			geofileAllowlist = map[string]geofileEntry{
				"geoip_IR.dat": {geoSrv.URL + "/ir", "geoip.dat", "geoip_IR.dat"},
				"geoip_RU.dat": {geoSrv.URL + "/ru", "geoip.dat", "geoip_RU.dat"},
			}
			t.Cleanup(func() { geofileAllowlist = origAllowlist })

			xrayReleaseServer(t, "v26.10.21", xrayReleaseZip(t, slowLegacyCore))
			done := make(chan error, 1)
			go func() { done <- (&ServerService{}).UpdateXray("v26.10.21") }()

			<-dlStarted
			closeDL()
			waitForFileBarrier(t, entered, 5*time.Second)

			tc.mutate(t)
			if err := os.WriteFile(proceed, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}

			err := <-done
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UpdateXray err = %v, want %q", err, tc.wantErr)
			}
			if ruHits.Load() != 0 {
				t.Fatalf("unexpected secondary geofile downloads = %d, want 0", ruHits.Load())
			}
			if got, err := os.ReadFile(binary); err != nil || string(got) != modern {
				t.Fatal("target binary was replaced after post-download validation state change")
			}
			if tc.expectStopped {
				if !isManuallyStopped.Load() || (XrayProcess() != nil && XrayProcess().IsRunning()) {
					t.Fatal("manually stopped core was unexpectedly restarted")
				}
			} else if XrayProcess() != running || !running.IsRunning() {
				t.Fatal("running modern core PID changed or stopped")
			}
			assertNoTempLeftovers(t, binFolder)
		})
	}
}

func TestUpdateXrayPreSwapBudgetAndCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}

	setupEnv := func(t *testing.T, currentScript string) (string, string, *xray.Process) {
		t.Helper()
		dbDir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dbDir)
		dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
		resetXrayAdmissionGlobals(t)
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		t.Cleanup(xrayGeofileFetches.running.Wait)

		binary := filepath.Join(binFolder, xray.GetBinaryName())
		if err := os.WriteFile(binary, []byte(currentScript), 0o755); err != nil {
			t.Fatal(err)
		}
		useFreeXrayAPIPort(t)
		writeTemplateGeodata(t, "")
		return binFolder, binary, startFakeCore(t)
	}

	assertUnchanged := func(t *testing.T, binFolder, binary, wantScript string, running *xray.Process) {
		t.Helper()
		if got, err := os.ReadFile(binary); err != nil || string(got) != wantScript {
			t.Fatal("target binary changed after aborted update")
		}
		if XrayProcess() != running || !running.IsRunning() {
			t.Fatal("running core was disrupted by aborted update")
		}
		if leftovers, err := filepath.Glob(filepath.Join(binFolder, ".*")); err != nil || len(leftovers) > 0 {
			t.Fatalf("temp files left in bin folder: %v (err %v)", leftovers, err)
		}
	}

	// Stalled release list, archive download, and checksum sidecar must abort on cancel.
	for _, stage := range []string{"releases", "archive", "checksum"} {
		t.Run("cancel during "+stage, func(t *testing.T) {
			modern := fakeLegacyGeodataCore("26.12.22", false, false)
			binFolder, binary, running := setupEnv(t, modern)
			asset := xrayReleaseZip(t, fakeLegacyGeodataCore("26.12.23", false, false))
			sum := sha256.Sum256(asset)

			entered := make(chan struct{})
			markEntered := sync.OnceFunc(func() { close(entered) })
			mux := http.NewServeMux()
			mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
				if stage == "releases" {
					markEntered()
					<-r.Context().Done()
					return
				}
				fmt.Fprintf(w, `[{"tag_name":"v26.12.23"}]`)
			})
			mux.HandleFunc("/download/v26.12.23/", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, ".zip.dgst"):
					if stage == "checksum" {
						markEntered()
						<-r.Context().Done()
						return
					}
					fmt.Fprintf(w, "SHA2-256= %s\n", hex.EncodeToString(sum[:]))
				case strings.HasSuffix(r.URL.Path, ".zip"):
					if stage == "archive" {
						markEntered()
						<-r.Context().Done()
						return
					}
					_, _ = w.Write(asset)
				default:
					http.NotFound(w, r)
				}
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			prevRel, prevDL := xrayReleasesURL, xrayDownloadURL
			xrayReleasesURL, xrayDownloadURL = srv.URL+"/releases", srv.URL+"/download"
			t.Cleanup(func() { xrayReleasesURL, xrayDownloadURL = prevRel, prevDL })

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- (&ServerService{}).UpdateXrayContext(ctx, "v26.12.23") }()

			<-entered
			cancel()
			err := <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("UpdateXrayContext(%s) err = %v, want context.Canceled", stage, err)
			}
			assertUnchanged(t, binFolder, binary, modern, running)
		})
	}

	t.Run("cancel during staged config check", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		binFolder, binary, running := setupEnv(t, modern)

		barrierDir := t.TempDir()
		entered := filepath.Join(barrierDir, "entered")
		slowCore := fmt.Sprintf("#!/bin/sh\n"+
			"case \"$*\" in\n"+
			"-version) echo 'Xray 26.12.23 (fake)' ;;\n"+
			"'run -test -c '*) touch %q; exec sleep 10 ;;\n"+
			"*) exit 99 ;;\n"+
			"esac\n", entered)
		xrayReleaseServer(t, "v26.12.23", xrayReleaseZip(t, slowCore))

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- (&ServerService{}).UpdateXrayContext(ctx, "v26.12.23") }()

		waitForFileBarrier(t, entered, 5*time.Second)
		cancel()
		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("UpdateXrayContext(check) err = %v, want context.Canceled", err)
		}
		assertUnchanged(t, binFolder, binary, modern, running)
	})

	t.Run("cumulative pre-swap budget exhausted across phases", func(t *testing.T) {
		modern := fakeLegacyGeodataCore("26.12.22", false, false)
		binFolder, binary, running := setupEnv(t, modern)
		asset := xrayReleaseZip(t, fakeLegacyGeodataCore("26.12.23", false, false))
		sum := sha256.Sum256(asset)

		prevBudget := xrayUpdatePreSwapTimeout
		xrayUpdatePreSwapTimeout = 180 * time.Millisecond
		t.Cleanup(func() { xrayUpdatePreSwapTimeout = prevBudget })

		delay := func(r *http.Request) bool {
			select {
			case <-time.After(90 * time.Millisecond):
				return true
			case <-r.Context().Done():
				return false
			}
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/releases", func(w http.ResponseWriter, r *http.Request) {
			if !delay(r) {
				return
			}
			fmt.Fprintf(w, `[{"tag_name":"v26.12.23"}]`)
		})
		mux.HandleFunc("/download/v26.12.23/", func(w http.ResponseWriter, r *http.Request) {
			if !delay(r) {
				return
			}
			switch {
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
		prevRel, prevDL := xrayReleasesURL, xrayDownloadURL
		xrayReleasesURL, xrayDownloadURL = srv.URL+"/releases", srv.URL+"/download"
		t.Cleanup(func() { xrayReleasesURL, xrayDownloadURL = prevRel, prevDL })

		err := (&ServerService{}).UpdateXrayContext(context.Background(), "v26.12.23")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cumulative budget err = %v, want context.DeadlineExceeded", err)
		}
		assertUnchanged(t, binFolder, binary, modern, running)
	})
}

func TestPrepareAndCheckStagedXrayGuards(t *testing.T) {
	setupGuardEnv := func(t *testing.T, probeVer string) (string, string) {
		t.Helper()
		dbDir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dbDir)
		dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
		resetXrayAdmissionGlobals(t)
		binFolder := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binFolder)
		unsetXrayAssetLocation(t)
		clear(xrayGeofileFetches.failures)
		t.Cleanup(func() { clear(xrayGeofileFetches.failures) })
		t.Cleanup(xrayGeofileFetches.running.Wait)

		target := filepath.Join(binFolder, xray.GetBinaryName())
		staged := filepath.Join(binFolder, ".staged-xray")
		if err := os.WriteFile(target, []byte("target-v1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staged, []byte("staged-v1"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeTemplateGeodata(t, unscheduledGeoipIR)
		withProbeXrayVersionStub(t, func(_ context.Context, path string) (string, xray.ExecutableSnapshot, error) {
			snap, err := xray.SnapshotExecutable(path)
			return probeVer, snap, err
		})
		return staged, target
	}

	t.Run("download timeout aborts cleanly", func(t *testing.T) {
		staged, target := setupGuardEnv(t, "26.10.21")
		release := serveGeoipIR(t, fakeUpstream{assets: map[string]string{"geoip.dat": "slow"}, held: true})
		t.Cleanup(release)
		prevTimeout := stagedGeofileDownloadTimeout
		stagedGeofileDownloadTimeout = 30 * time.Millisecond
		t.Cleanup(func() { stagedGeofileDownloadTimeout = prevTimeout })

		err := (&ServerService{}).prepareAndCheckStagedXray(context.Background(), "v26.10.21", staged, target)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		release()
		xrayGeofileFetches.running.Wait()
	})

	t.Run("canceled request context aborts held download without canceling live waiter", func(t *testing.T) {
		staged, target := setupGuardEnv(t, "26.10.21")
		release := serveGeoipIR(t, fakeUpstream{assets: map[string]string{"geoip.dat": "shared-body"}, held: true})
		t.Cleanup(release)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- (&ServerService{}).prepareAndCheckStagedXray(ctx, "v26.10.21", staged, target)
		}()
		time.Sleep(25 * time.Millisecond)

		liveDone := make(chan error, 1)
		go func() {
			liveDone <- downloadGeofileNamesContext(context.Background(), []string{"geoip_IR.dat"})
		}()
		time.Sleep(20 * time.Millisecond)

		cancel()
		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled caller err = %v, want context.Canceled", err)
		}
		release()
		if liveErr := <-liveDone; liveErr != nil {
			t.Fatalf("live consumer failed after sibling cancellation: %v", liveErr)
		}
		if got, err := os.ReadFile(filepath.Join(filepath.Dir(target), "geoip_IR.dat")); err != nil || string(got) != "shared-body" {
			t.Fatalf("geoip_IR.dat = %q, %v", got, err)
		}
		xrayGeofileFetches.running.Wait()
	})

	t.Run("unrelated config edit does not invalidate swap authority", func(t *testing.T) {
		setupGuardEnv(t, "26.12.22")
		before := captureStagedXrayAuthority()
		xrayState.noteConfigChange()
		if !before.lifecycleUnchanged(captureStagedXrayAuthority()) {
			t.Fatal("configEpoch edit invalidated lifecycle swap authority")
		}
		xrayState.requestStop()
		if before.lifecycleUnchanged(captureStagedXrayAuthority()) {
			t.Fatal("stop request failed to invalidate lifecycle swap authority")
		}
	})

	for _, tc := range []struct {
		name    string
		mutate  func(t *testing.T, staged, target string)
		wantErr string
	}{
		{
			name: "newly referenced missing geofile aborts without looping",
			mutate: func(t *testing.T, _, _ string) {
				writeTemplateGeodata(t, `{"assets":[{"file":"geoip_IR.dat"},{"file":"geoip_RU.dat"}]}`)
			},
			wantErr: "requires newly referenced geo database geoip_RU.dat",
		},
		{
			name: "revocation during held download aborts before check",
			mutate: func(t *testing.T, _, _ string) {
				xrayState.noteLocalRevocation()
			},
			wantErr: "panel state changed during geo database download",
		},
		{
			name: "staged binary replaced during held download aborts before check",
			mutate: func(t *testing.T, staged, _ string) {
				if err := os.WriteFile(staged, []byte("staged-v2-tampered"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "binary state changed before validation",
		},
		{
			name: "target binary replaced during held download aborts before check",
			mutate: func(t *testing.T, _, target string) {
				if err := os.WriteFile(target, []byte("target-v2-concurrent"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "binary state changed before validation",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staged, target := setupGuardEnv(t, "26.10.21")
			dlStarted := make(chan struct{})
			release := make(chan struct{})
			closeRelease := sync.OnceFunc(func() { close(release) })
			t.Cleanup(closeRelease)

			const body = "iran ranges"
			sum := sha256.Sum256([]byte(body))
			mux := http.NewServeMux()
			mux.HandleFunc("/ir/releases/latest/download/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/ir/releases/download/v1/geoip.dat", http.StatusFound)
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat", func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-dlStarted:
				default:
					close(dlStarted)
				}
				<-release
				_, _ = w.Write([]byte(body))
			})
			mux.HandleFunc("/ir/releases/download/v1/geoip.dat.sha256sum", func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, "%s  geoip.dat\n", hex.EncodeToString(sum[:]))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			origAllowlist := geofileAllowlist
			geofileAllowlist = map[string]geofileEntry{
				"geoip_IR.dat": {srv.URL + "/ir", "geoip.dat", "geoip_IR.dat"},
				"geoip_RU.dat": {srv.URL + "/ru", "geoip.dat", "geoip_RU.dat"},
			}
			t.Cleanup(func() { geofileAllowlist = origAllowlist })

			done := make(chan error, 1)
			go func() {
				done <- (&ServerService{}).prepareAndCheckStagedXray(context.Background(), "v26.10.21", staged, target)
			}()

			<-dlStarted
			tc.mutate(t, staged, target)
			closeRelease()

			err := <-done
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("prepareAndCheckStagedXray err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}
