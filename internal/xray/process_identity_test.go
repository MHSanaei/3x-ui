package xray

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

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
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep binary unavailable")
	}
	origBytes, err := os.ReadFile(sleepBin)
	if err != nil {
		t.Fatal(err)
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
	if err := proc.startCommand(exec.Command(binPath, "30")); err != nil {
		t.Fatalf("start child 1: %v", err)
	}
	t.Cleanup(func() { _ = proc.Stop() })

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

	if err := proc.Stop(); err != nil {
		t.Fatalf("stop child 1: %v", err)
	}
	if got := proc.ExecutableIdentity(); got != "" {
		t.Fatalf("stopped process returned stale identity %q, want empty", got)
	}

	// Relaunching the same Process object must reset its cache and hash child 2.
	if err := proc.startCommand(exec.Command(binPath, "30")); err != nil {
		t.Fatalf("start child 2: %v", err)
	}
	if got := proc.ExecutableIdentity(); got != want2 {
		t.Fatalf("relaunched child identity = %q, want %q", got, want2)
	}
}

func TestProcessExecutableIdentityNegativeCacheAndExitRace(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses sleep child on Linux")
	}
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep binary unavailable")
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
		if err := proc.startCommand(exec.Command(sleepBin, "30")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = proc.Stop() })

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
		if err := proc.startCommand(exec.Command(sleepBin, "30")); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = proc.Stop() })

		result := make(chan string, 1)
		go func() { result <- proc.ExecutableIdentity() }()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("identity reader did not start")
		}
		if err := proc.Stop(); err != nil {
			t.Fatal(err)
		}
		close(release)

		if got := <-result; got != "" {
			t.Fatalf("identity after child exit during read = %q, want empty", got)
		}
		if got := proc.ExecutableIdentity(); got != "" {
			t.Fatalf("post-exit cached identity = %q, want empty", got)
		}
	})
}
