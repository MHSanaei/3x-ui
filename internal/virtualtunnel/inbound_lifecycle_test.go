package virtualtunnel

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func setupVirtualLifecycleDB(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	return root
}

func openVPNSettings(port int, pool string) string {
	if pool == "" {
		return fmt.Sprintf(`{"port":%d,"transport":"udp"}`, port)
	}
	return fmt.Sprintf(`{"port":%d,"transport":"udp","ipv4PoolCidr":%q}`, port, pool)
}

func seedOpenVPNInbound(t *testing.T, tag string, port int, pool string, enable bool) *model.Inbound {
	t.Helper()
	ib := &model.Inbound{
		UserId: 1, Tag: tag, Protocol: model.OpenVPN, Port: port, Enable: enable,
		Settings: openVPNSettings(port, pool),
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("seed inbound %s: %v", tag, err)
	}
	return ib
}

func TestValidateInboundRejectsOverlappingIPv4Pool(t *testing.T) {
	setupVirtualLifecycleDB(t)
	existing := seedOpenVPNInbound(t, "vpn-existing", 1194, "10.66.0.0/16", true)
	for _, tc := range []struct {
		name string
		pool string
	}{
		{"same pool", "10.66.0.0/16"},
		{"narrower pool inside existing", "10.66.10.0/24"},
		{"wider pool containing existing", "10.0.0.0/8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := &model.Inbound{Protocol: model.OpenVPN, Port: 1195, Settings: openVPNSettings(1195, tc.pool)}
			err := ValidateInbound(candidate)
			want := "overlaps the pool of inbound " + strconv.Itoa(existing.Id)
			if err == nil || !strings.Contains(err.Error(), "IPv4 pool") || !strings.Contains(err.Error(), want) {
				t.Fatalf("ValidateInbound(%s) error = %v, want an overlap error mentioning %q", tc.pool, err, want)
			}
		})
	}
}

func TestValidateInboundAcceptsDisjointIPv4Pool(t *testing.T) {
	setupVirtualLifecycleDB(t)
	seedOpenVPNInbound(t, "vpn-existing", 1194, "10.66.0.0/16", true)
	candidate := &model.Inbound{Protocol: model.OpenVPN, Port: 1195, Settings: openVPNSettings(1195, "10.67.0.0/16")}
	if err := ValidateInbound(candidate); err != nil {
		t.Fatalf("ValidateInbound with a disjoint pool: %v", err)
	}
}

func TestValidateInboundPoolUpdateExcludesSelf(t *testing.T) {
	setupVirtualLifecycleDB(t)
	first := seedOpenVPNInbound(t, "vpn-first", 1194, "10.66.0.0/16", true)
	second := seedOpenVPNInbound(t, "vpn-second", 1195, "10.67.0.0/16", true)

	same := *first
	same.Settings = openVPNSettings(first.Port, "10.66.5.0/24")
	if err := ValidateInbound(&same); err != nil {
		t.Fatalf("updating an inbound onto its own pool must be allowed: %v", err)
	}

	collide := *second
	collide.Settings = openVPNSettings(second.Port, "10.66.0.0/16")
	if err := ValidateInbound(&collide); err == nil || !strings.Contains(err.Error(), "overlaps the pool of inbound "+strconv.Itoa(first.Id)) {
		t.Fatalf("updating onto another inbound's pool = %v, want overlap error", err)
	}

	move := *second
	move.Settings = openVPNSettings(second.Port, "10.68.0.0/24")
	if err := ValidateInbound(&move); err != nil {
		t.Fatalf("non-overlapping update rejected: %v", err)
	}
}

func TestSyncEnabledInboundsStartsStoppedInboundThenReconcilesCredentials(t *testing.T) {
	root := setupVirtualLifecycleDB(t)
	ib := seedOpenVPNInbound(t, "vpn-stopped", 1194, "10.66.0.0/16", true)
	client := &model.ClientRecord{Email: "alice@example.test", Password: "alice-pass", Enable: true}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Create(&model.ClientInbound{ClientId: client.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatal(err)
	}

	origRunning, origStart, origStop := virtualInboundRunning, startVirtualInbound, stopVirtualInbound
	t.Cleanup(func() {
		virtualInboundRunning, startVirtualInbound, stopVirtualInbound = origRunning, origStart, origStop
	})
	virtualInboundRunning = func(int) bool { return false }
	var started []int
	startVirtualInbound = func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}
	stopVirtualInbound = func(id int) error {
		t.Fatalf("unexpected stop of inbound %d", id)
		return nil
	}

	SyncEnabledInbounds()
	if len(started) != 1 || started[0] != ib.Id {
		t.Fatalf("started inbounds = %v, want [%d]", started, ib.Id)
	}
	users, err := os.ReadFile(filepath.Join(root, "virtual-tunnels", strconv.Itoa(ib.Id), "users.tsv"))
	if err != nil {
		t.Fatalf("users.tsv not reconciled after start: %v", err)
	}
	if !strings.Contains(string(users), "alice@example.test\talice-pass") {
		t.Fatalf("users.tsv = %q, want alice credentials", users)
	}
}

func TestSyncEnabledInboundsSkipsNodeRows(t *testing.T) {
	setupVirtualLifecycleDB(t)
	nodeID := 7
	nodeInbound := &model.Inbound{
		UserId: 1, Tag: "vpn-node", Protocol: model.OpenVPN, Port: 1194, Enable: true, NodeID: &nodeID,
		Settings: openVPNSettings(1194, "10.66.0.0/16"),
	}
	if err := database.GetDB().Create(nodeInbound).Error; err != nil {
		t.Fatal(err)
	}
	local := seedOpenVPNInbound(t, "vpn-local", 1195, "10.67.0.0/16", true)

	origRunning, origStart, origStop := virtualInboundRunning, startVirtualInbound, stopVirtualInbound
	t.Cleanup(func() {
		virtualInboundRunning, startVirtualInbound, stopVirtualInbound = origRunning, origStart, origStop
	})
	virtualInboundRunning = func(int) bool { return false }
	var started []int
	startVirtualInbound = func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}
	stopVirtualInbound = func(int) error { return nil }

	SyncEnabledInbounds()
	if len(started) != 1 || started[0] != local.Id {
		t.Fatalf("started inbounds = %v, want only local [%d]", started, local.Id)
	}
}

func TestSyncEnabledInboundsStopsDisabledRunningInbound(t *testing.T) {
	setupVirtualLifecycleDB(t)
	disabled := seedOpenVPNInbound(t, "vpn-disabled", 1194, "10.66.0.0/16", false)

	origRunning, origStart, origStop := virtualInboundRunning, startVirtualInbound, stopVirtualInbound
	t.Cleanup(func() {
		virtualInboundRunning, startVirtualInbound, stopVirtualInbound = origRunning, origStart, origStop
	})
	virtualInboundRunning = func(id int) bool { return id == disabled.Id }
	startVirtualInbound = func(inbound *model.Inbound) error {
		t.Fatalf("unexpected start of inbound %d", inbound.Id)
		return nil
	}
	var stopped []int
	stopVirtualInbound = func(id int) error {
		stopped = append(stopped, id)
		return nil
	}

	SyncEnabledInbounds()
	if len(stopped) != 1 || stopped[0] != disabled.Id {
		t.Fatalf("stopped inbounds = %v, want [%d]", stopped, disabled.Id)
	}
}

func TestSyncEnabledInboundsContinuesAfterStartFailure(t *testing.T) {
	setupVirtualLifecycleDB(t)
	first := seedOpenVPNInbound(t, "vpn-first", 1194, "10.66.0.0/16", true)
	second := seedOpenVPNInbound(t, "vpn-second", 1195, "10.67.0.0/16", true)

	origRunning, origStart, origStop := virtualInboundRunning, startVirtualInbound, stopVirtualInbound
	t.Cleanup(func() {
		virtualInboundRunning, startVirtualInbound, stopVirtualInbound = origRunning, origStart, origStop
	})
	virtualInboundRunning = func(int) bool { return false }
	var started []int
	startVirtualInbound = func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		if inbound.Id == first.Id {
			return errors.New("openvpn binary missing")
		}
		return nil
	}
	stopVirtualInbound = func(int) error { return nil }

	SyncEnabledInbounds()
	if len(started) != 2 || started[0] != first.Id || started[1] != second.Id {
		t.Fatalf("started inbounds = %v, want [%d %d]", started, first.Id, second.Id)
	}
}

func TestStopAndRestartInboundWaitForProcessExit(t *testing.T) {
	origRunning := virtualInboundRunning
	origTimeout := virtualStopWaitTimeout
	origRestart := restartVirtualInbound
	t.Cleanup(func() {
		virtualInboundRunning = origRunning
		virtualStopWaitTimeout = origTimeout
		restartVirtualInbound = origRestart
	})
	virtualInboundRunning = func(int) bool { return true }
	virtualStopWaitTimeout = 20 * time.Millisecond

	if err := StopInbound(999); err == nil || !strings.Contains(err.Error(), "tunnel did not stop in time") {
		t.Fatalf("StopInbound error = %v, want timeout", err)
	}
	inbound := &model.Inbound{Id: 999, Protocol: model.OpenVPN, Port: 1194}
	if err := RestartInbound(inbound); err == nil || !strings.Contains(err.Error(), "tunnel did not stop in time") {
		t.Fatalf("RestartInbound error = %v, want timeout", err)
	}
}

func TestStartEnabledInboundsSkipsNodeRows(t *testing.T) {
	setupVirtualLifecycleDB(t)
	nodeID := 3
	nodeInbound := &model.Inbound{
		UserId: 1, Tag: "vpn-node", Protocol: model.OpenVPN, Port: 1194, Enable: true, NodeID: &nodeID,
		Settings: openVPNSettings(1194, "10.66.0.0/16"),
	}
	if err := database.GetDB().Create(nodeInbound).Error; err != nil {
		t.Fatal(err)
	}
	local := seedOpenVPNInbound(t, "vpn-local", 1195, "10.67.0.0/16", true)
	running := seedOpenVPNInbound(t, "vpn-running", 1196, "10.68.0.0/16", true)
	origStart := startVirtualInbound
	origRunning := virtualInboundRunning
	t.Cleanup(func() {
		startVirtualInbound = origStart
		virtualInboundRunning = origRunning
	})
	virtualInboundRunning = func(id int) bool { return id == running.Id }
	var started []int
	startVirtualInbound = func(inbound *model.Inbound) error {
		started = append(started, inbound.Id)
		return nil
	}
	StartEnabledInbounds()
	if len(started) != 1 || started[0] != local.Id {
		t.Fatalf("started inbounds = %v, want only local [%d]", started, local.Id)
	}
}
