package service

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

const (
	rawTCPStream = `{"network":"tcp"}`
	vlessNoUsers = `{"clients":[],"decryption":"none"}`
)

func seedPanelSettings(t *testing.T, values map[string]string) {
	t.Helper()
	for key, value := range values {
		if err := (&SettingService{}).saveSetting(key, value); err != nil {
			t.Fatalf("seed setting %s: %v", key, err)
		}
	}
}

// A local inbound on a socket the panel itself listens on leaves Xray unable to
// bind it; each case below isolates one condition of that rule.
func TestPortConflictWithPanelListeners(t *testing.T) {
	node := 7
	cases := []struct {
		name     string
		settings map[string]string
		xuiPort  string
		inbound  model.Inbound
		want     string
	}{
		{
			name:    "web listener on the default port",
			inbound: model.Inbound{Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
			want:    "port 2053 (tcp) already used by this panel's own web listener on *",
		},
		{
			name:    "subscription listener on the default port",
			inbound: model.Inbound{Port: 2096, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
			want:    "port 2096 (tcp) already used by this panel's own subscription listener on *",
		},
		{
			name:     "disabled subscription server holds no socket",
			settings: map[string]string{"subEnable": "false"},
			inbound:  model.Inbound{Port: 2096, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
		},
		{
			name:    "udp inbound shares the port number",
			inbound: model.Inbound{Port: 2053, Protocol: model.Hysteria},
		},
		{
			name:    "Tsubasa UDP shares the web port",
			inbound: model.Inbound{Port: 2053, Protocol: model.Tsubasa, Settings: `{"server":{"transport":"udp"}}`},
		},
		{
			name:    "Tsubasa FakeTCP conflicts with the web port",
			inbound: model.Inbound{Port: 2053, Protocol: model.Tsubasa, Settings: `{"server":{"transport":"faketcp"}}`},
			want:    "port 2053 (tcp) already used by this panel's own web listener on *",
		},
		{
			name:    "Tsubasa auto conflicts with the subscription port",
			inbound: model.Inbound{Port: 2096, Protocol: model.Tsubasa, Settings: `{"server":{"transport":"auto"}}`},
			want:    "port 2096 (tcp) already used by this panel's own subscription listener on *",
		},
		{
			name:    "node-hosted inbound binds on another host",
			inbound: model.Inbound{Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers, NodeID: &node},
		},
		{
			name:     "panel and inbound on different addresses",
			settings: map[string]string{"webListen": "127.0.0.2"},
			inbound:  model.Inbound{Listen: "127.0.0.3", Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
		},
		{
			name:     "panel on one address, inbound on every address",
			settings: map[string]string{"webListen": "127.0.0.2"},
			inbound:  model.Inbound{Listen: "0.0.0.0", Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
			want:     "port 2053 (tcp) already used by this panel's own web listener on 127.0.0.2",
		},
		{
			name:    "XUI_PORT moves the web listener off the stored port",
			xuiPort: "9000",
			inbound: model.Inbound{Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
		},
		{
			name:    "XUI_PORT is the port the web listener holds",
			xuiPort: "9000",
			inbound: model.Inbound{Port: 9000, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers},
			want:    "port 9000 (tcp) already used by this panel's own web listener on *",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			t.Setenv("XUI_PORT", tc.xuiPort)
			seedPanelSettings(t, tc.settings)

			conflict, err := (&InboundService{}).checkPortConflict(&tc.inbound, 0)
			if err != nil {
				t.Fatalf("checkPortConflict: %v", err)
			}
			got := ""
			if conflict != nil {
				got = conflict.String()
			}
			if got != tc.want {
				t.Fatalf("conflict = %q, want %q", got, tc.want)
			}
		})
	}
}

// Moving a panel listener onto a socket a local inbound owns breaks the same rule
// from the other side: after the restart one of the two cannot bind.
func TestPanelListenerCannotMoveOntoAnInbound(t *testing.T) {
	seedTunnel := func(t *testing.T, enable bool) {
		t.Helper()
		row := &model.Inbound{
			Tag: "tunnel-443", Remark: "office tunnel", Enable: true, Listen: "0.0.0.0", Port: 443,
			Protocol: model.Tunnel, Settings: `{"address":"10.0.0.2","port":443,"allowedNetwork":"tcp"}`,
		}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatalf("seed inbound: %v", err)
		}
		if !enable {
			if err := database.GetDB().Model(row).Update("enable", false).Error; err != nil {
				t.Fatalf("disable inbound: %v", err)
			}
		}
	}

	t.Run("panel settings: web port", func(t *testing.T) {
		setupConflictDB(t)
		seedTunnel(t, true)
		s := &SettingService{}
		all, err := s.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		all.WebPort = 443
		err = s.UpdateAllSetting(all, SecretClears{})
		want := "the panel's web listener cannot use port 443: it is already used by inbound 'office tunnel' (#1) on *"
		if err == nil || err.Error() != want {
			t.Fatalf("UpdateAllSetting error = %v, want %q", err, want)
		}
		if port, _ := s.GetPort(); port != 2053 {
			t.Fatalf("webPort = %d after a refused save, want 2053", port)
		}
	})

	t.Run("panel settings: subscription port, inbound disabled", func(t *testing.T) {
		setupConflictDB(t)
		seedTunnel(t, false)
		s := &SettingService{}
		all, err := s.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		all.SubPort = 443
		err = s.UpdateAllSetting(all, SecretClears{})
		want := "the panel's subscription listener cannot use port 443: it is already used by inbound 'office tunnel' (#1) on *"
		if err == nil || err.Error() != want {
			t.Fatalf("UpdateAllSetting error = %v, want %q", err, want)
		}
	})

	// Binding the panel to one address of a socket it already shared with a row
	// creates no new collision, so the narrowing is allowed.
	t.Run("cli: narrowing a listener an older row already shares", func(t *testing.T) {
		setupConflictDB(t)
		seedTunnel(t, false)
		seedPanelSettings(t, map[string]string{"webPort": "443"})
		s := &SettingService{}
		if err := s.SetListen("127.0.0.1"); err != nil {
			t.Fatalf("SetListen narrowing the shared socket: %v", err)
		}
		if listen, _ := s.GetListen(); listen != "127.0.0.1" {
			t.Fatalf("webListen = %q, want 127.0.0.1", listen)
		}
	})

	t.Run("cli: port", func(t *testing.T) {
		setupConflictDB(t)
		seedTunnel(t, true)
		s := &SettingService{}
		err := s.SetPort(443)
		want := "the panel's web listener cannot use port 443: it is already used by inbound 'office tunnel' (#1) on *"
		if err == nil || err.Error() != want {
			t.Fatalf("SetPort error = %v, want %q", err, want)
		}
		if port, _ := s.GetPort(); port != 2053 {
			t.Fatalf("webPort = %d after a refused SetPort, want 2053", port)
		}
	})

	t.Run("cli: listen address", func(t *testing.T) {
		setupConflictDB(t)
		seedTunnel(t, true)
		seedPanelSettings(t, map[string]string{"webPort": "443", "webListen": "127.0.0.2"})
		if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", "tunnel-443").
			Update("listen", "127.0.0.1").Error; err != nil {
			t.Fatal(err)
		}
		s := &SettingService{}
		// 127.0.0.1, not another 127/8 address: only Linux can bind those, and SetListen probes.
		err := s.SetListen("127.0.0.1")
		want := "the panel's web listener cannot use port 443: it is already used by inbound 'office tunnel' (#1) on 127.0.0.1"
		if err == nil || err.Error() != want {
			t.Fatalf("SetListen error = %v, want %q", err, want)
		}
	})
}

// A reset is the way back into a panel whose port was forgotten, so it is never
// refused; it has to say which inbounds the default ports now collide with.
func TestResetSettingsReportsInboundsOnTheDefaultPorts(t *testing.T) {
	setupConflictDB(t)
	seedPanelSettings(t, map[string]string{"webPort": "8443", "subPort": "9443"})
	seedInboundConflict(t, "on-sub-port", "", 2096, model.VLESS, rawTCPStream, vlessNoUsers)
	seedInboundConflict(t, "elsewhere", "", 44321, model.VLESS, rawTCPStream, vlessNoUsers)
	disabled := &model.Inbound{Tag: "disabled-on-web-port", Enable: true, Port: 2053, Protocol: model.VLESS, StreamSettings: rawTCPStream, Settings: vlessNoUsers}
	if err := database.GetDB().Create(disabled).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Model(disabled).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	s := &SettingService{}

	before, err := s.PanelListenerCollisions()
	if err != nil || len(before) != 0 {
		t.Fatalf("collisions before the reset = %q, error=%v, want none: the panel is on 8443 and 9443", before, err)
	}
	if err := s.ResetSettings(); err != nil {
		t.Fatalf("ResetSettings: %v", err)
	}
	after, err := s.PanelListenerCollisions()
	if err != nil {
		t.Fatalf("PanelListenerCollisions: %v", err)
	}
	want := []string{"inbound 'on-sub-port' (#1) cannot start: port 2096 (tcp) already used by this panel's own subscription listener on *"}
	if !slices.Equal(after, want) {
		t.Fatalf("collisions after the reset = %q, want %q", after, want)
	}
}

// restoreBackupBytes builds a real panel database in its own folder and returns
// the file an operator would download from Back Up.
func restoreBackupBytes(t *testing.T, settings map[string]string, inbounds ...*model.Inbound) []byte {
	t.Helper()
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	path := config.GetDBPath()
	dbtest.InitDB(t, path)
	useFreeXrayAPIPort(t)
	seedPanelSettings(t, settings)
	for _, ib := range inbounds {
		enable := ib.Enable
		if err := database.GetDB().Create(ib).Error; err != nil {
			t.Fatalf("seed backup inbound: %v", err)
		}
		if !enable {
			if err := database.GetDB().Model(ib).Update("enable", false).Error; err != nil {
				t.Fatalf("disable backup inbound: %v", err)
			}
		}
	}
	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func backupTunnel(enable bool) *model.Inbound {
	return &model.Inbound{
		UserId: 1, Tag: "tunnel-443", Remark: "office tunnel", Enable: enable, Listen: "0.0.0.0", Port: 443,
		Protocol: model.Tunnel, Settings: `{"address":"10.0.0.2","port":443,"allowedNetwork":"tcp"}`,
	}
}

func openUpload(t *testing.T, data []byte) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	upload, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upload.Close() })
	return upload
}

func inboundTagCount(t *testing.T, tag string) int64 {
	t.Helper()
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", tag).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

// Usage waiting for its commit survives a restore that failed, and is dropped by one that replaced the data.
func TestImportDBMarksOnlyARestoreThatReplacedTheData(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	ib := backupTunnel(true)
	ib.Port = freeLoopbackPort(t)
	backup := restoreBackupBytes(t, map[string]string{"webPort": "2053"}, ib)
	setupConflictDB(t)
	sqliteImportTestCore(t)
	before := database.RestoreGeneration()

	// A fallback path that cannot be cleared fails the restore after it closed the database.
	blocked := config.GetDBPath() + ".backup"
	if err := os.MkdirAll(filepath.Join(blocked, "kept"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := (&ServerService{}).ImportDB(openUpload(t, backup), true); err == nil || !strings.Contains(err.Error(), "Error removing existing fallback db file") {
		t.Fatalf("ImportDB error = %v, want the blocked fallback path", err)
	}
	if got := database.RestoreGeneration(); got != before {
		t.Fatalf("a failed restore moved the restore generation from %d to %d", before, got)
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := (&ServerService{}).ImportDB(openUpload(t, backup), true); err != nil {
		t.Fatal(err)
	}
	if got := database.RestoreGeneration(); got != before+1 {
		t.Fatalf("restore generation = %d after a completed restore, want %d", got, before+1)
	}
}

// The backup's tunnel listens where this machine's panel does. Restoring it with
// this machine's settings kept must be refused while the live database is intact.
func TestImportDBRefusesInboundOnThePanelListener(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	const refusal = "Restore refused: inbound 'office tunnel' (#1) in this backup cannot start, " +
		"port 443 (tcp) already used by this panel's own web listener on *. " +
		"Change the inbound's port or the panel's port, then restore again."

	destination := func(t *testing.T) {
		t.Helper()
		setupConflictDB(t)
		sqliteImportTestCore(t)
		seedPanelSettings(t, map[string]string{"webPort": "443"})
		seedInboundConflict(t, "destination-inbound", "", 62002, model.VLESS, rawTCPStream, vlessNoUsers)
	}

	t.Run("kept panel port collides: refused before the swap", func(t *testing.T) {
		backup := restoreBackupBytes(t, map[string]string{"webPort": "2053"}, backupTunnel(true))
		destination(t)

		err := (&ServerService{}).ImportDB(openUpload(t, backup), true)
		if err == nil || err.Error() != refusal {
			t.Fatalf("ImportDB error = %v, want %q", err, refusal)
		}
		if n := inboundTagCount(t, "destination-inbound"); n != 1 {
			t.Fatalf("destination inbound rows = %d, want 1: the live database was replaced", n)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 0 {
			t.Fatalf("backup inbound rows = %d, want 0: the refused backup was imported", n)
		}
		if _, statErr := os.Stat(config.GetDBPath() + ".backup"); !os.IsNotExist(statErr) {
			t.Fatalf("fallback file stat = %v, want not-exist: the live database was moved aside", statErr)
		}
	})

	t.Run("panel port comes from the backup: restored", func(t *testing.T) {
		port := freeLoopbackPort(t)
		ib := backupTunnel(true)
		ib.Port = port
		backup := restoreBackupBytes(t, map[string]string{"webPort": "2053"}, ib)
		destination(t)
		seedPanelSettings(t, map[string]string{"webPort": strconv.Itoa(port)})

		if err := (&ServerService{}).ImportDB(openUpload(t, backup), false); err != nil {
			t.Fatalf("ImportDB without kept settings: %v", err)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 1 {
			t.Fatalf("backup inbound rows = %d, want 1", n)
		}
	})

	// A disabled row binds nothing; enabling it later is what the port check refuses.
	t.Run("colliding inbound is disabled: restored", func(t *testing.T) {
		backup := restoreBackupBytes(t, map[string]string{"webPort": "2053"}, backupTunnel(false))
		destination(t)

		if err := (&ServerService{}).ImportDB(openUpload(t, backup), true); err != nil {
			t.Fatalf("ImportDB with a disabled colliding inbound: %v", err)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 1 {
			t.Fatalf("backup inbound rows = %d, want 1", n)
		}
	})

	// Whether the subscription server runs is carried by the backup, not kept: one
	// that switches it off frees the port this machine's subscription server held.
	t.Run("backup switches the subscription server off: restored", func(t *testing.T) {
		onSubPort := backupTunnel(true)
		onSubPort.Port = 2096
		backup := restoreBackupBytes(t, map[string]string{"subEnable": "false"}, onSubPort)
		destination(t)

		if err := (&ServerService{}).ImportDB(openUpload(t, backup), true); err != nil {
			t.Fatalf("ImportDB with the subscription server switched off: %v", err)
		}
		if n := inboundTagCount(t, "tunnel-443"); n != 1 {
			t.Fatalf("backup inbound rows = %d, want 1", n)
		}
	})

	// The backup's own panel port is the one in force when settings are not kept.
	t.Run("backup collides with its own panel port: refused", func(t *testing.T) {
		backup := restoreBackupBytes(t, map[string]string{"webPort": "443"}, backupTunnel(true))
		destination(t)
		seedPanelSettings(t, map[string]string{"webPort": "8443"})

		err := (&ServerService{}).ImportDB(openUpload(t, backup), false)
		if err == nil || err.Error() != refusal {
			t.Fatalf("ImportDB error = %v, want %q", err, refusal)
		}
	})
}

// A listen IP the host does not own passes a syntax check, then the panel cannot bind
// it on the next start and exits, taking Xray with it (#7719).
const foreignListen = "192.0.2.1" // TEST-NET-1: normally on no interface

func listenBindable(addr string) bool {
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

func needForeignListen(t *testing.T) {
	t.Helper()
	if listenBindable(foreignListen) {
		t.Skip(foreignListen + " is bindable on this host (nonlocal bind), so it cannot stand for a foreign address")
	}
}

// refusedAsForeign checks the error names the listener and keeps the bind error.
func refusedAsForeign(t *testing.T, err error, listener string) {
	t.Helper()
	want := "the panel's " + listener + " cannot listen on " + foreignListen + ": "
	var opErr *net.OpError
	if err == nil || !strings.HasPrefix(err.Error(), want) || !errors.As(err, &opErr) {
		t.Fatalf("error = %v, want prefix %q wrapping the *net.OpError", err, want)
	}
}

func storedSetting(t *testing.T, key string) string {
	t.Helper()
	value, err := (&SettingService{}).getString(key)
	if err != nil {
		t.Fatalf("read %s: %v", key, err)
	}
	return value
}

func TestPanelListenAddressMustBeLocal(t *testing.T) {
	t.Run("panel settings refuse a foreign web or subscription listen IP", func(t *testing.T) {
		needForeignListen(t)
		setupConflictDB(t)
		s := &SettingService{}
		for _, tc := range []struct {
			listener string
			set      func(*entity.AllSetting)
		}{
			{webListenerName, func(a *entity.AllSetting) { a.WebListen = foreignListen }},
			{subListenerName, func(a *entity.AllSetting) { a.SubEnable = true; a.SubListen = foreignListen }},
		} {
			all, err := s.GetAllSetting()
			if err != nil {
				t.Fatalf("GetAllSetting: %v", err)
			}
			tc.set(all)
			refusedAsForeign(t, s.UpdateAllSetting(all, SecretClears{}), tc.listener)
			if web, sub := storedSetting(t, "webListen"), storedSetting(t, "subListen"); web != "" || sub != "" {
				t.Fatalf("after refusing the %s: webListen %q, subListen %q, want both unchanged", tc.listener, web, sub)
			}
		}
	})

	t.Run("cli refuses foreign and malformed addresses without writing", func(t *testing.T) {
		setupConflictDB(t)
		s := &SettingService{}
		if err := s.SetListen("127.0.0.1"); err != nil {
			t.Fatalf("SetListen(127.0.0.1): %v", err)
		}
		err := s.SetListen("not-an-ip")
		if want := `the panel's web listener address "not-an-ip" is not a valid IP`; err == nil || err.Error() != want {
			t.Fatalf("SetListen(not-an-ip) error = %v, want %q", err, want)
		}
		if got := storedSetting(t, "webListen"); got != "127.0.0.1" {
			t.Fatalf("webListen = %q after refusing not-an-ip, want 127.0.0.1", got)
		}
		if listenBindable(foreignListen) {
			t.Log(foreignListen + " is bindable here; skipping the foreign-address refusal")
			return
		}
		refusedAsForeign(t, s.SetListen(foreignListen), webListenerName)
		if got := storedSetting(t, "webListen"); got != "127.0.0.1" {
			t.Fatalf("webListen = %q after refusing %s, want 127.0.0.1", got, foreignListen)
		}
	})

	t.Run("cli accepts local, wildcard and empty addresses", func(t *testing.T) {
		setupConflictDB(t)
		s := &SettingService{}
		accepted := []string{"127.0.0.1", "0.0.0.0", "::", ""}
		if listenBindable("::1") {
			accepted = append(accepted, "::1")
		} else {
			t.Log("IPv6 loopback is not available; skipping ::1")
		}
		for _, good := range accepted {
			if err := s.SetListen(good); err != nil {
				t.Fatalf("SetListen(%q): %v", good, err)
			}
			if got := storedSetting(t, "webListen"); got != good {
				t.Fatalf("webListen = %q, want %q", got, good)
			}
		}
	})

	// The live panel already holds its own port; probing that port would refuse every save.
	t.Run("the panel's own bound port does not count against it", func(t *testing.T) {
		setupConflictDB(t)
		held, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("hold a port: %v", err)
		}
		defer held.Close()
		port := held.Addr().(*net.TCPAddr).Port
		seedPanelSettings(t, map[string]string{"webListen": "127.0.0.1", "webPort": strconv.Itoa(port)})
		s := &SettingService{}
		all, err := s.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
			t.Fatalf("re-saving while the panel holds %d: %v", port, err)
		}
	})

	// A stale address already stored must not block recovery through other settings.
	t.Run("a stale enabled subscription listener does not block unrelated changes", func(t *testing.T) {
		needForeignListen(t)
		setupConflictDB(t)
		seedPanelSettings(t, map[string]string{"webListen": "127.0.0.1", "subEnable": "true", "subListen": foreignListen})
		s := &SettingService{}
		for _, ip := range []string{"", "127.0.0.1"} {
			if err := s.SetListen(ip); err != nil {
				t.Fatalf("SetListen(%q) with a stale subListen: %v", ip, err)
			}
		}
		if err := s.SetPort(2054); err != nil {
			t.Fatalf("SetPort with a stale subListen: %v", err)
		}
		all, err := s.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		all.WebPort = 2055
		if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
			t.Fatalf("unrelated save with a stale subListen: %v", err)
		}
		if got := storedSetting(t, "subListen"); got != foreignListen {
			t.Fatalf("subListen = %q, want the stale value kept, never cleared or widened", got)
		}
		all.SubListen = ""
		if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
			t.Fatalf("correcting subListen: %v", err)
		}
		if got := storedSetting(t, "subListen"); got != "" {
			t.Fatalf("subListen = %q after correcting it, want empty", got)
		}
	})

	t.Run("enabling a subscription on a foreign address is refused before saving", func(t *testing.T) {
		needForeignListen(t)
		setupConflictDB(t)
		seedPanelSettings(t, map[string]string{"subEnable": "false", "subListen": foreignListen})
		s := &SettingService{}
		all, err := s.GetAllSetting()
		if err != nil {
			t.Fatalf("GetAllSetting: %v", err)
		}
		all.SubEnable = true
		refusedAsForeign(t, s.UpdateAllSetting(all, SecretClears{}), subListenerName)
		if got := storedSetting(t, "subEnable"); got != "false" {
			t.Fatalf("subEnable = %q after the refusal, want false", got)
		}
	})
}

// The settings page refuses a port outside 1-65535, but the CLI stored one and the
// panel then failed to start on it ("address 70000: invalid port").
func TestSetPortRefusesOutOfRange(t *testing.T) {
	setupConflictDB(t)
	s := &SettingService{}
	if err := s.SetPort(2054); err != nil {
		t.Fatalf("SetPort(2054): %v", err)
	}
	for _, bad := range []int{0, -1, 65536, 70000} {
		err := s.SetPort(bad)
		if want := "web port " + strconv.Itoa(bad) + " is not a valid port: use 1-65535"; err == nil || err.Error() != want {
			t.Fatalf("SetPort(%d) error = %v, want %q", bad, err, want)
		}
		if port, _ := s.GetPort(); port != 2054 {
			t.Fatalf("webPort = %d after refusing %d, want 2054", port, bad)
		}
	}
	for _, good := range []int{1, 65535} {
		if err := s.SetPort(good); err != nil {
			t.Fatalf("SetPort(%d): %v", good, err)
		}
	}
}

func TestPanelListenerCannotMoveOntoTsubasaTCP(t *testing.T) {
	setupConflictDB(t)
	const port = 41050
	row := &model.Inbound{
		Protocol: model.Tsubasa, Tag: "tsubasa-reserved", Port: port,
		Enable: false, Settings: `{"server":{"transport":"udp"}}`,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
	next := []panelListener{{name: webListenerName, bind: bindAddr{listen: "127.0.0.1"}, port: port}}
	for _, mode := range []string{"udp", "faketcp", "auto", "invalid"} {
		if err := database.GetDB().Model(row).Update("settings", `{"server":{"transport":"`+mode+`"}}`).Error; err != nil {
			t.Fatal(err)
		}
		err := checkPanelListenersFreeFrom(database.GetDB(), nil, next)
		if (mode == "udp" && err != nil) || (mode != "udp" && err == nil) {
			t.Fatalf("mode %s: %v", mode, err)
		}
	}
}

func TestPanelListenerCannotMoveOntoTsubasaRange(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	row := &model.Inbound{Protocol: model.Tsubasa, Tag: "range", Port: 43100, Enable: false, Settings: `{"server":{"transport":"auto","portEnd":43107}}`}
	if err := db.Create(row).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(row).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	listener := func(name string, port int) panelListener {
		return panelListener{name: name, port: port, bind: bindAddr{listen: "127.0.0.1"}}
	}
	current := []panelListener{listener(webListenerName, 43101)}
	for _, tc := range []struct {
		name string
		next []panelListener
		want bool
	}{
		{"outside", []panelListener{listener(webListenerName, 43108)}, false},
		{"interior", []panelListener{listener(webListenerName, 43104)}, true},
		{"unchanged", current, false},
		{"additional subscription", []panelListener{current[0], listener(subListenerName, 43106)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkPanelListenersFreeFrom(db, current, tc.next)
			if (err != nil) != tc.want {
				t.Fatalf("err=%v want conflict=%t", err, tc.want)
			}
		})
	}
	// Stored collision diagnostics must report the actual interior port.
	if err := db.Model(row).Update("enable", true).Error; err != nil {
		t.Fatal(err)
	}
	seedPanelSettings(t, map[string]string{"webPort": "43104"})
	collisions, err := (&SettingService{}).PanelListenerCollisions()
	if err != nil || len(collisions) != 1 || !strings.Contains(collisions[0], "43104") {
		t.Fatalf("collisions=%v err=%v", collisions, err)
	}
}
