package job

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The heartbeat persists the held-back cause a node reports in its status,
// through the production GetStatus encoding and the production probe decode.
func TestNodeHeartbeatPersistsHeldBackXrayError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "heartbeat-xray-error.db"))
	db := database.GetDB()

	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.11.9", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	process := xray.NewTestProcess(&xray.Config{}, filepath.Join(t.TempDir(), "config.json"))
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = process.Stop() })
	t.Cleanup(service.SetXrayProcessForTest(process))

	const tuicCause = "Xray started, but a TUIC relay is not ready"
	restoreTuic := service.SetHeldBackTuicCauseForTest(tuicCause)
	t.Cleanup(restoreTuic)

	var legacy atomic.Bool
	statusSvc := &service.ServerService{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/server/status") {
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if legacy.Load() {
			_, _ = w.Write([]byte(`{"success":true,"msg":"","obj":{"xray":{"state":"running","version":"26.11.9"}}}`))
			return
		}
		status := statusSvc.GetStatus(nil)
		if err := json.NewEncoder(w).Encode(entity.Msg{Success: true, Obj: status}); err != nil {
			t.Errorf("encode status: %v", err)
		}
	}))
	t.Cleanup(peer.Close)
	address, err := url.Parse(peer.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := &model.Node{Enable: true, Status: "online", Guid: "peer", Scheme: "http", Address: address.Hostname(), Port: port, BasePath: "/", ApiToken: "test", AllowPrivateAddress: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	sampled := node

	heartbeat := NewNodeHeartbeatJob()
	t.Cleanup(heartbeat.Close)
	beat := func(want string) {
		t.Helper()
		patch := heartbeat.probe(t.Context(), sampled, database.ConnectionGeneration(), nil)
		if patch.Status != "online" {
			t.Fatalf("heartbeat probe offline: %+v", patch)
		}
		var row model.Node
		if err := db.Take(&row, sampled.Id).Error; err != nil {
			t.Fatal(err)
		}
		if row.XrayError != want {
			t.Fatalf("persisted xray_error = %q, want %q", row.XrayError, want)
		}
		sampled = &row
	}

	beat(tuicCause)
	restoreTuic()
	beat("")

	// A legacy payload without errorMsg decodes to an empty report.
	restoreAgain := service.SetHeldBackTuicCauseForTest(tuicCause)
	legacy.Store(true)
	beat("")
	restoreAgain()
}
