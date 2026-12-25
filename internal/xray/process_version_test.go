package xray

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestBinaryVersionFollowsTheFileAtThePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "xray")
	runs := filepath.Join(dir, "runs")
	install := func(version string) {
		t.Helper()
		staged := binary + ".staged"
		script := fmt.Sprintf("#!/bin/sh\necho run >> %q\necho 'Xray %s (fake)'\n", runs, version)
		if err := os.WriteFile(staged, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(staged, binary); err != nil {
			t.Fatal(err)
		}
	}

	install("26.10.21")
	for range 2 {
		if got := BinaryVersion(binary); got != "26.10.21" {
			t.Fatalf("BinaryVersion = %q, want 26.10.21", got)
		}
	}
	ran, err := os.ReadFile(runs)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(ran), "run"); got != 1 {
		t.Fatalf("an unchanged core was run %d times, want 1", got)
	}

	install("26.12.22")
	if got := BinaryVersion(binary); got != "26.12.22" {
		t.Fatalf("BinaryVersion = %q after the core was replaced, want 26.12.22", got)
	}
}

func TestBinaryVersionAsksAgainAfterACoreGaveNoAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	dir := t.TempDir()
	binary := filepath.Join(dir, "xray")
	ready := filepath.Join(dir, "ready")
	script := fmt.Sprintf("#!/bin/sh\n[ -f %q ] || exit 1\necho 'Xray 26.10.21 (fake)'\n", ready)
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	if got := BinaryVersion(binary); got != "" {
		t.Fatalf("BinaryVersion = %q from a core that failed, want none", got)
	}
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := BinaryVersion(binary); got != "26.10.21" {
		t.Fatalf("BinaryVersion = %q once the same core answers, want 26.10.21", got)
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
