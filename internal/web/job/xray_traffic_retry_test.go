package job

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	stats "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/testport"
	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type trafficRetryStats struct {
	stats.UnimplementedStatsServiceServer
	counter       atomic.Int64
	queryCalls    atomic.Int64
	mu            sync.Mutex
	extraClients  []string
	idleClients   []string
	failPattern   map[string]error
	onlineUsers   []*stats.UserStat
	onlineErr     error
	onOnlineQuery func()
}

func (s *trafficRetryStats) GetUsersStats(_ context.Context, _ *stats.GetUsersStatsRequest) (*stats.GetUsersStatsResponse, error) {
	s.mu.Lock()
	cb := s.onOnlineQuery
	err := s.onlineErr
	users := slices.Clone(s.onlineUsers)
	s.mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return nil, err
	}
	return &stats.GetUsersStatsResponse{Users: users}, nil
}

func (s *trafficRetryStats) QueryStats(_ context.Context, req *stats.QueryStatsRequest) (*stats.QueryStatsResponse, error) {
	if req.Pattern == "user>>>" {
		s.queryCalls.Add(1)
	}
	s.mu.Lock()
	failErr := s.failPattern[req.Pattern]
	s.mu.Unlock()
	if failErr != nil {
		return nil, failErr
	}
	keys := map[string]string{"inbound>>>": "retry-in", "outbound>>>": "retry-out", "user>>>": "retry@example"}
	value := s.counter.Load()
	name := req.Pattern + keys[req.Pattern] + ">>>traffic>>>"
	resp := []*stats.Stat{
		{Name: name + "uplink", Value: value},
		{Name: name + "downlink", Value: 2 * value},
	}
	if req.Pattern == "user>>>" {
		s.mu.Lock()
		extra := slices.Clone(s.extraClients)
		idle := slices.Clone(s.idleClients)
		s.mu.Unlock()
		for _, email := range extra {
			prefix := "user>>>" + email + ">>>traffic>>>"
			resp = append(resp,
				&stats.Stat{Name: prefix + "uplink", Value: value},
				&stats.Stat{Name: prefix + "downlink", Value: 2 * value},
			)
		}
		for _, email := range idle {
			prefix := "user>>>" + email + ">>>traffic>>>"
			resp = append(resp,
				&stats.Stat{Name: prefix + "uplink", Value: 0},
				&stats.Stat{Name: prefix + "downlink", Value: 0},
			)
		}
	}
	return &stats.QueryStatsResponse{Stat: resp}, nil
}

func startTrafficRetryStats(t *testing.T) (*trafficRetryStats, *grpc.Server, int) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	fake := new(trafficRetryStats)
	stats.RegisterStatsServiceServer(server, fake)
	go func() { _ = server.Serve(lis) }()
	t.Cleanup(server.Stop)
	return fake, server, lis.Addr().(*net.TCPAddr).Port
}

func TestXrayTrafficPollRetriesRolledBackSample(t *testing.T) {
	testXrayTrafficPollRetriesRolledBackSample(t)
}

func TestFlushDrainedTCPInboundKeepsPendingUsageWithoutClaimingDrain(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "drain.db"))
	db := database.GetDB()
	client := xray.ClientTraffic{Email: "drain@example.test", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	source := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 3, InboundID: 17,
		Role: inboundmove.Source, Resource: "tag:move-source", SnapshotDigest: strings.Repeat("a", 64),
	}
	if _, err := inboundmove.ReserveParticipant(t.Context(), db, source); err != nil {
		t.Fatal(err)
	}
	job := NewXrayTrafficJob()
	job.pending = &xrayTrafficSample{
		generation: database.ConnectionGeneration(),
		id:         "before-source-drain", clients: []*xray.ClientTraffic{{Email: client.Email, Up: 25, Down: 50}},
	}
	if err := db.Migrator().DropTable(&model.XrayTrafficReceipt{}); err != nil {
		t.Fatal(err)
	}
	if id, err := job.FlushDrainedTCPInbound(t.Context(), source, nil, "move-source", 8443, nil); id != "" ||
		err == nil || !strings.Contains(err.Error(), "xray_traffic_receipts") {
		t.Fatalf("failed pending sample = %q, %v, want receipt write failure", id, err)
	}
	if job.pending == nil || job.pending.id != "before-source-drain" {
		t.Fatal("failed commit lost the pending sample")
	}
	if err := db.AutoMigrate(&model.XrayTrafficReceipt{}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		id, err := job.FlushDrainedTCPInbound(t.Context(), source, nil, "move-source", 8443, nil)
		if id != "" || err == nil || err.Error() != "the expected Xray process has no current accounting baseline" {
			t.Fatalf("flush without an attributable core = %q, %v", id, err)
		}
	}
	var receipt model.XrayTrafficReceipt
	if err := db.First(&receipt, 1).Error; err != nil || receipt.BatchID != "before-source-drain" {
		t.Fatalf("pending sample receipt = %+v, %v", receipt, err)
	}
	if err := db.First(&client, client.Id).Error; err != nil || client.Up != 25 || client.Down != 50 {
		t.Fatalf("retried client counters = %d/%d, %v, want 25/50", client.Up, client.Down, err)
	}
}

type trafficRetryWebServer struct {
	global.WebServer
	hub *websocket.Hub
}

func (s trafficRetryWebServer) GetWSHub() any { return s.hub }

func TestXrayTrafficRunFinishesCommittedSampleWhileStopped(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	client := xray.ClientTraffic{Email: "offline@example.test", Enable: true, Total: 10}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}

	type informPayload struct {
		Clients []*xray.ClientTraffic `json:"clientTraffics"`
	}
	informs := make(chan informPayload, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload informPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		informs <- payload
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	oldClient := externalInformClient
	externalInformClient = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}}
	t.Cleanup(func() { externalInformClient = oldClient })

	hub := websocket.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	oldServer := global.GetWebServer()
	global.SetWebServer(trafficRetryWebServer{hub: hub})
	t.Cleanup(func() { global.SetWebServer(oldServer) })
	listener := websocket.NewClient("offline-retry")
	hub.Register(listener)
	deadline := time.Now().Add(time.Second)
	for hub.GetClientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.GetClientCount() != 1 {
		t.Fatal("WebSocket client did not register")
	}

	job := NewXrayTrafficJob()
	if err := job.settingService.SetExternalTrafficInformEnable(true); err != nil {
		t.Fatal(err)
	}
	if err := job.settingService.SetExternalTrafficInformURI("http://192.0.2.1/traffic"); err != nil {
		t.Fatal(err)
	}
	if err := job.settingService.SetRestartXrayOnClientDisable(true); err != nil {
		t.Fatal(err)
	}
	if job.xrayService.IsXrayRunning() {
		t.Fatal("test requires a stopped Xray")
	}
	wasRestartPending := job.xrayService.IsNeedRestartAndSetFalse()
	t.Cleanup(func() {
		job.xrayService.IsNeedRestartAndSetFalse()
		if wasRestartPending {
			job.xrayService.SetToNeedRestart()
		}
	})
	job.pending = &xrayTrafficSample{generation: database.ConnectionGeneration(), id: "offline-sample", clients: []*xray.ClientTraffic{{Email: client.Email, Up: 10}}}

	job.Run()
	job.Run()
	if err := db.First(&client, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	if client.Up != 10 || client.Enable {
		t.Errorf("stored client has up=%d enabled=%t, want up=10 enabled=false", client.Up, client.Enable)
	}
	if job.xrayService.IsNeedRestartAndSetFalse() {
		t.Error("disabling an unattached client with Xray stopped queued an unnecessary restart")
	}
	// The report leaves the accounting tick on its own goroutine, and the idle second run adds none.
	select {
	case report := <-informs:
		if len(report.Clients) != 1 || report.Clients[0].Email != client.Email || report.Clients[0].Up != 10 {
			t.Errorf("external report did not include the committed delta: %+v", report)
		}
	case <-time.After(2 * time.Second):
		t.Error("the committed delta was never reported")
	}
	if len(informs) != 0 {
		t.Errorf("sent %d extra external reports, want exactly 1", len(informs))
	}
	select {
	case data := <-listener.Send:
		var message struct {
			Type    websocket.MessageType `json:"type"`
			Payload map[string]string     `json:"payload"`
		}
		if err := json.Unmarshal(data, &message); err != nil || message.Type != websocket.MessageTypeInvalidate || message.Payload["type"] != string(websocket.MessageTypeInbounds) {
			t.Errorf("expected inbounds invalidation, got %s", data)
		}
	case <-time.After(time.Second):
		t.Error("committed disablement did not invalidate inbounds")
	}
}

func TestXrayTrafficPollRetriesRolledBackSamplePostgres(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != "postgres" || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires a disposable PostgreSQL database")
	}
	cleanup, err := testpg.IsolatePackage("xray_traffic_retry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	testXrayTrafficPollRetriesRolledBackSample(t)
}

func testXrayTrafficPollRetriesRolledBackSample(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	ct := xray.ClientTraffic{Email: "retry@example", InboundId: ib.Id, Enable: true}
	if err := db.Create(&ct).Error; err != nil {
		t.Fatal(err)
	}

	fake, server, port := startTrafficRetryStats(t)
	api := new(xray.XrayAPI)
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)
	job := NewXrayTrafficJob()
	poll := func(counter int64) bool {
		fake.counter.Store(counter)
		sample, _, _, _ := job.pollTraffic(func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
			traffics, clients, cov, err := api.GetTrafficWithCoverage()
			return traffics, clients, nil, cov, err
		}, nil)
		return sample != nil
	}

	assertTotals := func(t *testing.T, up int64) {
		t.Helper()
		var inbound model.Inbound
		var client xray.ClientTraffic
		var outbound model.OutboundTraffics
		if err := db.First(&inbound, ib.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.First(&client, ct.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Where("tag = ?", "retry-out").Find(&outbound).Error; err != nil {
			t.Fatal(err)
		}
		got := [6]int64{inbound.Up, inbound.Down, client.Up, client.Down, outbound.Up, outbound.Down}
		if want := [6]int64{up, 2 * up, up, 2 * up, up, 2 * up}; got != want {
			t.Errorf("inbound/client/outbound counters = %v, want %v", got, want)
		}
	}

	poll(200)
	assertTotals(t, 0)
	const fail = "test:rollback_xray_sample"
	blocked := false
	callback := db.Callback().Raw()
	if err := callback.Before("gorm:raw").Register(fail, func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
			blocked = true
			_ = tx.AddError(errors.New("injected client traffic write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	poll(300)
	if !blocked {
		t.Fatal("failure injection did not reach the traffic write")
	}
	assertTotals(t, 0)
	if err := callback.Remove(fail); err != nil {
		t.Fatal(err)
	}

	// The core can be down while the writer recovers. Retry without a stats connection.
	api.Close()
	if !poll(300) {
		t.Fatal("pending sample did not commit while the collector was unavailable")
	}
	assertTotals(t, 100)
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	poll(300)
	assertTotals(t, 100)
	api.Close()
	server.Stop()
	fake, _, port = startTrafficRetryStats(t)
	if err := api.Init(port); err != nil {
		t.Fatal(err)
	}
	poll(30)
	assertTotals(t, 130)
	poll(40)
	assertTotals(t, 140)

	for i, mode := range []string{"error", "panic"} {
		t.Run("post-commit "+mode, func(t *testing.T) {
			const name = "test:fail_xray_lifecycle"
			reached := false
			query := db.Callback().Query()
			if err := query.After("gorm:query").Register(name, func(tx *gorm.DB) {
				if strings.Contains(tx.Statement.SQL.String(), "reset_max <= 0 or reset_count < reset_max") {
					reached = true
					if mode == "panic" {
						panic("injected traffic maintenance panic")
					}
					_ = tx.AddError(errors.New("injected traffic maintenance error"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			counter := 50 + int64(i)*10
			ok := poll(counter)
			if err := query.Remove(name); err != nil {
				t.Fatal(err)
			}
			if !reached || !ok {
				t.Fatal("accounting should be acknowledged despite a failure in later maintenance")
			}
			assertTotals(t, 100+counter)
			poll(counter)
			assertTotals(t, 100+counter)
		})
	}
}

func TestXrayTrafficRetryDoesNotPublishOnlineStateAcrossCoreReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	cleanup, err := testpg.IsolatePackage("online_retry")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	inbound := model.Inbound{Tag: "old-core", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	stub := testxray.CoreScript("0.0.0", true)
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	startCore := func(name string) *xray.Process {
		t.Helper()
		core := xray.NewTestProcess(&xray.Config{}, filepath.Join(dir, name+".json"))
		if err := core.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = core.Stop() })
		t.Cleanup(service.SetXrayProcessForTest(core))
		return core
	}
	old := startCore("old")

	const failure = "test:fail_pending_commit"
	callback := db.Callback().Update()
	if err := callback.Before("gorm:update").Register(failure, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			_ = tx.AddError(errors.New("injected inbound traffic write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	job := NewXrayTrafficJob()
	sample, _, _, _ := job.pollTraffic(func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
		return []*xray.Traffic{{Tag: inbound.Tag, IsInbound: true, Up: 11}}, nil, old, xray.TrafficCoverage{Users: true, Inbounds: true}, nil
	}, nil)
	if sample != nil || job.pending == nil {
		t.Fatal("the old core's sample was not retained for retry")
	}
	if err := callback.Remove(failure); err != nil {
		t.Fatal(err)
	}

	replacement := startCore("replacement")
	job.Run()
	if job.pending != nil {
		t.Fatal("the old core's sample should still commit its accounting delta")
	}
	if err := db.First(&inbound, inbound.Id).Error; err != nil {
		t.Fatal(err)
	}
	if inbound.Up != 11 {
		t.Fatalf("inbound up=%d, want committed delta 11", inbound.Up)
	}
	for _, core := range []*xray.Process{old, replacement} {
		if emails, tags := core.LocalOnlineSnapshot(time.Now().UnixMilli(), 20_000); emails != nil || tags != nil {
			t.Fatalf("retry published online state across core replacement: %v / %v", emails, tags)
		}
	}
}

func TestXrayTrafficRunPublishesPresenceBeforeBumpClientsLastOnline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	inbound := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"retry@example", "idle-conn@example", "bump-err-conn@example"} {
		ct := xray.ClientTraffic{Email: email, InboundId: inbound.Id, Enable: true}
		if err := db.Create(&ct).Error; err != nil {
			t.Fatal(err)
		}
	}

	fake, _, backendPort := startTrafficRetryStats(t)
	fake.mu.Lock()
	fake.onlineUsers = []*stats.UserStat{{Email: "idle-conn@example"}}
	fake.mu.Unlock()
	core, _ := startTrafficRetryCoreFixture(t, backendPort, "core")

	bumpEntered := make(chan struct{})
	releaseBump := make(chan struct{})
	var once sync.Once
	const cbName = "test:block_bump_last_online"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_traffics" {
			once.Do(func() {
				close(bumpEntered)
				<-releaseBump
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-releaseBump:
		default:
			close(releaseBump)
		}
		_ = db.Callback().Update().Remove(cbName)
	})

	job := NewXrayTrafficJob()
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.Run()
	}()

	select {
	case <-bumpEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("BumpClientsLastOnline did not reach the database update")
	}

	report := core.NodeOnlineReport("own", time.Now(), 20_000)
	own, ok := report.Hosts["own"]
	close(releaseBump)
	<-done
	if !ok {
		t.Fatal("presence was unavailable while BumpClientsLastOnline was blocked")
	}
	if !slices.Contains(own.Emails, "idle-conn@example") {
		t.Fatalf("own.Emails = %v, want idle-conn@example", own.Emails)
	}

	// A BumpClientsLastOnline DB error must not lose newly published tick-2 presence or accounting.
	const errCB = "test:fail_bump_last_online"
	bumpFailed := false
	if err := db.Callback().Update().Before("gorm:update").Register(errCB, func(tx *gorm.DB) {
		if tx.Statement.Table == "client_traffics" {
			bumpFailed = true
			_ = tx.AddError(errors.New("injected bump last_online error"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(errCB) })
	fake.counter.Store(50)
	fake.mu.Lock()
	fake.onlineUsers = []*stats.UserStat{{Email: "bump-err-conn@example"}}
	fake.mu.Unlock()
	job.Run()
	if !bumpFailed {
		t.Fatal("injected BumpClientsLastOnline failure did not trigger")
	}
	afterErr, ok := core.NodeOnlineReport("own", time.Now(), 20_000).Hosts["own"]
	if !ok || !slices.Contains(afterErr.Emails, "bump-err-conn@example") {
		t.Fatalf("bump failure lost newly observed presence: %+v (ok=%t)", afterErr, ok)
	}
	var retryRow, bumpErrRow xray.ClientTraffic
	if err := db.Where("email = ?", "retry@example").First(&retryRow).Error; err != nil || retryRow.Up != 50 {
		t.Fatalf("retry@example up = %d (%v), want committed 50", retryRow.Up, err)
	}
	if err := db.Where("email = ?", "bump-err-conn@example").First(&bumpErrRow).Error; err != nil || bumpErrRow.LastOnline != 0 {
		t.Fatalf("bump-err-conn@example last_online = %d (%v), want 0 after failed bump", bumpErrRow.LastOnline, err)
	}
}

func freeJobLoopbackPort(t *testing.T) int {
	t.Helper()
	return testport.TCP(t)
}

func startTrafficRetryCoreFixture(t *testing.T, backendPort int, name string) (*xray.Process, int) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	t.Setenv("XUI_LOG_FOLDER", dir)
	t.Setenv("TESTXRAY_API_FORWARD_ADDR", net.JoinHostPort("127.0.0.1", strconv.Itoa(backendPort)))
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(testxray.CoreScript("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	apiPort := freeJobLoopbackPort(t)
	cfg := &xray.Config{
		InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: apiPort, Protocol: "dokodemo-door"}},
		OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
	}
	core := xray.NewTestProcess(cfg, filepath.Join(dir, name+".json"))
	if err := core.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Stop() })
	t.Cleanup(service.SetXrayProcessForTest(core))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sockets, err := xray.ProcessListeningSockets(core.PID()); err == nil {
			for _, s := range sockets {
				if s.Listening && int(s.LocalPort) == apiPort {
					return core, apiPort
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("fake core did not bind API port %d", apiPort)
	return core, apiPort
}

func TestXrayTrafficRetryPreservesOriginalSampleAgeAndSeparatesSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	setup := func(t *testing.T) (*gorm.DB, *trafficRetryStats, *xray.Process, *XrayTrafficJob, *time.Time, int) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dir)
		dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
		db := database.GetDB()
		ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		for _, email := range []string{"retry@example", "both@example", "conn@example"} {
			ct := xray.ClientTraffic{Email: email, InboundId: ib.Id, Enable: true}
			if err := db.Create(&ct).Error; err != nil {
				t.Fatal(err)
			}
		}
		fake, _, backendPort := startTrafficRetryStats(t)
		fake.mu.Lock()
		fake.extraClients = []string{"both@example"}
		fake.mu.Unlock()
		core, port := startTrafficRetryCoreFixture(t, backendPort, "core")
		now := time.Now().Truncate(time.Millisecond)
		job := NewXrayTrafficJob()
		job.clockFn = func() time.Time { return now }
		// Establish zero-delta baseline first.
		fake.counter.Store(0)
		job.Run()
		return db, fake, core, job, &now, port
	}

	t.Run("delayed retry at T0+25s does not revive stale traffic while keeping fresh connections", func(t *testing.T) {
		db, fake, core, job, now, _ := setup(t)
		// Advance past prime sample's 20s window before T0 so prime does not interfere.
		*now = now.Add(30 * time.Second)
		t0 := *now

		const failCB = "test:fail_commit_25s"
		if err := db.Callback().Raw().Before("gorm:raw").Register(failCB, func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
				_ = tx.AddError(errors.New("injected rollback"))
			}
		}); err != nil {
			t.Fatal(err)
		}

		fake.counter.Store(100)
		callsBefore := fake.queryCalls.Load()
		job.Run()
		if job.pending == nil || !job.pending.collectedAt.Equal(t0) {
			t.Fatalf("pending sample = %+v, want collectedAt=%v", job.pending, t0)
		}
		receiptID := job.pending.id
		if err := db.Callback().Raw().Remove(failCB); err != nil {
			t.Fatal(err)
		}

		*now = t0.Add(25 * time.Second)
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "both@example"}, {Email: "conn@example"}}
		fake.mu.Unlock()
		job.Run()

		if job.pending != nil {
			t.Fatal("pending sample did not settle on retry")
		}
		if got := fake.queryCalls.Load() - callsBefore; got != 1 {
			t.Fatalf("destructive QueryStats calls = %d, want 1", got)
		}
		var receiptCount int64
		if err := db.Model(&model.XrayTrafficReceipt{}).Where("batch_id = ?", receiptID).Count(&receiptCount).Error; err != nil || receiptCount != 1 {
			t.Fatalf("receipt count = %d (%v), want 1", receiptCount, err)
		}
		var retryRow, connRow xray.ClientTraffic
		if err := db.Where("email = ?", "retry@example").First(&retryRow).Error; err != nil || retryRow.Up != 100 {
			t.Fatalf("retry@example up = %d (%v), want 100", retryRow.Up, err)
		}
		if err := db.Where("email = ?", "conn@example").First(&connRow).Error; err != nil || connRow.LastOnline == 0 {
			t.Fatalf("conn@example last_online = %d (%v), want bumped", connRow.LastOnline, err)
		}
		if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("25s-old traffic certified fresh host: %+v", hosts)
		}
		if emails, tags := core.LocalOnlineSnapshot(now.UnixMilli(), 20_000); emails != nil || tags != nil {
			t.Fatalf("25s-old traffic leaked local snapshot: %v / %v", emails, tags)
		}
		live := core.GetOnlineClientsAt(*now, 20_000)
		slices.Sort(live)
		if want := []string{"both@example", "conn@example"}; !slices.Equal(live, want) {
			t.Fatalf("local positive connections = %v, want %v (must exclude expired retry@example)", live, want)
		}
		if got := job.presenceDiag.counts["source_age_exceeded"]; got != 1 {
			t.Fatalf("source_age_exceeded diagnostic count = %d, want 1", got)
		}
	})

	t.Run("delayed retry at T0+10s preserves original age through master 15s and local 20s expiry", func(t *testing.T) {
		db, fake, core, job, now, _ := setup(t)
		*now = now.Add(30 * time.Second)
		t0 := *now

		const failCB = "test:fail_commit_10s"
		if err := db.Callback().Raw().Before("gorm:raw").Register(failCB, func(tx *gorm.DB) {
			if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
				_ = tx.AddError(errors.New("injected rollback"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		fake.counter.Store(200)
		job.Run()
		if err := db.Callback().Raw().Remove(failCB); err != nil {
			t.Fatal(err)
		}

		*now = t0.Add(10 * time.Second)
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "both@example"}, {Email: "conn@example"}}
		fake.mu.Unlock()
		job.Run()

		own10, ok := core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || own10.AgeMs != 10_000 {
			t.Fatalf("at T0+10s own = %+v (ok=%t), want AgeMs=10000", own10, ok)
		}
		slices.Sort(own10.Emails)
		if want := []string{"both@example", "conn@example", "retry@example"}; !slices.Equal(own10.Emails, want) {
			t.Fatalf("at T0+10s emails = %v, want %v", own10.Emails, want)
		}
		if !slices.Equal(own10.Active, []string{"retry-in"}) {
			t.Fatalf("at T0+10s active = %v, want [retry-in]", own10.Active)
		}

		own15 := core.NodeOnlineReport("own", t0.Add(15*time.Second), 20_000).Hosts["own"]
		if own15.AgeMs != 15_000 {
			t.Fatalf("at T0+15s AgeMs = %d, want 15000 (>= NodeOnlineMaxAge)", own15.AgeMs)
		}
		if hosts := core.NodeOnlineReport("own", t0.Add(20*time.Second), 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("at T0+20s expired coverage still present: %+v", hosts)
		}
		live20 := core.GetOnlineClientsAt(t0.Add(20*time.Second), 20_000)
		slices.Sort(live20)
		if want := []string{"both@example", "conn@example"}; !slices.Equal(live20, want) {
			t.Fatalf("at T0+20s newer duplicate and conn = %v, want %v", live20, want)
		}
		if expired30 := core.GetOnlineClientsAt(t0.Add(30*time.Second), 20_000); expired30 != nil {
			t.Fatalf("at T0+30s connections did not expire: %v", expired30)
		}
	})

	t.Run("failed and unsupported online RPC keep fresh delta fallback without certifying stale traffic", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"transient_error", status.Error(codes.Unavailable, "rpc unavailable")},
			{"unimplemented_legacy", status.Error(codes.Unimplemented, "unknown method GetUsersStats")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, fake, core, job, now, _ := setup(t)
				*now = now.Add(30 * time.Second)
				fake.mu.Lock()
				fake.onlineErr = tc.err
				fake.mu.Unlock()

				t0 := *now
				fake.counter.Store(200)
				job.Run()
				own, ok := core.NodeOnlineReport("own", t0.Add(time.Second), 20_000).Hosts["own"]
				if !ok || own.AgeMs != 1_000 || !slices.Contains(own.Emails, "retry@example") || !slices.Contains(own.Active, "retry-in") {
					t.Fatalf("fresh fallback own = %+v (ok=%t)", own, ok)
				}

				// Stale retry at T0+25s with failed/unsupported online RPC must not certify fresh host.
				*now = t0.Add(30 * time.Second)
				staleT0 := *now
				const failCB = "test:fail_stale_fallback"
				if err := db.Callback().Raw().Before("gorm:raw").Register(failCB, func(tx *gorm.DB) {
					if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
						_ = tx.AddError(errors.New("injected rollback"))
					}
				}); err != nil {
					t.Fatal(err)
				}
				fake.counter.Store(300)
				job.Run()
				if err := db.Callback().Raw().Remove(failCB); err != nil {
					t.Fatal(err)
				}
				*now = staleT0.Add(25 * time.Second)
				job.Run()
				if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
					t.Fatalf("stale fallback certified fresh host: %+v", hosts)
				}
			})
		}
	})

	t.Run("move drain pending sample does not certify full local coverage", func(t *testing.T) {
		db, _, core, job, now, _ := setup(t)
		*now = now.Add(30 * time.Second)
		source := inboundmove.ParticipantRequest{
			OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 2, InboundID: 99,
			Role: inboundmove.Source, Resource: "tag:retry-in", SnapshotDigest: strings.Repeat("b", 64),
		}
		if _, err := inboundmove.ReserveParticipant(t.Context(), db, source); err != nil {
			t.Fatal(err)
		}
		job.pending = &xrayTrafficSample{
			generation: database.ConnectionGeneration(),
			id:         uuid.NewString(), core: core, collectedAt: *now,
			traffics: []*xray.Traffic{{Tag: "retry-in", IsInbound: true, Up: 15}},
			clients:  []*xray.ClientTraffic{{Email: "retry@example", Up: 15}},
			source:   &source,
		}
		job.Run()
		if job.pending != nil {
			t.Fatal("move-drain pending sample did not commit")
		}
		if core.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) {
			t.Fatal("move-drain sample certified full local Xray coverage")
		}
		if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("move-drain sample published complete host: %+v", hosts)
		}
	})

	t.Run("core replacement during GetOnlineUsers on reused API port rejects cross-generation publication", func(t *testing.T) {
		_, fake, oldCore, job, now, port := setup(t)
		*now = now.Add(30 * time.Second)

		// Start replacement core sharing the same configured API port while oldCore holds the socket.
		dir := t.TempDir()
		t.Setenv("TESTXRAY_NO_API", "1")
		replacement := xray.NewTestProcess(&xray.Config{
			InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: port, Protocol: "dokodemo-door"}},
			OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
		}, filepath.Join(dir, "replacement.json"))
		if err := replacement.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replacement.Stop() })

		var swapped atomic.Bool
		var restoreReplacement atomic.Pointer[func()]
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "conn@example"}}
		fake.onOnlineQuery = func() {
			if swapped.CompareAndSwap(false, true) {
				fn := service.SetXrayProcessForTest(replacement)
				restoreReplacement.Store(&fn)
			}
		}
		fake.mu.Unlock()

		fake.counter.Store(200)
		job.Run()
		if fn := restoreReplacement.Load(); fn != nil {
			defer (*fn)()
		}
		if !swapped.Load() {
			t.Fatal("GetUsersStats callback did not execute")
		}
		if replacement.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) || len(replacement.GetOnlineClientsAt(*now, 20_000)) != 0 {
			t.Fatalf("cross-generation online RPC polluted replacement core")
		}
		if oldCore.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) {
			t.Fatalf("replaced core accepted publication after replacement")
		}
	})
}

func TestXrayTrafficPresenceRequiresCompleteLocalFamilies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	setup := func(t *testing.T) (*gorm.DB, *trafficRetryStats, *xray.Process, *XrayTrafficJob, *time.Time) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dir)
		dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
		db := database.GetDB()
		ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		for _, email := range []string{"retry@example", "conn@example"} {
			ct := xray.ClientTraffic{Email: email, InboundId: ib.Id, Enable: true}
			if err := db.Create(&ct).Error; err != nil {
				t.Fatal(err)
			}
		}
		fake, _, backendPort := startTrafficRetryStats(t)
		core, _ := startTrafficRetryCoreFixture(t, backendPort, "core")
		now := time.Now().Truncate(time.Millisecond)
		job := NewXrayTrafficJob()
		job.clockFn = func() time.Time { return now }
		return db, fake, core, job, &now
	}

	t.Run("missing user family accounts inbound traffic without certifying complete coverage", func(t *testing.T) {
		db, fake, core, job, now := setup(t)
		fake.counter.Store(120)
		fake.mu.Lock()
		fake.failPattern = map[string]error{"user>>>": status.Error(codes.Unavailable, "user stats failed")}
		fake.onlineUsers = []*stats.UserStat{{Email: "conn@example"}}
		fake.mu.Unlock()

		job.Run()

		var ib model.Inbound
		if err := db.Where("tag = ?", "retry-in").First(&ib).Error; err != nil || ib.Up != 120 {
			t.Fatalf("inbound retry-in up = %d (%v), want 120 from successful inbound family", ib.Up, err)
		}
		if core.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) {
			t.Fatal("missing user family falsely certified complete Xray traffic coverage")
		}
		if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("missing user family published own host: %+v", hosts)
		}
		if live := core.GetOnlineClientsAt(*now, 20_000); !slices.Equal(live, []string{"conn@example"}) {
			t.Fatalf("positive connection evidence = %v, want [conn@example]", live)
		}
		if got := job.presenceDiag.counts["partial_coverage"]; got != 1 {
			t.Fatalf("partial_coverage diagnostic count = %d, want 1", got)
		}
	})

	t.Run("missing inbound family accounts user traffic without certifying complete coverage", func(t *testing.T) {
		db, fake, core, job, now := setup(t)
		fake.counter.Store(140)
		fake.mu.Lock()
		fake.failPattern = map[string]error{"inbound>>>": status.Error(codes.Unavailable, "inbound stats failed")}
		fake.mu.Unlock()

		job.Run()

		var row xray.ClientTraffic
		if err := db.Where("email = ?", "retry@example").First(&row).Error; err != nil || row.Up != 140 {
			t.Fatalf("retry@example up = %d (%v), want 140 from successful user family", row.Up, err)
		}
		if core.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) {
			t.Fatal("missing inbound family falsely certified complete Xray traffic coverage")
		}
		if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("missing inbound family published own host: %+v", hosts)
		}
	})

	t.Run("unrelated outbound failure preserves complete quiet and active local coverage", func(t *testing.T) {
		_, fake, core, job, now := setup(t)
		fake.mu.Lock()
		fake.failPattern = map[string]error{"outbound>>>": status.Error(codes.ResourceExhausted, "outbound stats too large")}
		fake.mu.Unlock()

		// Quiet core: zero deltas across user and inbound families must publish explicit empty complete host.
		fake.counter.Store(0)
		job.Run()
		own, ok := core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || !own.Coverage || own.Emails == nil || len(own.Emails) != 0 || own.Active == nil || len(own.Active) != 0 {
			t.Fatalf("quiet peer with outbound-only failure = %+v (ok=%t), want complete empty host", own, ok)
		}

		// Active core: user and inbound deltas still publish complete coverage despite outbound failure.
		*now = now.Add(5 * time.Second)
		fake.counter.Store(80)
		job.Run()
		own, ok = core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || !own.Coverage || !slices.Equal(own.Emails, []string{"retry@example"}) || !slices.Equal(own.Active, []string{"retry-in"}) {
			t.Fatalf("active peer with outbound-only failure = %+v (ok=%t), want retry@example on retry-in", own, ok)
		}
		if got := job.presenceDiag.counts["complete_eligible"]; got != 2 {
			t.Fatalf("complete_eligible diagnostic count = %d, want 2", got)
		}
	})

	t.Run("retained partial retry preserves prior sample expiry and recovers on next complete poll", func(t *testing.T) {
		db, fake, core, job, now := setup(t)
		t0 := *now

		// Establish a valid complete sample at T0.
		fake.counter.Store(50)
		job.Run()
		if own, ok := core.NodeOnlineReport("own", t0, 20_000).Hosts["own"]; !ok || own.AgeMs != 0 {
			t.Fatalf("initial complete sample = %+v (ok=%t), want AgeMs=0", own, ok)
		}

		// At T0+5s collect a partial sample (missing user>>>) whose commit fails and is retained.
		*now = t0.Add(5 * time.Second)
		const failCB = "test:fail_retained_partial"
		if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
			if tx.Statement.Table == "inbounds" {
				_ = tx.AddError(errors.New("injected partial commit error"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		fake.counter.Store(90)
		fake.mu.Lock()
		fake.failPattern = map[string]error{"user>>>": status.Error(codes.Unavailable, "user stats down")}
		fake.mu.Unlock()
		job.Run()
		if job.pending == nil || job.pending.coverage.Complete() || !job.pending.coverage.Inbounds {
			t.Fatalf("pending sample = %+v, want retained partial sample (Inbounds=true, Users=false)", job.pending)
		}
		if got := job.presenceDiag.counts["commit_failed"]; got != 1 {
			t.Fatalf("commit_failed diagnostic count = %d, want 1", got)
		}
		if err := db.Callback().Update().Remove(failCB); err != nil {
			t.Fatal(err)
		}

		// At T0+10s retrying the retained partial sample commits inbound traffic without re-dating T0.
		*now = t0.Add(10 * time.Second)
		job.Run()
		if job.pending != nil {
			t.Fatal("retained partial sample did not settle on retry")
		}
		var ib model.Inbound
		if err := db.Where("tag = ?", "retry-in").First(&ib).Error; err != nil || ib.Up != 90 {
			t.Fatalf("retry-in up = %d (%v), want 90 after retained partial commit", ib.Up, err)
		}
		own10, ok := core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || own10.AgeMs != 10_000 {
			t.Fatalf("at T0+10s own = %+v (ok=%t), want prior T0 sample preserved at AgeMs=10000", own10, ok)
		}
		if got := job.presenceDiag.counts["partial_coverage"]; got != 1 {
			t.Fatalf("partial_coverage diagnostic count = %d, want 1", got)
		}

		// Prior T0 sample expires naturally at T0+20s without eager clearing.
		if hosts := core.NodeOnlineReport("own", t0.Add(20*time.Second), 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("at T0+20s prior sample did not expire naturally: %+v", hosts)
		}

		// Complete poll at T0+22s recovers fresh complete host coverage.
		*now = t0.Add(22 * time.Second)
		fake.mu.Lock()
		fake.failPattern = nil
		fake.mu.Unlock()
		fake.counter.Store(130)
		job.Run()
		own22, ok := core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || !own22.Coverage || own22.AgeMs != 0 || !slices.Contains(own22.Emails, "retry@example") {
			t.Fatalf("at T0+22s recovery own = %+v (ok=%t), want fresh complete coverage", own22, ok)
		}
		if got := job.presenceDiag.counts["complete_eligible"]; got != 2 {
			t.Fatalf("complete_eligible diagnostic count = %d, want 2", got)
		}
	})
}

// On commit_failed, publish positive-only live connections without certifying coverage or polling QueryStats (#7536).
func TestXrayTrafficCommitFailedPublishesPositiveConnectionsWithoutCertifyingCoverage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	setup := func(t *testing.T) (*gorm.DB, *trafficRetryStats, *xray.Process, int, *XrayTrafficJob, *time.Time) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dir)
		dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
		db := database.GetDB()
		ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		for _, email := range []string{"retry@example", "conn@example"} {
			ct := xray.ClientTraffic{Email: email, InboundId: ib.Id, Enable: true}
			if err := db.Create(&ct).Error; err != nil {
				t.Fatal(err)
			}
		}
		fake, _, backendPort := startTrafficRetryStats(t)
		core, port := startTrafficRetryCoreFixture(t, backendPort, "core")
		now := time.Now().Truncate(time.Millisecond)
		job := NewXrayTrafficJob()
		job.clockFn = func() time.Time { return now }
		return db, fake, core, port, job, &now
	}

	t.Run("publishes positive connections while keeping pending and uncertified coverage", func(t *testing.T) {
		db, fake, core, _, job, now := setup(t)
		const failCB = "test:fail_commit_positive_conn"
		if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				_ = tx.AddError(errors.New("injected inbound commit failure"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(failCB) })

		fake.counter.Store(100)
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "conn@example"}}
		fake.mu.Unlock()

		job.Run()

		if job.pending == nil {
			t.Fatal("job.pending = nil, want failed sample retained")
		}
		if got := job.presenceDiag.counts["commit_failed"]; got != 1 {
			t.Fatalf("commit_failed count = %d, want 1", got)
		}
		if live := core.GetOnlineClientsAt(*now, 20_000); !slices.Equal(live, []string{"conn@example"}) {
			t.Fatalf("GetOnlineClientsAt = %v, want [conn@example]", live)
		}
		if core.HasFreshXrayOnlineSample(now.UnixMilli(), 20_000) {
			t.Fatal("commit_failed falsely certified HasFreshXrayOnlineSample")
		}
		if hosts := core.NodeOnlineReport("own", *now, 20_000).Hosts; len(hosts) != 0 {
			t.Fatalf("commit_failed published own host coverage: %+v", hosts)
		}

		// Subsequent retry ticks while pending must not issue extra QueryStats RPCs.
		queriesBeforeRetry := fake.queryCalls.Load()
		*now = now.Add(5 * time.Second)
		job.Run()
		if got := fake.queryCalls.Load(); got != queriesBeforeRetry {
			t.Fatalf("retry tick issued extra QueryStats calls: before=%d after=%d", queriesBeforeRetry, got)
		}
		if got := job.presenceDiag.counts["commit_failed"]; got != 2 {
			t.Fatalf("commit_failed count after retry = %d, want 2", got)
		}
	})

	t.Run("rejects cross-generation connection publication when core swaps mid-query", func(t *testing.T) {
		db, fake, oldCore, port, job, now := setup(t)
		const failCB = "test:fail_commit_swap_core"
		if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				_ = tx.AddError(errors.New("injected commit failure during core swap"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(failCB) })

		dir := t.TempDir()
		t.Setenv("TESTXRAY_NO_API", "1")
		replacement := xray.NewTestProcess(&xray.Config{
			InboundConfigs:  []xray.InboundConfig{{Tag: "api", Port: port, Protocol: "dokodemo-door"}},
			OutboundConfigs: json_util.RawMessage(`[{"tag":"direct","protocol":"freedom"}]`),
		}, filepath.Join(dir, "replacement-commit-fail.json"))
		if err := replacement.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = replacement.Stop() })

		var swapped atomic.Bool
		var restoreReplacement atomic.Pointer[func()]
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "conn@example"}}
		fake.onOnlineQuery = func() {
			if swapped.CompareAndSwap(false, true) {
				fn := service.SetXrayProcessForTest(replacement)
				restoreReplacement.Store(&fn)
			}
		}
		fake.mu.Unlock()

		fake.counter.Store(100)
		job.Run()
		if fn := restoreReplacement.Load(); fn != nil {
			defer (*fn)()
		}
		if !swapped.Load() {
			t.Fatal("GetUsersStats callback did not execute")
		}
		if len(replacement.GetOnlineClientsAt(*now, 20_000)) != 0 || len(oldCore.GetOnlineClientsAt(*now, 20_000)) != 0 {
			t.Fatalf("cross-generation connection leaked on commit_failed: old=%v new=%v",
				oldCore.GetOnlineClientsAt(*now, 20_000), replacement.GetOnlineClientsAt(*now, 20_000))
		}
	})
}

// Idle last_online bumps must coalesce over 30s, retry on error, and respect bounded timeout (#7536).
func TestXrayTrafficIdleLastOnlineBumpCoalescesAndBoundsTimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	setup := func(t *testing.T) (*gorm.DB, *trafficRetryStats, *xray.Process, *XrayTrafficJob, *time.Time) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dir)
		dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
		db := database.GetDB()
		ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		for _, email := range []string{"retry@example", "idle-conn@example"} {
			ct := xray.ClientTraffic{Email: email, InboundId: ib.Id, Enable: true}
			if err := db.Create(&ct).Error; err != nil {
				t.Fatal(err)
			}
		}
		fake, _, backendPort := startTrafficRetryStats(t)
		core, _ := startTrafficRetryCoreFixture(t, backendPort, "core")
		now := time.Now().Truncate(time.Millisecond)
		job := NewXrayTrafficJob()
		job.clockFn = func() time.Time { return now }
		return db, fake, core, job, &now
	}

	t.Run("coalescing and retry after failure", func(t *testing.T) {
		db, fake, _, job, now := setup(t)
		t0 := *now
		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "idle-conn@example"}}
		fake.mu.Unlock()

		var bumpAttempts atomic.Int64
		var failNext atomic.Bool
		const cbName = "test:count_idle_bump_coalesce"
		if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "client_traffics" {
				bumpAttempts.Add(1)
				if failNext.Swap(false) {
					_ = tx.AddError(errors.New("injected bump failure"))
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

		// T0, T0+5s, T0+25s should trigger only 1 DB bump.
		job.Run()
		*now = t0.Add(5 * time.Second)
		job.Run()
		*now = t0.Add(25 * time.Second)
		job.Run()
		if got := bumpAttempts.Load(); got != 1 {
			t.Fatalf("bumps across T0..T0+25s = %d, want 1", got)
		}

		// T0+30s expires the coalesce interval and triggers the 2nd bump.
		*now = t0.Add(30 * time.Second)
		job.Run()
		if got := bumpAttempts.Load(); got != 2 {
			t.Fatalf("bumps at T0+30s = %d, want 2", got)
		}

		// Failed bump at T0+60s must not be recorded and must retry at T0+65s.
		failNext.Store(true)
		*now = t0.Add(60 * time.Second)
		job.Run()
		if got := bumpAttempts.Load(); got != 3 {
			t.Fatalf("bumps at T0+60s (failed) = %d, want 3", got)
		}
		*now = t0.Add(65 * time.Second)
		job.Run()
		if got := bumpAttempts.Load(); got != 4 {
			t.Fatalf("bumps at T0+65s (retry) = %d, want 4", got)
		}
	})

	t.Run("bounded timeout returns quickly with presence intact", func(t *testing.T) {
		db, fake, core, job, now := setup(t)
		prevTimeout := idleLastOnlineBumpTimeout
		idleLastOnlineBumpTimeout = 50 * time.Millisecond
		t.Cleanup(func() { idleLastOnlineBumpTimeout = prevTimeout })

		fake.mu.Lock()
		fake.onlineUsers = []*stats.UserStat{{Email: "idle-conn@example"}}
		fake.mu.Unlock()

		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		var timedOut atomic.Bool
		const cbName = "test:block_idle_bump_timeout"
		if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Statement.Table != "client_traffics" {
				return
			}
			select {
			case <-release:
			case <-tx.Statement.Context.Done():
				timedOut.Store(true)
				_ = tx.AddError(tx.Statement.Context.Err())
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

		started := time.Now()
		job.Run()
		elapsed := time.Since(started)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("job.Run() took %v with 50ms bump timeout, want < 500ms", elapsed)
		}
		if !timedOut.Load() {
			t.Fatal("bump DB context did not honor bounded timeout")
		}
		own, ok := core.NodeOnlineReport("own", *now, 20_000).Hosts["own"]
		if !ok || !slices.Contains(own.Emails, "idle-conn@example") {
			t.Fatalf("fresh presence was not preserved across bump timeout: %+v (ok=%t)", own, ok)
		}
	})
}

// Cross-platform verification of idle last_online coalescing and BumpClientsLastOnlineContext timeout (#7536).
func TestXrayTrafficDueIdleLastOnlineAndBoundedBumpContext(t *testing.T) {
	job := NewXrayTrafficJob()
	t0 := time.Unix(1_700_000_000, 0)

	due := job.dueIdleLastOnline([]string{"a@idle", "b@idle"}, t0)
	if !slices.Equal(due, []string{"a@idle", "b@idle"}) {
		t.Fatalf("T0 due = %v, want [a@idle b@idle]", due)
	}
	job.lastIdleBump = map[string]time.Time{"a@idle": t0, "b@idle": t0}

	if due = job.dueIdleLastOnline([]string{"a@idle"}, t0.Add(25*time.Second)); len(due) != 0 {
		t.Fatalf("T0+25s due = %v, want empty", due)
	}
	if due = job.dueIdleLastOnline([]string{"a@idle"}, t0.Add(30*time.Second)); !slices.Equal(due, []string{"a@idle"}) {
		t.Fatalf("T0+30s due = %v, want [a@idle]", due)
	}
	if _, stillTracked := job.lastIdleBump["b@idle"]; stillTracked {
		t.Fatal("expired b@idle entry was not pruned from lastIdleBump")
	}

	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "bump-timeout.db"))
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{InboundId: 1, Email: "idle@timeout", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	const cbName = "test:bump_context_timeout"
	if err := db.Callback().Update().Before("gorm:update").Register(cbName, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "client_traffics" {
			return
		}
		select {
		case <-release:
		case <-tx.Statement.Context.Done():
			_ = tx.AddError(tx.Statement.Context.Err())
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cbName) })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := (&service.InboundService{}).BumpClientsLastOnlineContext(ctx, []string{"idle@timeout"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("BumpClientsLastOnlineContext err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(started); elapsed >= 500*time.Millisecond {
		t.Fatalf("BumpClientsLastOnlineContext took %v, want < 500ms", elapsed)
	}
}

// Observed 0/0 delayed-start clients must still convert negative expiry when webhook is disabled (#7536).
func TestXrayTrafficZeroDeltaObservedDelayedStartWithWebhookDisabled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()

	const sevenDays = int64(7 * 86400000)
	observed := model.Client{Email: "retry@example", ID: "d0000000-0000-4000-8000-000000000001", Enable: true, ExpiryTime: -sevenDays}
	unobserved := model.Client{Email: "unobserved@example", ID: "d0000000-0000-4000-8000-000000000002", Enable: true, ExpiryTime: -sevenDays}
	settingsJSON, err := json.Marshal(map[string]any{"clients": []model.Client{observed, unobserved}, "decryption": "none"})
	if err != nil {
		t.Fatal(err)
	}
	ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: string(settingsJSON)}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{observed, unobserved}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []model.Client{observed, unobserved} {
		if err := db.Create(&xray.ClientTraffic{Email: c.Email, InboundId: ib.Id, Enable: true, ExpiryTime: -sevenDays}).Error; err != nil {
			t.Fatal(err)
		}
	}

	fake, _, backendPort := startTrafficRetryStats(t)
	startTrafficRetryCoreFixture(t, backendPort, "core")
	fake.counter.Store(0)

	job := NewXrayTrafficJob()
	now := time.Now().Truncate(time.Second)
	job.clockFn = func() time.Time { return now }
	job.Run()

	var obsRow, unobsRow xray.ClientTraffic
	if err := db.Where("email = ?", observed.Email).First(&obsRow).Error; err != nil || obsRow.ExpiryTime <= 0 {
		t.Fatalf("observed client_traffics expiry = %d (%v), want > 0", obsRow.ExpiryTime, err)
	}
	var obsRec model.ClientRecord
	if err := db.Where("email = ?", observed.Email).First(&obsRec).Error; err != nil || obsRec.ExpiryTime != obsRow.ExpiryTime {
		t.Fatalf("observed ClientRecord expiry = %d (%v), want %d", obsRec.ExpiryTime, err, obsRow.ExpiryTime)
	}
	if err := db.Where("email = ?", unobserved.Email).First(&unobsRow).Error; err != nil || unobsRow.ExpiryTime != -sevenDays {
		t.Fatalf("unobserved client_traffics expiry = %d (%v), want %d", unobsRow.ExpiryTime, err, -sevenDays)
	}
	var reloaded model.Inbound
	if err := db.First(&reloaded, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(reloaded.Settings, strconv.FormatInt(obsRow.ExpiryTime, 10)) {
		t.Fatalf("owning inbound settings did not persist converted expiry %d", obsRow.ExpiryTime)
	}
}

// External traffic webhooks must keep full idle/active rosters across config transitions and retries (#7536).
func TestXrayTrafficExternalInformKeepsIdleRosterAndPeriodicPosts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}

	type webhookPayload struct {
		Clients []xray.ClientTraffic `json:"clientTraffics"`
		Traffic []xray.Traffic       `json:"inboundTraffics"`
	}
	setup := func(t *testing.T) (*gorm.DB, *trafficRetryStats, *XrayTrafficJob, *time.Time, chan webhookPayload) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("XUI_DB_FOLDER", dir)
		dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
		db := database.GetDB()
		ib := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
		if err := db.Create(&ib).Error; err != nil {
			t.Fatal(err)
		}
		for _, email := range []string{"retry@example", "idle@example"} {
			if err := db.Create(&xray.ClientTraffic{Email: email, InboundId: ib.Id, Enable: true}).Error; err != nil {
				t.Fatal(err)
			}
		}
		fake, _, backendPort := startTrafficRetryStats(t)
		startTrafficRetryCoreFixture(t, backendPort, "core")

		received := make(chan webhookPayload, 8)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p webhookPayload
			if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
				received <- p
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		t.Cleanup(srv.Close)
		routeExternalInformTo(t, srv)

		now := time.Now().Truncate(time.Second)
		job := NewXrayTrafficJob()
		job.clockFn = func() time.Time { return now }
		return db, fake, job, &now, received
	}

	upsertSettingTx := func(tx *gorm.DB, key, val string) {
		res := tx.Session(&gorm.Session{NewDB: true}).Model(&model.Setting{}).Where("key = ?", key).Update("value", val)
		if res.Error == nil && res.RowsAffected == 0 {
			_ = tx.Session(&gorm.Session{NewDB: true}).Create(&model.Setting{Key: key, Value: val}).Error
		}
	}

	assertIdlePayload := func(t *testing.T, got webhookPayload) {
		t.Helper()
		if len(got.Clients) != 1 || got.Clients[0].Email != "retry@example" || got.Clients[0].Up != 0 || got.Clients[0].Down != 0 {
			t.Fatalf("clients = %+v, want [retry@example 0/0]", got.Clients)
		}
		wantTags := map[string]bool{"in:retry-in": false, "out:retry-out": false}
		for _, tr := range got.Traffic {
			if tr.Up != 0 || tr.Down != 0 {
				t.Fatalf("expected 0/0 tag traffic, got %+v", tr)
			}
			if tr.IsInbound {
				wantTags["in:"+tr.Tag] = true
			}
			if tr.IsOutbound {
				wantTags["out:"+tr.Tag] = true
			}
		}
		for k, seen := range wantTags {
			if !seen {
				t.Fatalf("missing tag %s in payload %+v", k, got.Traffic)
			}
		}
	}

	t.Run("steady idle periodic posts", func(t *testing.T) {
		_, fake, job, now, received := setup(t)
		enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic?token=secret-token-7536", 5)
		fake.counter.Store(0)
		for tick := range 2 {
			if tick > 0 {
				*now = now.Add(5 * time.Second)
			}
			job.Run()
			select {
			case got := <-received:
				assertIdlePayload(t, got)
			case <-time.After(3 * time.Second):
				t.Fatalf("tick %d did not deliver idle external traffic webhook", tick)
			}
		}
	})

	t.Run("disabled to enabled between collection and commit", func(t *testing.T) {
		db, fake, job, _, received := setup(t)
		var flipped atomic.Bool
		const cbName = "test:enable_webhook_mid_commit"
		if err := db.Callback().Create().After("gorm:create").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "xray_traffic_receipts" && flipped.CompareAndSwap(false, true) {
				upsertSettingTx(tx, "externalTrafficInformEnable", "true")
				upsertSettingTx(tx, "externalTrafficInformURI", "http://192.0.2.1/traffic?token=secret-token-7536")
				upsertSettingTx(tx, "externalTrafficInformInterval", "5")
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(cbName) })

		fake.counter.Store(0)
		job.Run()
		if !flipped.Load() {
			t.Fatal("mid-commit webhook enable barrier did not fire")
		}
		select {
		case got := <-received:
			assertIdlePayload(t, got)
		case <-time.After(3 * time.Second):
			t.Fatal("webhook enabled between collection and commit did not receive idle roster")
		}
	})

	t.Run("invalid URI repaired between collection and commit", func(t *testing.T) {
		db, fake, job, _, received := setup(t)
		enableExternalInform(t, &job.externalInform, "://broken-uri", 5)
		var repaired atomic.Bool
		const cbName = "test:repair_webhook_mid_commit"
		if err := db.Callback().Create().After("gorm:create").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "xray_traffic_receipts" && repaired.CompareAndSwap(false, true) {
				upsertSettingTx(tx, "externalTrafficInformURI", "http://192.0.2.1/traffic?token=secret-token-7536")
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(cbName) })

		fake.counter.Store(0)
		job.Run()
		select {
		case got := <-received:
			assertIdlePayload(t, got)
		case <-time.After(3 * time.Second):
			t.Fatal("repaired webhook did not receive idle roster")
		}
	})

	t.Run("enabled to disabled before commit does not deliver", func(t *testing.T) {
		db, fake, job, _, received := setup(t)
		enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic?token=secret-token-7536", 5)
		var disabled atomic.Bool
		const cbName = "test:disable_webhook_mid_commit"
		if err := db.Callback().Create().After("gorm:create").Register(cbName, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "xray_traffic_receipts" && disabled.CompareAndSwap(false, true) {
				upsertSettingTx(tx, "externalTrafficInformEnable", "false")
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Create().Remove(cbName) })

		fake.counter.Store(0)
		job.Run()
		select {
		case got := <-received:
			t.Fatalf("disabled webhook unexpectedly delivered payload: %+v", got)
		case <-time.After(150 * time.Millisecond):
		}
	})

	t.Run("pending retry collected disabled then enabled before retry with mixed roster", func(t *testing.T) {
		db, fake, job, now, received := setup(t)
		fake.mu.Lock()
		fake.idleClients = []string{"idle@example"}
		fake.mu.Unlock()
		fake.counter.Store(0)
		job.Run()

		// Fail commit while webhook is disabled, advancing retry@example while idle@example stays 0/0.
		const failCB = "test:fail_pending_webhook_retry"
		if err := db.Callback().Update().Before("gorm:update").Register(failCB, func(tx *gorm.DB) {
			if tx.Statement != nil && tx.Statement.Table == "inbounds" {
				_ = tx.AddError(errors.New("injected pending retry failure"))
			}
		}); err != nil {
			t.Fatal(err)
		}
		fake.counter.Store(75)
		*now = now.Add(5 * time.Second)
		job.Run()
		if job.pending == nil {
			t.Fatal("expected pending sample retained on commit failure")
		}
		_ = db.Callback().Update().Remove(failCB)

		// Enable webhook before retry; retry must not call QueryStats again and must deliver mixed active+idle once.
		enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic?token=secret-token-7536", 5)
		queriesBeforeRetry := fake.queryCalls.Load()
		*now = now.Add(5 * time.Second)
		job.Run()
		if got := fake.queryCalls.Load(); got != queriesBeforeRetry {
			t.Fatalf("pending retry issued extra QueryStats: before=%d after=%d", queriesBeforeRetry, got)
		}
		select {
		case got := <-received:
			byEmail := make(map[string]xray.ClientTraffic, len(got.Clients))
			for _, c := range got.Clients {
				byEmail[c.Email] = c
			}
			if active, ok := byEmail["retry@example"]; !ok || active.Up != 75 || active.Down != 150 {
				t.Fatalf("retry webhook active client = %+v (ok=%t), want 75/150", active, ok)
			}
			if idle, ok := byEmail["idle@example"]; !ok || idle.Up != 0 || idle.Down != 0 {
				t.Fatalf("retry webhook idle client = %+v (ok=%t), want 0/0 preserved", idle, ok)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pending retry did not deliver webhook after enable")
		}
		select {
		case dup := <-received:
			t.Fatalf("unexpected duplicate webhook delivery: %+v", dup)
		case <-time.After(100 * time.Millisecond):
		}

		// Verify no secret token leaked into logs.
		for _, line := range informLogLines("WARNING", "secret-token-7536") {
			t.Fatalf("secret webhook token leaked in logs: %s", line)
		}
	})
}

// Malformed persisted settings on a linked inbound must not permanently pin j.pending
// in XrayTrafficJob and stall subsequent healthy traffic samples (#7802).
func TestXrayTrafficPollerAdvancesPastMalformedLinkedSettings(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	const duration = int64(-86400000)

	actEmail := "poller-act@example.test"
	healthyEmail := "poller-healthy@example.test"
	goodIb := &model.Inbound{
		UserId: 1, Tag: "poller-good", Enable: true, Port: 47101, Protocol: model.VLESS,
		Settings: `{"clients":[{"id":"` + uuid.NewString() + `","email":"` + actEmail + `","enable":true,"expiryTime":-86400000},{"id":"` + uuid.NewString() + `","email":"` + healthyEmail + `","enable":true}],"decryption":"none"}`,
	}
	badIb := &model.Inbound{UserId: 1, Tag: "poller-bad", Enable: true, Port: 47102, Protocol: model.VLESS, Settings: `{"clients":[`}
	for _, ib := range []*model.Inbound{goodIb, badIb} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	actRec := &model.ClientRecord{Email: actEmail, SubID: "sub-act", UUID: uuid.NewString(), Enable: true, ExpiryTime: duration}
	healthyRec := &model.ClientRecord{Email: healthyEmail, SubID: "sub-h", UUID: uuid.NewString(), Enable: true}
	for _, r := range []*model.ClientRecord{actRec, healthyRec} {
		if err := db.Create(r).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range []model.ClientInbound{
		{ClientId: actRec.Id, InboundId: goodIb.Id},
		{ClientId: actRec.Id, InboundId: badIb.Id},
		{ClientId: healthyRec.Id, InboundId: goodIb.Id},
	} {
		if err := db.Create(&link).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, ct := range []xray.ClientTraffic{
		{InboundId: goodIb.Id, Email: actEmail, Enable: true, ExpiryTime: duration},
		{InboundId: goodIb.Id, Email: healthyEmail, Enable: true},
	} {
		if err := db.Create(&ct).Error; err != nil {
			t.Fatal(err)
		}
	}

	job := NewXrayTrafficJob()
	collects := 0
	collect := func() ([]*xray.Traffic, []*xray.ClientTraffic, *xray.Process, xray.TrafficCoverage, error) {
		collects++
		if collects == 1 {
			return nil, []*xray.ClientTraffic{
				{Email: actEmail, Up: 10, Down: 20},
				{Email: healthyEmail, Up: 50, Down: 75},
			}, nil, xray.TrafficCoverage{Users: true}, nil
		}
		return nil, []*xray.ClientTraffic{{Email: healthyEmail, Up: 30, Down: 40}}, nil, xray.TrafficCoverage{Users: true}, nil
	}

	if _, _, _, err := job.pollTraffic(collect, nil); err != nil {
		t.Fatalf("tick 1 pollTraffic poisoned by malformed settings: %v", err)
	}
	if job.pending != nil {
		t.Fatal("tick 1 retained j.pending after malformed linked settings")
	}
	if _, _, _, err := job.pollTraffic(collect, nil); err != nil {
		t.Fatalf("tick 2 pollTraffic: %v", err)
	}
	if collects != 2 || job.pending != nil {
		t.Fatalf("poller collects=%d pending=%v, want 2 and nil", collects, job.pending)
	}
	var gotAct, gotHealthy xray.ClientTraffic
	if err := db.Where("email = ?", actEmail).First(&gotAct).Error; err != nil || gotAct.ExpiryTime <= 0 || gotAct.Up != 10 {
		t.Fatalf("act traffic = %+v (%v), want positive expiry and up=10", gotAct, err)
	}
	if err := db.Where("email = ?", healthyEmail).First(&gotHealthy).Error; err != nil || gotHealthy.Up != 80 || gotHealthy.Down != 115 {
		t.Fatalf("healthy traffic = (%d,%d) (%v), want (80,115)", gotHealthy.Up, gotHealthy.Down, err)
	}
}
