package web

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	stats "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testport"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/job"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type shutdownTrafficStats struct {
	stats.UnimplementedStatsServiceServer
	counter atomic.Int64
}

func (s *shutdownTrafficStats) GetUsersStats(context.Context, *stats.GetUsersStatsRequest) (*stats.GetUsersStatsResponse, error) {
	return &stats.GetUsersStatsResponse{}, nil
}

func (s *shutdownTrafficStats) QueryStats(_ context.Context, req *stats.QueryStatsRequest) (*stats.QueryStatsResponse, error) {
	keys := map[string]string{"inbound>>>": "shutdown-in", "outbound>>>": "shutdown-out", "user>>>": "shutdown@example"}
	value := s.counter.Load()
	name := req.Pattern + keys[req.Pattern] + ">>>traffic>>>"
	return &stats.QueryStatsResponse{Stat: []*stats.Stat{
		{Name: name + "uplink", Value: value},
		{Name: name + "downlink", Value: 2 * value},
	}}, nil
}

func startShutdownCoreFixture(t *testing.T, backendPort int) *xray.Process {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", net.JoinHostPort("127.0.0.1", strconv.Itoa(backendPort)))
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	apiPort := testport.TCP(t)
	cfg := &xray.Config{
		InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: apiPort, Protocol: "dokodemo-door"}},
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}
	core := xray.NewTestProcess(cfg, filepath.Join(dir, "core.json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	restore := service.SetXrayProcessForTest(core)
	t.Cleanup(restore)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sockets, err := xray.ProcessListeningSockets(core.PID()); err == nil {
			for _, s := range sockets {
				if s.Listening && int(s.LocalPort) == apiPort {
					return core
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fake core did not bind API port %d", apiPort)
	return nil
}

func TestGracefulShutdownPersistsFinalXrayTraffic(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	inbound := model.Inbound{Tag: "shutdown-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := xray.ClientTraffic{Email: "shutdown@example", InboundId: inbound.Id, Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	grpcServer := grpc.NewServer()
	fake := new(shutdownTrafficStats)
	stats.RegisterStatsServiceServer(grpcServer, fake)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)
	core := startShutdownCoreFixture(t, lis.Addr().(*net.TCPAddr).Port)

	previousJob := xrayTrafficJob
	trafficJob := job.NewXrayTrafficJob()
	xrayTrafficJob = trafficJob
	service.SetOutgoingTrafficCollector(trafficJob.CollectOutgoingCore)
	t.Cleanup(func() {
		xrayTrafficJob = previousJob
		service.SetOutgoingTrafficCollector(previousJob.CollectOutgoingCore)
	})

	assertTotals := func(want int64) {
		t.Helper()
		var got xray.ClientTraffic
		if err := db.First(&got, client.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.Up != want || got.Down != 2*want {
			t.Fatalf("client traffic up/down = %d/%d, want %d/%d", got.Up, got.Down, want, 2*want)
		}
	}

	fake.counter.Store(50)
	trafficJob.Run()
	assertTotals(50)

	fake.counter.Store(130)
	if err := NewServer(nil).Stop(); err != nil {
		t.Fatalf("graceful server shutdown: %v", err)
	}
	assertTotals(130)
	if core.IsRunning() {
		t.Fatal("core is still running after server shutdown")
	}
}
