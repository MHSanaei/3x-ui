package testxray_test

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/testxray"
)

// Catches a stand-in core that is built into TempDir and never removed (27 MB per test
// process), and a core script that no longer starts anything.
func TestCoreScriptStartsTheStandInCoreAndLeavesTempDirEmpty(t *testing.T) {
	work := t.TempDir()
	tmp := t.TempDir()
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, tmp)
	}

	script := testxray.CoreScript("26.10.21", true)
	if runtime.GOOS != "windows" {
		runCoreUntilListening(t, work, script)
	}

	left, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("read TempDir: %v", err)
	}
	for _, entry := range left {
		t.Errorf("left in TempDir: %s", entry.Name())
	}
}

func runCoreUntilListening(t *testing.T, dir, script string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	addr := ln.Addr().String()
	_ = ln.Close()

	scriptPath := filepath.Join(dir, "core.sh")
	cfgPath := filepath.Join(dir, "config.json")
	cfg := fmt.Sprintf(`{"inbounds":[{"tag":"in","listen":"127.0.0.1","port":%d,"protocol":"socks"}]}`, port)
	for path, body := range map[string]string{scriptPath: script, cfgPath: cfg} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	var output bytes.Buffer
	cmd := exec.Command("/bin/sh", scriptPath, "-c", cfgPath)
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("start the core script: %v", err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			_ = conn.Close()
			return
		}
		select {
		case <-done:
			t.Fatalf("the core exited before it listened: %v\n%s", waitErr, output.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	_ = cmd.Process.Kill()
	<-done
	t.Fatalf("the core never listened on %s\n%s", addr, output.String())
}
