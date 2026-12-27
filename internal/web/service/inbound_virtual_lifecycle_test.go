package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func setupVirtualServiceTest(t *testing.T) string {
	t.Helper()
	setupConflictDB(t)
	root := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", root)
	return root
}

func openVPNServiceSettings(port int, pool string) string {
	return fmt.Sprintf(`{"port":%d,"transport":"udp","ipv4PoolCidr":%q}`, port, pool)
}

func seedOpenVPNServiceInbound(t *testing.T, tag string, port int, pool string, enable bool) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId: 1, Tag: tag, Protocol: model.OpenVPN, Port: port, Enable: enable, Listen: "0.0.0.0",
		Settings: openVPNServiceSettings(port, pool),
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("seed inbound %s: %v", tag, err)
	}
	return ib
}

func overrideVirtualHooks(t *testing.T, start func(*model.Inbound) error, stop func(int) error, cleanup func(int)) {
	t.Helper()
	origStart, origStop, origCleanup := virtualTunnelStartInbound, virtualTunnelStopInbound, virtualTunnelCleanupInbound
	if start != nil {
		virtualTunnelStartInbound = start
	}
	if stop != nil {
		virtualTunnelStopInbound = stop
	}
	if cleanup != nil {
		virtualTunnelCleanupInbound = cleanup
	}
	t.Cleanup(func() {
		virtualTunnelStartInbound, virtualTunnelStopInbound, virtualTunnelCleanupInbound = origStart, origStop, origCleanup
	})
}

func TestDelInboundCleansUpOpenVPNInbound(t *testing.T) {
	root := setupVirtualServiceTest(t)
	ib := seedOpenVPNServiceInbound(t, "vpn-del", 1194, "10.66.0.0/16", true)
	dir := filepath.Join(root, "virtual-tunnels", strconv.Itoa(ib.Id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "server.conf"), []byte("port 1194\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origCleanup := virtualTunnelCleanupInbound
	var cleaned []int
	overrideVirtualHooks(t, nil, nil, func(id int) {
		cleaned = append(cleaned, id)
		origCleanup(id)
	})

	needRestart, err := (&InboundService{}).DelInbound(ib.Id)
	if err != nil {
		t.Fatalf("DelInbound: %v", err)
	}
	if needRestart {
		t.Fatal("deleting an OpenVPN inbound must not request an Xray restart")
	}
	if len(cleaned) != 1 || cleaned[0] != ib.Id {
		t.Fatalf("cleaned inbounds = %v, want [%d]", cleaned, ib.Id)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("tunnel dir still exists after delete: %v", err)
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("inbound rows after delete = %d, err=%v", count, err)
	}
}

func TestDelInboundsCleansUpOpenVPNInbounds(t *testing.T) {
	root := setupVirtualServiceTest(t)
	first := seedOpenVPNServiceInbound(t, "vpn-bulk-1", 1194, "10.66.0.0/16", true)
	second := seedOpenVPNServiceInbound(t, "vpn-bulk-2", 1195, "10.67.0.0/16", true)
	for _, ib := range []*model.Inbound{first, second} {
		dir := filepath.Join(root, "virtual-tunnels", strconv.Itoa(ib.Id))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "server.conf"), []byte("port 1194\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origCleanup := virtualTunnelCleanupInbound
	var cleaned []int
	overrideVirtualHooks(t, nil, nil, func(id int) {
		cleaned = append(cleaned, id)
		origCleanup(id)
	})

	result, needRestart, err := (&InboundService{}).DelInbounds([]int{first.Id, second.Id})
	if err != nil {
		t.Fatalf("DelInbounds: %v", err)
	}
	if needRestart {
		t.Fatal("bulk deleting OpenVPN inbounds must not request an Xray restart")
	}
	if result.Deleted != 2 || len(result.Skipped) != 0 {
		t.Fatalf("bulk delete result = %+v, want 2 deleted and no skipped", result)
	}
	if len(cleaned) != 2 {
		t.Fatalf("cleaned inbounds = %v, want both ids", cleaned)
	}
	for _, ib := range []*model.Inbound{first, second} {
		dir := filepath.Join(root, "virtual-tunnels", strconv.Itoa(ib.Id))
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("tunnel dir for %d still exists: %v", ib.Id, err)
		}
	}
}

func TestAddInboundContextRejectsOpenVPNOnNode(t *testing.T) {
	setupVirtualServiceTest(t)
	nodeID := 3
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: false, Port: 1194, NodeID: &nodeID,
		Settings: openVPNServiceSettings(1194, "10.66.0.0/16"),
	}
	_, needRestart, err := (&InboundService{}).AddInboundContext(context.Background(), inbound)
	if err == nil || !strings.Contains(err.Error(), "cannot be assigned to a node") {
		t.Fatalf("AddInboundContext error = %v, want node assignment rejection", err)
	}
	if needRestart {
		t.Fatal("rejected OpenVPN inbound must not request a restart")
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("inbound rows after rejected add = %d, err=%v", count, err)
	}
}

func TestAddInboundContextPreparesOpenVPNImport(t *testing.T) {
	root := setupVirtualServiceTest(t)
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: false, Port: 1194, Listen: "0.0.0.0",
		Settings: openVPNServiceSettings(1194, "10.66.0.0/16"),
	}
	created, needRestart, err := (&InboundService{}).AddInboundContext(context.Background(), inbound)
	if err != nil {
		t.Fatalf("AddInboundContext: %v", err)
	}
	if needRestart {
		t.Fatal("importing a disabled OpenVPN inbound must not request an Xray restart")
	}
	if created.Id <= 0 {
		t.Fatalf("created inbound id = %d", created.Id)
	}
	conf := filepath.Join(root, "virtual-tunnels", strconv.Itoa(created.Id), "server.conf")
	if _, err := os.Stat(conf); err != nil {
		t.Fatalf("import did not prepare tunnel config %s: %v", conf, err)
	}
}

func TestAddInboundContextStartsEnabledOpenVPNImport(t *testing.T) {
	setupVirtualServiceTest(t)
	var started []int
	overrideVirtualHooks(t, func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}, nil, nil)
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: true, Port: 1194, Listen: "0.0.0.0",
		Settings: openVPNServiceSettings(1194, "10.66.0.0/16"),
	}
	created, needRestart, err := (&InboundService{}).AddInboundContext(context.Background(), inbound)
	if err != nil {
		t.Fatalf("AddInboundContext: %v", err)
	}
	if needRestart {
		t.Fatal("importing an OpenVPN inbound must not request an Xray restart")
	}
	if len(started) != 1 || started[0] != created.Id {
		t.Fatalf("started inbounds = %v, want [%d]", started, created.Id)
	}
}

func TestAddInboundContextRejectsInvalidOpenVPNBeforePersist(t *testing.T) {
	setupVirtualServiceTest(t)
	inbound := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: false, Port: 1194,
		Settings: `{"port":1194,"ipv4PoolCidr":"not-a-cidr"}`,
	}
	_, _, err := (&InboundService{}).AddInboundContext(context.Background(), inbound)
	if err == nil || !strings.Contains(err.Error(), "invalid IPv4 pool") {
		t.Fatalf("AddInboundContext error = %v, want invalid pool rejection", err)
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("inbound rows after invalid add = %d, err=%v", count, err)
	}
}

func TestSetInboundEnableStartsAndStopsOpenVPN(t *testing.T) {
	root := setupVirtualServiceTest(t)
	ib := seedOpenVPNServiceInbound(t, "vpn-toggle", 1194, "10.66.0.0/16", false)
	var started, stopped []int
	overrideVirtualHooks(t, func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}, func(id int) error {
		stopped = append(stopped, id)
		return nil
	}, nil)

	needRestart, err := (&InboundService{}).SetInboundEnable(ib.Id, true)
	if err != nil {
		t.Fatalf("SetInboundEnable(true): %v", err)
	}
	if needRestart {
		t.Fatal("enabling an OpenVPN inbound must not request an Xray restart")
	}
	if len(started) != 1 || started[0] != ib.Id {
		t.Fatalf("started inbounds = %v, want [%d]", started, ib.Id)
	}
	if _, err := os.Stat(filepath.Join(root, "virtual-tunnels", strconv.Itoa(ib.Id), "server.conf")); err != nil {
		t.Fatalf("enabling did not prepare tunnel config: %v", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || !stored.Enable {
		t.Fatalf("stored enable = %t, err=%v, want true", stored.Enable, err)
	}

	needRestart, err = (&InboundService{}).SetInboundEnable(ib.Id, false)
	if err != nil {
		t.Fatalf("SetInboundEnable(false): %v", err)
	}
	if needRestart {
		t.Fatal("disabling an OpenVPN inbound must not request an Xray restart")
	}
	if len(stopped) != 1 || stopped[0] != ib.Id {
		t.Fatalf("stopped inbounds = %v, want [%d]", stopped, ib.Id)
	}
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Enable {
		t.Fatalf("stored enable = %t, err=%v, want false", stored.Enable, err)
	}
}

func TestSetInboundEnableRejectsInvalidOpenVPNBeforeUpdate(t *testing.T) {
	setupVirtualServiceTest(t)
	ib := &model.Inbound{
		UserId: 1, Tag: "vpn-invalid", Protocol: model.OpenVPN, Port: 1194, Enable: false,
		Settings: `{"port":1194,"ipv4PoolCidr":"not-a-cidr"}`,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	var started []int
	overrideVirtualHooks(t, func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}, nil, nil)

	needRestart, err := (&InboundService{}).SetInboundEnable(ib.Id, true)
	if err == nil || !strings.Contains(err.Error(), "invalid IPv4 pool") {
		t.Fatalf("SetInboundEnable error = %v, want invalid pool rejection", err)
	}
	if needRestart {
		t.Fatal("rejected enable must not request an Xray restart")
	}
	if len(started) != 0 {
		t.Fatalf("started inbounds = %v, want none", started)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || stored.Enable {
		t.Fatalf("stored enable = %t, err=%v, want false", stored.Enable, err)
	}
}

func TestResetInboundTrafficStartsOpenVPN(t *testing.T) {
	setupVirtualServiceTest(t)
	resetTrafficWriterForTest(t)
	const gb = int64(1024 * 1024 * 1024)
	ib := seedOpenVPNServiceInbound(t, "vpn-capped", 1194, "10.66.0.0/16", false)
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", ib.Id).Updates(map[string]any{"total": gb, "up": gb}).Error; err != nil {
		t.Fatal(err)
	}
	var started []int
	overrideVirtualHooks(t, func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}, nil, nil)

	needRestart, err := (&InboundService{}).ResetInboundTraffic(ib.Id)
	if err != nil {
		t.Fatalf("ResetInboundTraffic: %v", err)
	}
	if needRestart {
		t.Fatal("resetting an OpenVPN inbound must not request an Xray restart")
	}
	if len(started) != 1 || started[0] != ib.Id {
		t.Fatalf("started inbounds = %v, want [%d]", started, ib.Id)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil || !stored.Enable || stored.Up != 0 {
		t.Fatalf("stored inbound = %+v, err=%v, want enabled with zero counters", stored, err)
	}
}

func TestApplyTrafficBatchStopsOpenVPNOnDisable(t *testing.T) {
	setupVirtualServiceTest(t)
	ib := seedOpenVPNServiceInbound(t, "vpn-traffic-disable", 1194, "10.66.0.0/16", true)
	var stopped []int
	overrideVirtualHooks(t, nil, func(id int) error {
		stopped = append(stopped, id)
		return nil
	}, nil)
	batch := &trafficMutationBatch{localPlans: []trafficLocalApplyPlan{{action: trafficDisableInbound, inbound: *ib}}}
	if needRestart := (&InboundService{}).applyTrafficMutationBatch(batch); needRestart {
		t.Fatal("stopping an OpenVPN inbound must not request an Xray restart")
	}
	if len(stopped) != 1 || stopped[0] != ib.Id {
		t.Fatalf("stopped inbounds = %v, want [%d]", stopped, ib.Id)
	}
}

func TestNodeAdoptionSkipsOpenVPNSnapshot(t *testing.T) {
	setupConflictDB(t)
	snapshot := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{
		{
			Tag: "vpn-node", Port: 1194, Protocol: model.OpenVPN, Enable: true,
			Settings: openVPNServiceSettings(1194, "10.66.0.0/16"),
		},
		{
			Tag: "vless-node", Port: 1195, Protocol: model.VLESS, Enable: true,
			Settings: `{"clients":[],"decryption":"none"}`,
		},
	}}
	if _, err := (&InboundService{}).setRemoteTrafficLocked(1, snapshot, false, false); err != nil {
		t.Fatalf("setRemoteTrafficLocked: %v", err)
	}
	var vpnCount, vlessCount int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("protocol = ?", model.OpenVPN).Count(&vpnCount).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("protocol = ?", model.VLESS).Count(&vlessCount).Error; err != nil {
		t.Fatal(err)
	}
	if vpnCount != 0 {
		t.Fatalf("adopted OpenVPN rows = %d, want 0", vpnCount)
	}
	if vlessCount != 1 {
		t.Fatalf("adopted VLESS rows = %d, want 1", vlessCount)
	}
}

func TestEndDroppedClientSessionsTargetedCutoff(t *testing.T) {
	setupConflictDB(t)
	orig := droppedClientSessionsSupportsTargetedCutoff
	t.Cleanup(func() { droppedClientSessionsSupportsTargetedCutoff = orig })
	inbound := &model.Inbound{Tag: "vless-drop", Protocol: model.VLESS, Enable: true}
	resetPending := func() {
		sessionDropMu.Lock()
		pendingXraySessionDrop.Store(false)
		pendingDropProcess.Store(nil)
		sessionDropMu.Unlock()
	}

	resetPending()
	droppedClientSessionsSupportsTargetedCutoff = func(*model.Inbound) bool { return true }
	xrayState.mu.Lock()
	beforeEpoch := xrayState.configEpoch
	xrayState.mu.Unlock()
	if got := endDroppedClientSessions(inbound); got {
		t.Fatal("capable core must not request a full restart")
	}
	if pendingXraySessionDrop.Load() {
		t.Fatal("capable core must not queue a session drop")
	}
	xrayState.mu.Lock()
	afterEpoch := xrayState.configEpoch
	xrayState.mu.Unlock()
	if afterEpoch <= beforeEpoch {
		t.Fatal("capable core path did not note the config change")
	}

	if err := (&SettingService{}).SetRestartXrayOnClientDisable(true); err != nil {
		t.Fatal(err)
	}
	droppedClientSessionsSupportsTargetedCutoff = func(*model.Inbound) bool { return false }
	resetPending()
	if got := endDroppedClientSessions(inbound); !got {
		t.Fatal("incapable core with restart enabled must request a restart")
	}
	if !pendingXraySessionDrop.Load() {
		t.Fatal("incapable core with restart enabled must queue a session drop")
	}

	if err := (&SettingService{}).SetRestartXrayOnClientDisable(false); err != nil {
		t.Fatal(err)
	}
	resetPending()
	if got := endDroppedClientSessions(inbound); got {
		t.Fatal("incapable core with restart disabled must not request a restart")
	}
	if pendingXraySessionDrop.Load() {
		t.Fatal("incapable core with restart disabled must not queue a session drop")
	}
}

func TestUpdateInboundContextRejectsOpenVPNOnNode(t *testing.T) {
	setupVirtualServiceTest(t)
	ib := seedOpenVPNServiceInbound(t, "vpn-update-node", 1194, "10.66.0.0/16", false)
	nodeID := 4
	update := *ib
	update.NodeID = &nodeID
	_, _, err := (&InboundService{}).UpdateInboundContext(context.Background(), &update)
	if err == nil || !strings.Contains(err.Error(), "cannot be assigned to a node") {
		t.Fatalf("UpdateInboundContext error = %v, want node assignment rejection", err)
	}
	var stored model.Inbound
	if err := database.GetDB().First(&stored, ib.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.NodeID != nil {
		t.Fatalf("rejected update changed stored node_id to %d", *stored.NodeID)
	}
}
