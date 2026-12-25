package xray

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const executableIdentityChildEnv = "XUI_EXEC_IDENTITY_CHILD_HELPER"

// TestExecutableIdentityChild runs as a deterministic helper process for identity tests.
func TestExecutableIdentityChild(t *testing.T) {
	if os.Getenv(executableIdentityChildEnv) != "1" {
		return
	}
	if _, err := os.Stdout.Write([]byte("ready\n")); err != nil {
		os.Exit(2)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func startIdentityHelperChild(t *testing.T, proc *Process, binPath string) func() {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderr lockedBuffer
	cmd := exec.Command(binPath, "-test.run=^TestExecutableIdentityChild$")
	cmd.Env = append(os.Environ(), executableIdentityChildEnv+"=1")
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = &stderr

	if err := proc.startCommand(cmd); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		t.Fatalf("start helper child %s: %v", binPath, err)
	}
	_ = stdinR.Close()
	_ = stdoutW.Close()

	var stopOnce sync.Once
	cleanup := func() {
		stopOnce.Do(func() {
			_ = stdinW.Close()
			_ = proc.Stop()
			_ = stdoutR.Close()
		})
	}
	t.Cleanup(cleanup)

	readyCh := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stdoutR)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "ready" {
				readyCh <- "ready"
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil {
			readyCh <- scanErr.Error()
			return
		}
		readyCh <- "eof"
	}()

	select {
	case msg := <-readyCh:
		if msg != "ready" {
			proc.mu.RLock()
			state := proc.processState
			proc.mu.RUnlock()
			t.Fatalf("helper child %s failed before ready (%s): running=%v state=%v err=%v stderr=%q",
				binPath, msg, proc.IsRunning(), state, proc.GetErr(), strings.TrimSpace(stderr.String()))
		}
	case <-time.After(10 * time.Second):
		proc.mu.RLock()
		state := proc.processState
		proc.mu.RUnlock()
		t.Fatalf("helper child %s timed out waiting for ready: running=%v state=%v err=%v stderr=%q",
			binPath, proc.IsRunning(), state, proc.GetErr(), strings.TrimSpace(stderr.String()))
	}
	return cleanup
}

func TestExecutableDigestFromFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.bin")
	payload := []byte("xray-executable-bytes")
	if err := os.WriteFile(file, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(payload)
	want := "sha256:" + hex.EncodeToString(sum[:])
	if got := executableDigestFromFile(file); got != want {
		t.Fatalf("executableDigestFromFile = %q, want %q", got, want)
	}
	if got := executableDigestFromFile(filepath.Join(dir, "missing")); got != "" {
		t.Fatalf("missing file digest = %q, want empty", got)
	}
	if got := executableDigestFromFile(dir); got != "" {
		t.Fatalf("directory digest = %q, want empty", got)
	}
}

func TestProcessExecutableIdentityLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe executable identity is Linux-only")
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	origBytes, err := os.ReadFile(selfExe)
	if err != nil {
		t.Fatalf("read test executable: %v", err)
	}

	dir := t.TempDir()
	binPath := filepath.Join(dir, "child-bin")
	if err := os.WriteFile(binPath, origBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	sum1 := sha256.Sum256(origBytes)
	want1 := "sha256:" + hex.EncodeToString(sum1[:])

	proc := NewProcess(nil)
	if got := proc.ExecutableIdentity(); got != "" {
		t.Fatalf("unstarted process identity = %q, want empty", got)
	}
	stopChild1 := startIdentityHelperChild(t, proc, binPath)

	if got := proc.ExecutableIdentity(); got != want1 {
		t.Fatalf("running child identity = %q, want %q", got, want1)
	}

	// Replace the on-disk path while child 1 still runs: /proc/<pid>/exe must
	// keep identifying child 1's original launched executable bytes.
	altBytes := append(append([]byte(nil), origBytes...), 0x00)
	altPath := filepath.Join(dir, "child-bin-next")
	if err := os.WriteFile(altPath, altBytes, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(altPath, binPath); err != nil {
		t.Fatal(err)
	}
	sum2 := sha256.Sum256(altBytes)
	want2 := "sha256:" + hex.EncodeToString(sum2[:])
	if want2 == want1 {
		t.Fatal("replacement binary did not change digest")
	}
	if got := runningExecutableIdentity(proc.PID()); got != want1 {
		t.Fatalf("live /proc/<pid>/exe after on-disk replace = %q, want original %q", got, want1)
	}
	if got := proc.ExecutableIdentity(); got != want1 {
		t.Fatalf("cached identity after on-disk replace = %q, want original %q", got, want1)
	}

	stopChild1()
	if got := proc.ExecutableIdentity(); got != "" {
		t.Fatalf("stopped process returned stale identity %q, want empty", got)
	}

	// Relaunching the same Process object must reset its cache and hash child 2.
	stopChild2 := startIdentityHelperChild(t, proc, binPath)
	defer stopChild2()
	if got := proc.ExecutableIdentity(); got != want2 {
		t.Fatalf("relaunched child identity = %q, want %q", got, want2)
	}
}

func TestProcessExecutableIdentityNegativeCacheAndExitRace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("/proc/<pid>/exe executable identity is Linux-only")
	}
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}

	t.Run("caches negative result per launch", func(t *testing.T) {
		var calls atomic.Int32
		prev := readRunningExecutableIdentity
		readRunningExecutableIdentity = func(int) string {
			calls.Add(1)
			return ""
		}
		t.Cleanup(func() { readRunningExecutableIdentity = prev })

		proc := NewProcess(nil)
		startIdentityHelperChild(t, proc, selfExe)

		for range 3 {
			if got := proc.ExecutableIdentity(); got != "" {
				t.Fatalf("identity = %q, want empty", got)
			}
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("identity lookup calls = %d, want 1 (negative cache)", got)
		}
	})

	t.Run("rejects result when child exits during read", func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		prev := readRunningExecutableIdentity
		readRunningExecutableIdentity = func(int) string {
			close(entered)
			<-release
			return "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		}
		t.Cleanup(func() { readRunningExecutableIdentity = prev })

		proc := NewProcess(nil)
		stopChild := startIdentityHelperChild(t, proc, selfExe)

		result := make(chan string, 1)
		go func() { result <- proc.ExecutableIdentity() }()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("identity reader did not start")
		}
		stopChild()
		close(release)

		if got := <-result; got != "" {
			t.Fatalf("identity after child exit during read = %q, want empty", got)
		}
		if got := proc.ExecutableIdentity(); got != "" {
			t.Fatalf("post-exit cached identity = %q, want empty", got)
		}
	})
}

func TestExecutableIdentityForPathAndProbeVersion(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "xray-probe")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if _, err := ExecutableIdentityForPath(bin); err == nil {
		t.Fatal("missing binary unexpectedly returned an identity")
	}
	if _, err := ExecutableIdentityForPath(dir); err == nil {
		t.Fatal("directory unexpectedly returned an identity")
	}

	buildProbe := func(out string) {
		t.Helper()
		src := filepath.Join(t.TempDir(), "main.go")
		code := `package main
import (
	"fmt"
	"os"
)
func main() {
	if len(os.Args) == 2 && os.Args[1] == "-version" {
		if out := os.Getenv("TEST_PROBE_OUT"); out != "" {
			fmt.Print(out)
			return
		}
		fmt.Println("Xray 26.10.21 (test)")
		return
	}
	os.Exit(1)
}
`
		if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("go", "build", "-o", out, src)
		if outBytes, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build probe helper: %v: %s", err, outBytes)
		}
	}

	buildProbe(bin)
	queryPath := bin
	if runtime.GOOS == "windows" {
		queryPath = strings.TrimSuffix(bin, ".exe")
	}
	id1, err := ExecutableIdentityForPath(queryPath)
	if err != nil || !strings.HasPrefix(id1, "sha256:") {
		t.Fatalf("ExecutableIdentityForPath = %q, %v; want sha256 identity", id1, err)
	}

	ver, err := ProbeVersion(context.Background(), queryPath)
	if err != nil || ver != "26.10.21" {
		t.Fatalf("ProbeVersion = %q, %v; want 26.10.21", ver, err)
	}

	t.Setenv("TEST_PROBE_OUT", "single-token\n")
	if _, err := ProbeVersion(context.Background(), queryPath); err == nil {
		t.Fatal("malformed -version output unexpectedly succeeded")
	}
	t.Setenv("TEST_PROBE_OUT", "")

	other := filepath.Join(dir, "other-file")
	if err := os.WriteFile(other, []byte(fmt.Sprintf("different-%d", time.Now().UnixNano())), 0o600); err != nil {
		t.Fatal(err)
	}
	id2, err := ExecutableIdentityForPath(other)
	if err != nil || id2 == id1 {
		t.Fatalf("replacement identity = %q, %v; want distinct from %q", id2, err, id1)
	}
}
