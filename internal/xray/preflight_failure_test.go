package xray

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/openvpn"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

func fakeCore(t *testing.T, script string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	core := filepath.Join(t.TempDir(), "xray")
	if err := os.WriteFile(core, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return core
}

// Each way a config test can fail gets its own text, and none of them repeats what the core
// printed or where it is installed.
func TestPreflightConfigCategories(t *testing.T) {
	const leak = "canary-secret"
	refuse := "echo 'uuid=" + leak + "'; echo 'password=" + leak + "' >&2; exit 23"
	for _, tc := range []struct {
		name string
		core func(t *testing.T) string
		cfg  *Config
		want ConfigTestCategory
		text string
	}{
		{
			name: "a config that is not JSON", core: func(t *testing.T) string { return fakeCore(t, "exit 0") },
			cfg:  &Config{RouterConfig: json_util.RawMessage("{invalid")},
			want: ConfigTestPreparation, text: "the candidate could not be written out for the config test",
		},
		{
			name: "no core installed", core: func(t *testing.T) string { return filepath.Join(t.TempDir(), leak) },
			cfg:  &Config{},
			want: ConfigTestExecutable, text: "the Xray executable could not be started for the config test",
		},
		{
			name: "a core that refuses the file", core: func(t *testing.T) string { return fakeCore(t, refuse) },
			cfg:  &Config{},
			want: ConfigTestRejected, text: "Xray rejected the candidate during its config test",
		},
		{
			name: "a core that refuses stdin", core: func(t *testing.T) string { return fakeCore(t, refuse) },
			cfg:  &Config{OpenVPN: &openvpn.Plan{}},
			want: ConfigTestRejected, text: "Xray rejected the candidate during its config test",
		},
		{
			name: "a core the system kills", core: func(t *testing.T) string { return fakeCore(t, "kill -9 $$") },
			cfg:  &Config{},
			want: ConfigTestKilled, text: "Xray was killed during the config test, which can mean the server is out of memory",
		},
		{
			name: "a core that hangs", core: func(t *testing.T) string { return fakeCore(t, "exec sleep 20") },
			cfg:  &Config{},
			want: ConfigTestTimeout, text: "the Xray config test timed out",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := tc.core(t)
			timeout := 10 * time.Second
			if tc.want == ConfigTestTimeout {
				timeout = 300 * time.Millisecond
			}
			err := preflightConfig(core, tc.cfg, timeout)
			failure, ok := errors.AsType[*ConfigTestFailure](err)
			if !ok || failure.Category != tc.want || err.Error() != tc.text {
				t.Fatalf("preflight = %v (%T), want category %d %q", err, err, tc.want, tc.text)
			}
			if tc.want == ConfigTestRejected {
				if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 23 {
					t.Fatalf("cause = %v, want the core's exit status 23", errors.Unwrap(err))
				}
			}
			if left, _ := filepath.Glob(filepath.Join(filepath.Dir(core), ".config-check-*")); len(left) != 0 {
				t.Fatalf("the test config stays on disk: %v", left)
			}
		})
	}
}

// An update asks for the diagnostics, so its config test keeps the cause of every failure.
func TestCheckConfigKeepsTheCause(t *testing.T) {
	err := CheckConfig(fakeCore(t, "echo 'failed to load geoip.dat'; exit 23"), &Config{})
	if err == nil || err.Error() != "exit status 23: failed to load geoip.dat" {
		t.Fatalf("refused config = %v, want the core's own output", err)
	}
	folder := filepath.Join(t.TempDir(), "gone")
	err = CheckConfig(filepath.Join(folder, "xray"), &Config{})
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), folder) {
		t.Fatalf("missing folder = %v, want the path that could not be written", err)
	}
}
