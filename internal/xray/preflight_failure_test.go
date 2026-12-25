package xray

import (
	"context"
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

// The classification is derived from error types and context state alone, so a
// category message can never quote configuration or core output.
func TestClassifyConfigTestCategories(t *testing.T) {
	if err := classifyConfigTest(context.Background(), nil); err != nil {
		t.Fatalf("a clean run must classify as nil, got %v", err)
	}

	// A deadline overrun surfaces as a killed process; the context state,
	// never the exit status, decides the timeout category.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Minute))
	defer cancel()
	err := classifyConfigTest(expired, &exec.ExitError{})
	var failure *ConfigTestFailure
	if !errors.As(err, &failure) || failure.Category != ConfigTestTimeout {
		t.Fatalf("expired deadline = %v, want the timeout category", err)
	}

	// A core that never started keeps its category but never its path.
	secretPath := filepath.Join(t.TempDir(), "secret-dir", "xray")
	err = classifyConfigTest(context.Background(), &exec.Error{Name: secretPath, Err: fs.ErrNotExist})
	if !errors.As(err, &failure) || failure.Category != ConfigTestExecutable {
		t.Fatalf("missing binary = %v, want the executable category", err)
	}
	if strings.Contains(err.Error(), "secret-dir") {
		t.Fatalf("executable message leaks the path: %q", err.Error())
	}

	err = classifyConfigTest(context.Background(), &fs.PathError{Op: "fork/exec", Path: secretPath, Err: errors.New("access is denied")})
	if !errors.As(err, &failure) || failure.Category != ConfigTestExecutable {
		t.Fatalf("unstartable binary = %v, want the executable category", err)
	}
	if strings.Contains(err.Error(), "secret-dir") {
		t.Fatalf("executable message leaks the path: %q", err.Error())
	}

	// A broken stdin pipe or any other start-after failure keeps the generic
	// rejection instead of guessing an executable problem.
	err = classifyConfigTest(context.Background(), &fs.PathError{Op: "write", Path: "|1", Err: errors.New("broken pipe")})
	if !errors.As(err, &failure) || failure.Category != ConfigTestRejected {
		t.Fatalf("broken stdin pipe = %v, want the generic rejection", err)
	}
	err = classifyConfigTest(context.Background(), errors.New("exit status 1"))
	if !errors.As(err, &failure) || failure.Category != ConfigTestRejected {
		t.Fatalf("plain failure = %v, want the generic rejection", err)
	}
}

// ConfigTestMessage renders fixed text only: a nil error as success, an
// untyped error as the generic rejection.
func TestConfigTestMessageRendersFixedText(t *testing.T) {
	if got := ConfigTestMessage(nil); got != "" {
		t.Fatalf("nil error message = %q, want empty", got)
	}
	if got := ConfigTestMessage(errors.New("raw: secret-uuid-canary")); got != ConfigTestRejected.String() {
		t.Fatalf("untyped message = %q, want the generic rejection", got)
	}
	typed := &ConfigTestFailure{Category: ConfigTestPreparation}
	if got := ConfigTestMessage(typed); got != ConfigTestPreparation.String() {
		t.Fatalf("typed message = %q, want the preparation category", got)
	}
}

func expectCategory(t *testing.T, err error, want ConfigTestCategory) *ConfigTestFailure {
	t.Helper()
	var failure *ConfigTestFailure
	if !errors.As(err, &failure) {
		t.Fatalf("preflight error = %v (%T), want a *ConfigTestFailure", err, err)
	}
	if failure.Category != want {
		t.Fatalf("preflight category = %v, want %v", failure.Category, want)
	}
	return failure
}

// A candidate that cannot be staged reports the preparation category on both
// the temp-file and the stdin path.
func TestCheckConfigPreflightPreparationFailure(t *testing.T) {
	cfg := &Config{RouterConfig: json_util.RawMessage("{invalid")}
	err := checkConfig(filepath.Join(t.TempDir(), "xray"), cfg, false)
	expectCategory(t, err, ConfigTestPreparation)
}

// A core that never starts reports the executable category without the path.
func TestCheckConfigPreflightExecutableUnavailable(t *testing.T) {
	err := checkConfig(filepath.Join(t.TempDir(), "missing-xray"), &Config{}, false)
	failure := expectCategory(t, err, ConfigTestExecutable)
	if strings.Contains(failure.Error(), "missing-xray") {
		t.Fatalf("executable message leaks the binary path: %q", failure.Error())
	}
	// Callers reach the underlying cause through the wrapper's Unwrap chain:
	// Linux reports a fork/exec PathError, Windows an exec lookup error.
	var lookupErr *exec.Error
	var pathErr *fs.PathError
	if !errors.As(err, &lookupErr) && !errors.As(err, &pathErr) {
		t.Fatalf("preflight error must keep the underlying cause for errors.As, got %v", err)
	}
}

// A core whose output quotes credentials gets the fixed rejection message
// only, on both the temp-file and the OpenVPN stdin path.
func TestCheckConfigPreflightHidesCoreOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	const canaryUUID = "canary-secret-uuid-8f1a2b3c"
	const canaryPassword = "canary-secret-password"
	script := "#!/bin/sh\necho 'uuid=" + canaryUUID + "'\necho 'password=" + canaryPassword + "' >&2\nexit 1\n"
	cfg := &Config{}
	t.Run("temp file path", func(t *testing.T) {
		core := filepath.Join(t.TempDir(), "xray")
		if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		err := checkConfig(core, cfg, false)
		failure := expectCategory(t, err, ConfigTestRejected)
		if strings.Contains(failure.Error(), canaryUUID) || strings.Contains(failure.Error(), canaryPassword) {
			t.Fatalf("rejection message leaks core output: %q", failure.Error())
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("rejection must keep the underlying exit error for callers, got %v", err)
		}
	})
	t.Run("OpenVPN stdin path", func(t *testing.T) {
		core := filepath.Join(t.TempDir(), "xray")
		if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		err := checkConfig(core, &Config{OpenVPN: &openvpn.Plan{}}, false)
		failure := expectCategory(t, err, ConfigTestRejected)
		if strings.Contains(failure.Error(), canaryUUID) || strings.Contains(failure.Error(), canaryPassword) {
			t.Fatalf("rejection message leaks core output: %q", failure.Error())
		}
	})
}

// The diagnostics path keeps its raw-output contract for staged updates.
func TestCheckConfigDiagnosticsStillQuotesSanitizedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture is Unix-only")
	}
	core := filepath.Join(t.TempDir(), "xray")
	script := "#!/bin/sh\necho 'xray: failed to load geoip.dat'\nexit 1\n"
	if err := os.WriteFile(core, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	err := checkConfig(core, &Config{}, true)
	if err == nil || !strings.Contains(err.Error(), "failed to load geoip.dat") {
		t.Fatalf("diagnostics error = %v, want the sanitized core output", err)
	}
	var failure *ConfigTestFailure
	if errors.As(err, &failure) {
		t.Fatalf("diagnostics path must keep raw errors, got a typed preflight failure")
	}
}
