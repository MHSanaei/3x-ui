package xray

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestRefreshVersionTimesOut(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}

	dir := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", dir)
	binaryPath := filepath.Join(dir, GetBinaryName())
	if err := os.WriteFile(binaryPath, []byte("#!/bin/sh\nexec sleep 1\n"), 0o700); err != nil {
		t.Fatalf("write xray fixture: %v", err)
	}

	previousTimeout := xrayVersionTimeout
	xrayVersionTimeout = 20 * time.Millisecond
	t.Cleanup(func() { xrayVersionTimeout = previousTimeout })

	p := newProcess(&Config{})
	started := time.Now()
	p.refreshVersion()
	elapsed := time.Since(started)
	if elapsed < xrayVersionTimeout {
		t.Fatalf("refreshVersion duration = %s, want at least %s", elapsed, xrayVersionTimeout)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("refreshVersion duration = %s, want under 500ms", elapsed)
	}
	if got := p.GetXrayVersion(); got != "Unknown" {
		t.Fatalf("version = %q, want Unknown", got)
	}
}

func TestProbeVersionFollowsReplacementAndTransientFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "xray")
	install := func(version string) {
		t.Helper()
		staged := binary + ".staged"
		script := fmt.Sprintf("#!/bin/sh\necho 'Xray %s (fake)'\n", version)
		if err := os.WriteFile(staged, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, binary); err != nil {
			t.Fatal(err)
		}
	}

	install("26.10.21")
	ver, snap, err := ProbeVersion(context.Background(), binary)
	if err != nil || ver != "26.10.21" || !snap.MatchesCurrent() {
		t.Fatalf("ProbeVersion = (%q, match=%v, err=%v), want 26.10.21 matching", ver, snap.MatchesCurrent(), err)
	}
	install("26.12.22")
	if snap.MatchesCurrent() {
		t.Fatal("previous snapshot still matched after atomic binary replacement")
	}
	if ver, _, err := ProbeVersion(context.Background(), binary); err != nil || ver != "26.12.22" {
		t.Fatalf("ProbeVersion after replacement = (%q, %v), want 26.12.22", ver, err)
	}

	// Transient failure is not cached: the same binary answers once ready.
	ready := filepath.Join(dir, "ready")
	flaky := filepath.Join(dir, "xray-flaky")
	script := fmt.Sprintf("#!/bin/sh\n[ -f %q ] || exit 1\necho 'Xray 26.10.21 (fake)'\n", ready)
	if err := os.WriteFile(flaky, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ProbeVersion(context.Background(), flaky); err == nil {
		t.Fatal("ProbeVersion succeeded before fixture was ready")
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if ver, _, err := ProbeVersion(context.Background(), flaky); err != nil || ver != "26.10.21" {
		t.Fatalf("ProbeVersion once ready = (%q, %v), want 26.10.21", ver, err)
	}
}

func TestProcessConfigSnapshotsAreRaceSafe(t *testing.T) {
	p := NewProcess(&Config{})
	first := &Config{}
	second := &Config{}
	var wg sync.WaitGroup

	wg.Go(func() {
		for range 1000 {
			p.SetConfig(first)
			p.SetConfig(second)
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				if p.GetConfig() == nil {
					t.Error("config = nil")
				}
			}
		})
	}
	wg.Wait()
}

func TestResolveExecutablePathAndSnapshot(t *testing.T) {
	if _, _, err := ResolveExecutablePath(""); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty path err = %v, want os.ErrNotExist", err)
	}

	dir := t.TempDir()
	missing := filepath.Join(dir, "missing-xray")
	if _, _, err := ResolveExecutablePath(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing path err = %v, want os.ErrNotExist", err)
	}
	if _, _, err := ResolveExecutablePath(dir); !errors.Is(err, ErrExecutableNotRegular) {
		t.Fatalf("directory err = %v, want ErrExecutableNotRegular", err)
	}

	bin := filepath.Join(dir, "xray-bin")
	if err := os.WriteFile(bin, []byte("v1-payload"), 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(bin, stamp, stamp); err != nil {
		t.Fatal(err)
	}

	snap, err := SnapshotExecutable(bin)
	if err != nil {
		t.Fatalf("SnapshotExecutable: %v", err)
	}
	if snap.Path != bin || !snap.MatchesCurrent() {
		t.Fatalf("initial snapshot did not match current file (path=%q)", snap.Path)
	}

	// Replace atomically with identical size and mtime on Unix, or distinct size cross-platform.
	replacement := filepath.Join(dir, "xray-bin.next")
	payload := "v2-payload"
	if runtime.GOOS == "windows" {
		payload = "v2-payload-longer"
	}
	if err := os.WriteFile(replacement, []byte(payload), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, bin); err != nil {
		t.Fatal(err)
	}
	if snap.MatchesCurrent() {
		t.Fatal("snapshot still matched after replacing the binary")
	}

	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if snap.MatchesCurrent() {
		t.Fatal("snapshot still matched after removing the binary")
	}

	if runtime.GOOS == "windows" {
		exeBase := filepath.Join(dir, "xray-win")
		exePath := exeBase + ".exe"
		if err := os.WriteFile(exePath, []byte("exe-v1"), 0o700); err != nil {
			t.Fatal(err)
		}
		exeSnap, err := SnapshotExecutable(exeBase)
		if err != nil {
			t.Fatalf("SnapshotExecutable(.exe fallback): %v", err)
		}
		if exeSnap.Path != exePath || !exeSnap.MatchesCurrent() {
			t.Fatalf("resolved path = %q, want %q", exeSnap.Path, exePath)
		}
		if err := os.WriteFile(exePath, []byte("exe-v2-changed"), 0o700); err != nil {
			t.Fatal(err)
		}
		if exeSnap.MatchesCurrent() {
			t.Fatal(".exe snapshot still matched after replacement")
		}
	}
}

func TestParseVersionOutput(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"standard", "Xray 26.10.21 (Xray, Penetrates Everything.) Custom\n", "26.10.21"},
		{"crlf", "\r\nXray 26.12.22 (Xray, Penetrates Everything.)\r\nline2\r\n", "26.12.22"},
		{"case-insensitive", "xray 26.6.27\n", "26.6.27"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseVersionOutput([]byte(tc.raw))
			if err != nil {
				t.Fatalf("parseVersionOutput(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("parseVersionOutput(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
	for _, bad := range []string{"", "   \n", "Xray\n", "v2ray 5.0.0\n", "error: invalid flag\n"} {
		if got, err := parseVersionOutput([]byte(bad)); !errors.Is(err, ErrUnrecognizedVersionOutput) {
			t.Fatalf("parseVersionOutput(%q) = (%q, %v), want ErrUnrecognizedVersionOutput", bad, got, err)
		}
	}
}

func TestProbeVersionContracts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}

	dir := t.TempDir()

	t.Run("valid binary", func(t *testing.T) {
		bin := filepath.Join(dir, "xray-valid")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'Xray 26.10.21 (fake)'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		ver, snap, err := ProbeVersion(context.Background(), bin)
		if err != nil {
			t.Fatalf("ProbeVersion: %v", err)
		}
		if ver != "26.10.21" || !snap.MatchesCurrent() {
			t.Fatalf("ProbeVersion = (%q, matches=%v), want 26.10.21 matching", ver, snap.MatchesCurrent())
		}
	})

	t.Run("timeout", func(t *testing.T) {
		bin := filepath.Join(dir, "xray-slow")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		prev := xrayVersionTimeout
		xrayVersionTimeout = 20 * time.Millisecond
		t.Cleanup(func() { xrayVersionTimeout = prev })

		if _, _, err := ProbeVersion(context.Background(), bin); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("unrecognized output", func(t *testing.T) {
		bin := filepath.Join(dir, "xray-weird")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'custom-core 1.0'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ProbeVersion(context.Background(), bin); !errors.Is(err, ErrUnrecognizedVersionOutput) {
			t.Fatalf("unrecognized err = %v, want ErrUnrecognizedVersionOutput", err)
		}
	})

	t.Run("mid-probe atomic swap", func(t *testing.T) {
		bin := filepath.Join(dir, "xray-swap")
		next := filepath.Join(dir, "xray-swap-next")
		script := fmt.Sprintf("#!/bin/sh\nmv %q %q\necho 'Xray 26.10.21 (fake)'\n", next, bin)
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(next, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		stamp := time.Unix(1700000100, 0)
		if err := os.Chtimes(bin, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(next, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ProbeVersion(context.Background(), bin); !errors.Is(err, ErrExecutableChanged) {
			t.Fatalf("mid-probe swap err = %v, want ErrExecutableChanged", err)
		}
	})
}

func TestCheckConfigContextCancelAndDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}

	dir := t.TempDir()
	bin := filepath.Join(dir, "xray-slow-check")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 10\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("deadline exceeded cleans temp config", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		err := CheckConfigContext(ctx, bin, &Config{})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("CheckConfigContext err = %v, want context.DeadlineExceeded", err)
		}
		leftovers, err := filepath.Glob(filepath.Join(dir, ".config-check-*.json"))
		if err != nil || len(leftovers) > 0 {
			t.Fatalf("leftover temp configs = %v (err %v)", leftovers, err)
		}
	})

	t.Run("canceled context aborts check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		err := CheckConfigContext(ctx, bin, &Config{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckConfigContext err = %v, want context.Canceled", err)
		}
	})
}
