package job

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/proxy/vless"
	"google.golang.org/grpc"
	"gorm.io/gorm"
)

// A reverse client has to be left alone: the cycle drops its reverse outbound
// handler and re-adds an account without a reverse, which no retry restores.
func TestDisconnectClientTemporarilySkipsReverseClient(t *testing.T) {
	setupIntegrationDB(t)

	const email = "rev-limit-probe"
	inbound := &model.Inbound{
		Id:       1,
		Protocol: model.VLESS,
		Tag:      "rev-limit-probe-tag",
		Settings: `{"clients":[]}`,
	}
	clients := []model.Client{{Email: email, ID: "11111111-1111-1111-1111-111111111111", Reverse: &model.ClientReverse{Tag: "rev-out"}}}

	(&CheckClientIpJob{}).disconnectClientTemporarily(inbound, email, clients, xray.InboundTestseed(string(inbound.Protocol), inbound.Settings))

	var skipped, attempted bool
	for _, line := range logger.GetLogs(500, "warning") {
		if strings.Contains(line, "Not disconnecting "+email) {
			skipped = true
		}
		if strings.Contains(line, "Failed to remove user "+email) {
			attempted = true
		}
	}
	if attempted {
		t.Fatal("a reverse client must not be removed and re-added")
	}
	if !skipped {
		t.Fatal("the skip must be reported, not silent")
	}
}

// The protocol gate must let hysteria through: XrayAPI supports it, and the
// skip left over-limit Hysteria2 sessions alive until the fail2ban ban caught up.
func TestDisconnectClientTemporarilyAllowsHysteria(t *testing.T) {
	setupIntegrationDB(t)

	const email = "hy2-limit-probe"
	inbound := &model.Inbound{
		Id:       1,
		Protocol: model.Hysteria,
		Tag:      "hy2-limit-probe-tag",
		Settings: `{"clients":[]}`,
	}
	clients := []model.Client{{Email: email, Auth: "secret"}}

	(&CheckClientIpJob{}).disconnectClientTemporarily(inbound, email, clients, xray.InboundTestseed(string(inbound.Protocol), inbound.Settings))

	var unsupported, attempted bool
	for _, line := range logger.GetLogs(500, "warning") {
		if strings.Contains(line, "Temporary disconnect is not supported for protocol hysteria") {
			unsupported = true
		}
		if strings.Contains(line, "Failed to remove user "+email) {
			attempted = true
		}
	}
	if unsupported {
		t.Fatal("hysteria was rejected by the protocol gate")
	}
	if !attempted {
		t.Fatal("expected a remove attempt against the Xray API for hysteria")
	}
}

// fakeCoreAPI stands in for the core's HandlerService: it records the user
// operations it is asked for and runs onOp inside each, where another job would act.
type fakeCoreAPI struct {
	command.UnimplementedHandlerServiceServer
	mu       sync.Mutex
	ops      []string
	onOp     func(op string)
	testseed map[string][]uint32
}

func (f *fakeCoreAPI) AlterInbound(_ context.Context, req *command.AlterInboundRequest) (*command.AlterInboundResponse, error) {
	operation, err := req.Operation.GetInstance()
	if err != nil {
		return nil, err
	}
	op := "add"
	if _, ok := operation.(*command.RemoveUserOperation); ok {
		op = "remove"
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if add, ok := operation.(*command.AddUserOperation); ok {
		if account, err := add.GetUser().GetAccount().GetInstance(); err == nil {
			if vlessAccount, ok := account.(*vless.Account); ok {
				if f.testseed == nil {
					f.testseed = make(map[string][]uint32)
				}
				f.testseed[add.GetUser().GetEmail()] = vlessAccount.GetTestseed()
			}
		}
	}
	f.ops = append(f.ops, op)
	if f.onOp != nil {
		f.onOp(op)
	}
	return &command.AlterInboundResponse{}, nil
}

func startFakeCoreAPI(t *testing.T, core *fakeCoreAPI) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	command.RegisterHandlerServiceServer(server, core)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	binDir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binDir)
	config := fmt.Sprintf(`{"inbounds":[{"tag":"api","port":%d}]}`, listener.Addr().(*net.TCPAddr).Port)
	if err := os.WriteFile(filepath.Join(binDir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The re-add hands the core the scan's snapshot. Whatever took the client out of
// service since then has already been to the core, so the account must not stay.
func TestDisconnectClientTemporarilyDoesNotRestoreDroppedClient(t *testing.T) {
	const email = "readd-probe"
	trafficJobDisables := func(db *gorm.DB, _ *model.Inbound) error {
		return db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Update("enable", false).Error
	}
	tests := []struct {
		name    string
		during  string
		drop    func(db *gorm.DB, inbound *model.Inbound) error
		wantOps []string
	}{
		{name: "still served", wantOps: []string{"remove", "add"}},
		{name: "expired while removed", during: "remove", drop: trafficJobDisables, wantOps: []string{"remove"}},
		{name: "expired while being re-added", during: "add", drop: trafficJobDisables, wantOps: []string{"remove", "add", "remove"}},
		{name: "disabled by the operator", during: "remove", wantOps: []string{"remove"}, drop: func(db *gorm.DB, _ *model.Inbound) error {
			return db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", false).Error
		}},
		{name: "detached from the inbound", during: "remove", wantOps: []string{"remove"}, drop: func(db *gorm.DB, inbound *model.Inbound) error {
			return db.Where("inbound_id = ?", inbound.Id).Delete(&model.ClientInbound{}).Error
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupIntegrationDB(t)
			db := database.GetDB()
			inbound := seedLinkedInboundWithClient(t, "readd-probe-tag", email, 1)
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true}).Error; err != nil {
				t.Fatal(err)
			}

			core := &fakeCoreAPI{}
			core.onOp = func(op string) {
				if op == tt.during {
					if err := tt.drop(db, inbound); err != nil {
						t.Error(err)
					}
				}
			}
			startFakeCoreAPI(t, core)

			clients := []model.Client{{Email: email, ID: "11111111-1111-1111-1111-111111111111", Enable: true}}
			(&CheckClientIpJob{}).disconnectClientTemporarily(inbound, email, clients, xray.InboundTestseed(string(inbound.Protocol), inbound.Settings))

			core.mu.Lock()
			defer core.mu.Unlock()
			if !slices.Equal(core.ops, tt.wantOps) {
				t.Fatalf("core saw %v, want %v", core.ops, tt.wantOps)
			}
		})
	}
}

// The re-add must carry the inbound's settings.testseed, as a restart does, or the
// client comes back with the default Vision padding. The seed is read once per inbound.
func TestDisconnectClientTemporarilyKeepsInboundTestseed(t *testing.T) {
	setupIntegrationDB(t)
	db := database.GetDB()
	seedA, seedB := []uint32{800, 400, 800, 128}, []uint32{900, 500, 900, 256}
	inbounds := []struct {
		tag, settings string
		protocol      model.Protocol
		emails        []string
		want          []uint32
	}{
		{"seed-a", `{"clients":[],"decryption":"none","testseed":[800,400,800,128]}`, model.VLESS, []string{"a1", "a2", "a3"}, seedA},
		{"seed-b", `{"clients":[],"decryption":"none","TestSeed":[900,500,900,256]}`, model.VLESS, []string{"b1"}, seedB},
		{"no-seed", `{"clients":[],"decryption":"none"}`, model.VLESS, []string{"n1"}, nil},
		{"vmess", `{"clients":[],"testseed":[800,400,800,128]}`, model.VMESS, []string{"v1"}, nil},
	}

	core := &fakeCoreAPI{}
	startFakeCoreAPI(t, core)
	cache := make(map[int]disconnectInbound)
	var wantOps []string
	for _, ib := range inbounds {
		inbound := seedLinkedInboundWithClient(t, ib.tag, ib.emails[0], 1)
		inbound.Protocol, inbound.Settings = ib.protocol, ib.settings
		for i, email := range ib.emails {
			if i > 0 {
				client := &model.ClientRecord{Email: email, LimitIP: 1}
				if err := db.Create(client).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&xray.ClientTraffic{InboundId: inbound.Id, Email: email, Enable: true}).Error; err != nil {
				t.Fatal(err)
			}
			clients := []model.Client{{Email: email, ID: "11111111-1111-1111-1111-111111111111", Flow: "xtls-rprx-vision", Enable: true}}
			entry := cachedDisconnectInbound(cache, inbound)
			(&CheckClientIpJob{}).disconnectClientTemporarily(inbound, email, clients, entry.testseed)
			wantOps = append(wantOps, "remove", "add")
		}
	}

	core.mu.Lock()
	defer core.mu.Unlock()
	if !slices.Equal(core.ops, wantOps) {
		t.Fatalf("core saw %v, want %v", core.ops, wantOps)
	}
	for _, ib := range inbounds {
		for _, email := range ib.emails {
			if got := core.testseed[email]; ib.protocol == model.VLESS && !slices.Equal(got, ib.want) {
				t.Errorf("%s re-added with testseed %v, want %v", email, got, ib.want)
			}
		}
	}
	if len(cache) != len(inbounds) {
		t.Fatalf("cache holds %d inbounds, want %d", len(cache), len(inbounds))
	}
}

// One scan can re-add many clients of one large inbound; its settings must be read
// once for all of them, not once per client.
func BenchmarkCachedDisconnectInbound(b *testing.B) {
	clients := make([]map[string]any, 20000)
	for i := range clients {
		clients[i] = map[string]any{"id": fmt.Sprintf("%08d-1111-4111-8111-111111111111", i), "email": fmt.Sprintf("user-%d@example.test", i), "flow": "xtls-rprx-vision", "enable": true}
	}
	data, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none", "testseed": []int{800, 400, 800, 128}})
	inbound := &model.Inbound{Id: 1, Protocol: model.VLESS, Settings: string(data)}
	for _, readds := range []int{1, 100} {
		b.Run(fmt.Sprintf("%d re-adds", readds), func(b *testing.B) {
			for b.Loop() {
				cache := make(map[int]disconnectInbound)
				for range readds {
					if entry := cachedDisconnectInbound(cache, inbound); len(entry.testseed) != 4 {
						b.Fatal("testseed not read")
					}
				}
			}
		})
	}
}
