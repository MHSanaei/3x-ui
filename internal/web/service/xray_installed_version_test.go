package service

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// installCore replaces the core on disk the way an update does.
func installCore(t *testing.T, binary, script string) {
	t.Helper()
	if err := os.WriteFile(binary+".staged", []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(binary+".staged", binary); err != nil {
		t.Fatal(err)
	}
}

// The overview hid the version, and with it the switch to another one, while Xray failed to start.
func TestXrayVersionWithoutARunningCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake cores are shell scripts")
	}
	binFolder := t.TempDir()
	t.Setenv("XUI_BIN_FOLDER", binFolder)
	t.Cleanup(SetXrayProcessForTest(nil))
	binary, runs := filepath.Join(binFolder, xray.GetBinaryName()), filepath.Join(t.TempDir(), "runs")

	for _, installed := range []string{"26.6.27", "26.7.1"} {
		_ = os.Remove(runs)
		installCore(t, binary, fmt.Sprintf("#!/bin/sh\necho run >> %q\necho 'Xray %s (fake)'\n", runs, installed))
		for range 3 {
			if got := (&XrayService{}).GetXrayVersion(); got != installed {
				t.Fatalf("version = %q, want the installed %q", got, installed)
			}
		}
		// The status page asks every two seconds.
		if ran, _ := os.ReadFile(runs); strings.Count(string(ran), "run") != 1 {
			t.Errorf("three questions ran the core %d times, want once", strings.Count(string(ran), "run"))
		}
	}
}
