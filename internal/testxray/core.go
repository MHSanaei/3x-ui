// Package testxray supplies a stand-in core for lifecycle tests that binds configured
// listeners and serves the read-only Xray StatsService API.
package testxray

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
)

var (
	fakeBinOnce sync.Once
	fakeBinPath string
	fakeBinErr  error
)

// FakeCoreBinary compiles and caches the stand-in test Xray binary once per test process.
func FakeCoreBinary() (string, error) {
	fakeBinOnce.Do(func() {
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			fakeBinErr = fmt.Errorf("resolve testxray package path")
			return
		}
		srcDir := filepath.Join(filepath.Dir(file), "fakecore")
		binName := fmt.Sprintf("3x-ui-testxray-%d", os.Getpid())
		if runtime.GOOS == "windows" {
			binName += ".exe"
		}
		out := filepath.Join(os.TempDir(), binName)
		cmd := exec.CommandContext(context.Background(), "go", "build", "-o", out, srcDir)
		cmd.Dir = filepath.Dir(file)
		if combined, err := cmd.CombinedOutput(); err != nil {
			fakeBinErr = fmt.Errorf("build testxray fakecore: %w: %s", err, string(combined))
			return
		}
		fakeBinPath = out
	})
	return fakeBinPath, fakeBinErr
}

// CoreScript handles only the command lines the panel uses to run a core. It exits 99
// on any other, so a changed invocation fails the test.
func CoreScript(version string, acceptsConfig bool) string {
	return CoreScriptWithPreStart(version, acceptsConfig, "")
}

// CoreScriptWithPreStart injects shell commands right before launching the stand-in core.
func CoreScriptWithPreStart(version string, acceptsConfig bool, preStart string) string {
	check := "exit 0"
	if !acceptsConfig {
		check = "echo 'Failed to start: fake core refuses this config'; exit 23"
	}
	return coreScript(version, check, preStart)
}

// CoreScriptRequiringAsset refuses every config while asset is missing next to the core,
// as a core before 26.10.31 does for each geodata asset its config lists.
func CoreScriptRequiringAsset(version, asset string) string {
	check := fmt.Sprintf("[ -f \"$(dirname \"$0\")/%s\" ] || { echo 'Failed to start: invalid geodata asset file: %s'; exit 23; }; exit 0", asset, asset)
	return coreScript(version, check, "")
}

func coreScript(version, check, preStart string) string {
	runCmd := "exec sleep 60"
	if bin, err := FakeCoreBinary(); err == nil && bin != "" {
		runCmd = fmt.Sprintf("exec %q -c \"$2\"", bin)
	}
	if preStart != "" {
		runCmd = preStart + "; " + runCmd
	}
	return "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"-version) echo 'Xray " + version + " (fake)' ;;\n" +
		"'run -test -c '*) [ \"$4\" = \"stdin:\" ] || [ -s \"$4\" ] || exit 98; " + check + " ;;\n" +
		"'-c '*) " + runCmd + " ;;\n" +
		"*) exit 99 ;;\n" +
		"esac\n"
}
