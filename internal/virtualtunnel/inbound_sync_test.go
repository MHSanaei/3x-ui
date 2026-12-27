package virtualtunnel

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func setupOpenVPNReconcileFixture(t *testing.T) (*model.Inbound, *model.ClientRecord, *model.ClientRecord) {
	t.Helper()
	root := t.TempDir()
	dbtest.InitDB(t, filepath.Join(root, "x-ui.db"))
	t.Setenv("XUI_BIN_FOLDER", root)
	ib := &model.Inbound{
		UserId: 1, Protocol: model.OpenVPN, Enable: true, Tag: "vpn-sync-test", Port: 1194,
		Settings: `{"port":1194,"transport":"udp","ipv4PoolCidr":"10.66.0.0/16"}`,
	}
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	create := func(email, password string) *model.ClientRecord {
		rec := &model.ClientRecord{Email: email, Password: password, Enable: true}
		if err := database.GetDB().Create(rec).Error; err != nil {
			t.Fatalf("create client %s: %v", email, err)
		}
		link := &model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}
		if err := database.GetDB().Create(link).Error; err != nil {
			t.Fatalf("link client %s: %v", email, err)
		}
		return rec
	}
	alice := create("alice@example.test", "alice-pass")
	bob := create("bob@example.test", "bob-pass")
	tunnel, err := inboundConfig(ib)
	if err != nil {
		t.Fatalf("inboundConfig: %v", err)
	}
	if err := os.MkdirAll(tunnelDir(ib.Id), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareOpenVPN(tunnel, tunnelDir(ib.Id)); err != nil {
		t.Fatalf("seed prepareOpenVPN: %v", err)
	}
	status := strings.Join([]string{
		"OpenVPN CLIENT LIST",
		"Common Name,Real Address,Bytes Received,Bytes Sent,Connected Since",
		"alice@example.test,203.0.113.8:50000,10,20,2026-12-24 10:00:00",
		"alice@example.test,203.0.113.9:50001,30,40,2026-12-24 10:00:01",
		"bob@example.test,203.0.113.10:50002,50,60,2026-12-24 10:00:02",
		"ROUTING TABLE",
		"GLOBAL STATS",
		"END",
	}, "\n")
	if err := os.WriteFile(filepath.Join(tunnelDir(ib.Id), "status.log"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	return ib, alice, bob
}

func TestReconcileInboundKicksDisabledClientWithoutTouchingOthers(t *testing.T) {
	ib, alice, _ := setupOpenVPNReconcileFixture(t)
	addr, commands := startFakeOpenVPNManagement(t, func(cmd string, seen int) string {
		if cmd == "kill alice@example.test" && seen == 1 {
			return "SUCCESS: common name 'alice@example.test' found, killing."
		}
		return "ERROR: common name 'alice@example.test' not found"
	})
	originalDial := dialOpenVPNManagement
	originalRunning := virtualInboundRunning
	dialOpenVPNManagement = func(string) (net.Conn, error) { return net.DialTimeout("tcp", addr, time.Second) }
	virtualInboundRunning = func(int) bool { return true }
	t.Cleanup(func() {
		dialOpenVPNManagement = originalDial
		virtualInboundRunning = originalRunning
	})
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", alice.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := reconcileInbound(ib); err != nil {
		t.Fatalf("reconcileInbound: %v", err)
	}
	users, err := os.ReadFile(filepath.Join(tunnelDir(ib.Id), "users.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(users), "alice@example.test") {
		t.Fatalf("disabled client still has credentials: %s", users)
	}
	if !strings.Contains(string(users), "bob@example.test\tbob-pass") {
		t.Fatalf("enabled client is missing from users.tsv: %s", users)
	}
	for i := 0; i < 2; i++ {
		select {
		case got := <-commands:
			if got != "kill alice@example.test" {
				t.Fatalf("management command = %q, want kill alice@example.test", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for kill attempt %d", i+1)
		}
	}
	select {
	case extra := <-commands:
		t.Fatalf("unexpected extra management command %q", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestReconcileInboundRestartsInboundWhenManagementIsUnavailable(t *testing.T) {
	ib, alice, _ := setupOpenVPNReconcileFixture(t)
	originalDial := dialOpenVPNManagement
	originalRunning := virtualInboundRunning
	originalRestart := restartVirtualInbound
	dialOpenVPNManagement = func(string) (net.Conn, error) { return nil, errors.New("management socket unavailable") }
	virtualInboundRunning = func(int) bool { return true }
	var restarted int
	restartVirtualInbound = func(inbound *model.Inbound) error {
		restarted = inbound.Id
		return nil
	}
	t.Cleanup(func() {
		dialOpenVPNManagement = originalDial
		virtualInboundRunning = originalRunning
		restartVirtualInbound = originalRestart
	})
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", alice.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := reconcileInbound(ib); err != nil {
		t.Fatalf("reconcileInbound: %v", err)
	}
	if restarted != ib.Id {
		t.Fatalf("restarted inbound = %d, want %d when management kill failed", restarted, ib.Id)
	}
}

func TestReconcileInboundDoesNotKickWhenNothingChanged(t *testing.T) {
	ib, _, _ := setupOpenVPNReconcileFixture(t)
	originalDial := dialOpenVPNManagement
	originalRunning := virtualInboundRunning
	called := 0
	dialOpenVPNManagement = func(string) (net.Conn, error) {
		called++
		return nil, errors.New("should not dial")
	}
	virtualInboundRunning = func(int) bool { return true }
	t.Cleanup(func() {
		dialOpenVPNManagement = originalDial
		virtualInboundRunning = originalRunning
	})
	if err := reconcileInbound(ib); err != nil {
		t.Fatalf("reconcileInbound: %v", err)
	}
	if called != 0 {
		t.Fatalf("management dialed %d times for unchanged users", called)
	}
}

func TestReconcileInboundKicksForcedEmailWhenCredentialsAreUnchanged(t *testing.T) {
	ib, _, _ := setupOpenVPNReconcileFixture(t)
	addr, commands := startFakeOpenVPNManagement(t, func(cmd string, seen int) string {
		if cmd == "kill bob@example.test" && seen == 1 {
			return "SUCCESS: common name 'bob@example.test' found, killing."
		}
		return "ERROR: common name 'bob@example.test' not found"
	})
	originalDial := dialOpenVPNManagement
	originalRunning := virtualInboundRunning
	dialOpenVPNManagement = func(string) (net.Conn, error) { return net.DialTimeout("tcp", addr, time.Second) }
	virtualInboundRunning = func(int) bool { return true }
	t.Cleanup(func() {
		dialOpenVPNManagement = originalDial
		virtualInboundRunning = originalRunning
	})
	if err := reconcileInbound(ib, "bob@example.test"); err != nil {
		t.Fatalf("reconcileInbound: %v", err)
	}
	select {
	case got := <-commands:
		if got != "kill bob@example.test" {
			t.Fatalf("management command = %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("forced kill was not sent")
	}
}

func TestSyncEnabledInboundsReconcilesStaleCredentialFiles(t *testing.T) {
	ib, alice, _ := setupOpenVPNReconcileFixture(t)
	originalRunning := virtualInboundRunning
	virtualInboundRunning = func(int) bool { return true }
	t.Cleanup(func() { virtualInboundRunning = originalRunning })
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("id = ?", alice.Id).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	SyncEnabledInbounds()
	users, err := os.ReadFile(filepath.Join(tunnelDir(ib.Id), "users.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(users), alice.Email) {
		t.Fatalf("periodic reconcile left disabled credentials in users.tsv: %s", users)
	}
	if !strings.Contains(string(users), "bob@example.test\tbob-pass") {
		t.Fatalf("periodic reconcile dropped active credentials: %s", users)
	}
}
