//go:build !windows

package xray

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	psprocess "github.com/shirou/gopsutil/v4/process"

	_ "github.com/mhsanaei/3x-ui/v3/internal/testxray"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

// installTestCore makes dir/bin hold a core that keeps its own path as argv[0], as Xray does.
func installTestCore(t *testing.T, dir string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir, "bin", GetBinaryName())); err != nil {
		t.Fatal(err)
	}
}

// newPanelFolder runs the test from a folder laid out like an installed panel.
func newPanelFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XUI_BIN_FOLDER", "bin")
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	t.Setenv("TESTXRAY_ACT_AS_CORE", "1")
	installTestCore(t, dir)
	return dir
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func apiConfig(port int) *Config {
	return &Config{
		API:            json_util.RawMessage(`{"tag":"api"}`),
		InboundConfigs: []InboundConfig{{Tag: "api", Listen: json_util.RawMessage(`"127.0.0.1"`), Port: port, Protocol: "tunnel"}},
	}
}

func writeCoreConfig(t *testing.T, path string, port int) {
	t.Helper()
	data, err := json.Marshal(apiConfig(port))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func coreAlive(pid int) bool {
	status, err := (&psprocess.Process{Pid: int32(pid)}).Status()
	return err == nil && !slices.Contains(status, psprocess.Zombie)
}

func waitListening(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("nothing listens on port %d", port)
}

// runCoreFromShell starts a core as a shell's child. The core is orphaned when the shell
// ends at once, and keeps a living parent when the shell waits for it.
func runCoreFromShell(t *testing.T, dir string, parentLives bool, configPath string) int {
	t.Helper()
	script := `cd "$1" && { "$2" -c "$3" >/dev/null 2>&1 & echo $! >"$4"; }`
	if parentLives {
		script += "; wait"
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	shell := exec.Command("sh", "-c", script, "sh", dir, GetBinaryPath(), configPath, pidFile)
	if err := shell.Start(); err != nil {
		t.Fatal(err)
	}
	if !parentLives {
		if err := shell.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	pid := 0
	for deadline := time.Now().Add(5 * time.Second); pid == 0 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		data, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(data)))
	}
	if pid == 0 {
		t.Fatal("the shell reported no core")
	}
	t.Cleanup(func() {
		if coreAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if parentLives {
			_ = shell.Wait()
		}
	})
	return pid
}

func TestStartReplacesTheCoreAKilledPanelLeft(t *testing.T) {
	dir := newPanelFolder(t)
	port := freeTCPPort(t)
	writeCoreConfig(t, GetConfigPath(), port)
	leftover := runCoreFromShell(t, dir, false, GetConfigPath())
	waitListening(t, port)

	p := NewProcess(apiConfig(port))
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	if coreAlive(leftover) {
		t.Errorf("the leftover core %d still runs", leftover)
	}
	waitListening(t, port)
	if !p.IsRunning() {
		t.Fatalf("the new core did not stay up: %s", p.GetResult())
	}
}

func TestStartLeavesForeignCoresRunning(t *testing.T) {
	for name, tc := range map[string]struct {
		parentLives bool
		otherFolder bool
		config      string
	}{
		"core of a panel that still runs":  {parentLives: true, config: "bin/config.json"},
		"core started with another config": {config: "bin/own.json"},
		"core of a panel in another place": {otherFolder: true, config: "bin/config.json"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newPanelFolder(t)
			home := dir
			if tc.otherFolder {
				home = t.TempDir()
				installTestCore(t, home)
			}
			port := freeTCPPort(t)
			writeCoreConfig(t, filepath.Join(home, tc.config), port)
			foreign := runCoreFromShell(t, home, tc.parentLives, tc.config)
			waitListening(t, port)

			p := NewProcess(apiConfig(freeTCPPort(t)))
			if err := p.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = p.Stop() })
			if !coreAlive(foreign) {
				t.Fatalf("core %d is not this panel's leftover, but it was stopped", foreign)
			}
		})
	}
}
