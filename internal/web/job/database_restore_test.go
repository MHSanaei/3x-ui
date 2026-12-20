package job

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestDatabaseRestoreDrainsAnInFlightNodePoll(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("the stub xray binary is a shell script")
	}
	cleanup, err := testpg.IsolatePackage("restore_job")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	xuilogger.InitLogger(logging.ERROR)
	uploadPath := filepath.Join(t.TempDir(), "upload.db")
	backend := os.Getenv("XUI_DB_TYPE")
	t.Setenv("XUI_DB_TYPE", "sqlite")
	if err := database.InitDB(uploadPath); err != nil {
		t.Fatal(err)
	}
	// Isolate both API and inbound ports so parallel test packages cannot collide on 62789 or 21023.
	apiPort := freeJobLoopbackPort(t)
	inboundPort := freeJobLoopbackPort(t)
	// A fresh database has no template row to UPDATE, so the isolated template is created.
	tpl, err := (&service.SettingService{}).GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	isolated := &model.Setting{Key: "xrayTemplateConfig", Value: strings.Replace(tpl, "62789", strconv.Itoa(apiPort), 1)}
	if err := database.GetDB().Create(isolated).Error; err != nil {
		t.Fatal(err)
	}
	service.InvalidateSettingKey("xrayTemplateConfig")
	restored := &model.Inbound{Tag: "restored", Port: inboundPort, Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp"}`, Sniffing: "{}"}
	if err := database.GetDB().Create(restored).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XUI_DB_TYPE", backend)
	target := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", target)
	livePath := filepath.Join(t.TempDir(), "actual.db")
	configuredPath := filepath.Join(target, "x-ui.db")
	dbtest.InitDB(t, livePath)
	if backend != database.DialectPostgres {
		if err := os.Symlink(livePath, configuredPath); err != nil {
			t.Fatal(err)
		}
	}
	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	restoreCore := service.SetXrayProcessForTest(nil)
	t.Cleanup(func() {
		if process := service.XrayProcess(); process != nil {
			_ = process.Stop()
		}
		restoreCore()
	})
	if err := os.WriteFile(filepath.Join(binDir, xray.GetBinaryName()), []byte(testxray.CoreScript("0.0.0", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)

	fetched, unblock := make(chan struct{}), make(chan struct{})
	releasePoll := sync.OnceFunc(func() { close(unblock) })
	markFetched := sync.OnceFunc(func() { close(fetched) })
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbounds/list") {
			markFetched()
			<-unblock
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(node.Close)
	t.Cleanup(releasePoll)
	u, err := url.Parse(node.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.Node{
		Name: "polling-node", Scheme: u.Scheme, Address: u.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture",
		Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "verify",
	}).Error; err != nil {
		t.Fatal(err)
	}

	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		NewNodeTrafficSyncJob().Run()
	}()
	t.Cleanup(func() {
		releasePoll()
		<-pollDone
	})
	wait := time.NewTimer(10 * time.Second)
	defer wait.Stop()
	select {
	case <-fetched:
	case <-wait.C:
		t.Fatal("node request did not reach the fixture")
	}
	upload, err := os.Open(uploadPath)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Close()
	generation := database.ConnectionGeneration()
	restoreDone := make(chan error, 1)
	go func() { restoreDone <- (&service.ServerService{}).ImportDB(upload, false) }()

	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
checkPause:
	for {
		select {
		case err := <-restoreDone:
			t.Fatalf("restore returned while a node poll was still running: %v", err)
		case <-wait.C:
			t.Fatal("restore never paused new node work")
		case <-tick.C:
			end, ok := service.BeginDatabaseWork()
			if !ok {
				break checkPause
			}
			end()
		}
	}
	// Give a broken restore time to reach the swap while the node reply is held.
	hold := time.NewTimer(500 * time.Millisecond)
	defer hold.Stop()
holding:
	for {
		select {
		case err := <-restoreDone:
			t.Fatalf("restore finished before the node poll drained: %v", err)
		case <-tick.C:
			if got := database.ConnectionGeneration(); got != generation {
				t.Fatalf("database reopened before the in-flight node poll finished: generation %d, want %d", got, generation)
			}
		case <-hold.C:
			break holding
		}
	}
	releasePoll()
	select {
	case err := <-restoreDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("restore did not finish after the node poll drained")
	}
	var row model.Inbound
	if err := database.GetDB().Where("tag = ?", "restored").First(&row).Error; err != nil || row.Port != restored.Port {
		t.Fatalf("restored inbound = %+v, error = %v", row, err)
	}
	if backend != database.DialectPostgres {
		if got, err := os.Readlink(configuredPath); err != nil || got != livePath {
			t.Fatalf("configured database symlink after restore = %q, error = %v", got, err)
		}
	}
	end, ok := service.BeginDatabaseWork()
	if !ok {
		t.Fatal("database work did not resume after a successful restore")
	}
	end()
}
