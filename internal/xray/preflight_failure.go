package xray

import (
	"context"
	"errors"
	"io/fs"
	"os/exec"
)

// ConfigTestCategory names one fixed, secret-free outcome of a preflight config
// test. The category is derived from the operation's error type and the test's
// context state — never from the core's output, an exit code alone, or any
// configuration detail, so the message is safe for mismatch status, lifecycle
// logs and notifications.
type ConfigTestCategory int

const (
	// ConfigTestRejected: the core ran the test and exited nonzero for an
	// unclassified reason.
	ConfigTestRejected ConfigTestCategory = iota
	// ConfigTestPreparation: the candidate config could not be staged for the
	// test (serialization or temp-input failure).
	ConfigTestPreparation
	// ConfigTestExecutable: the core binary could not be started at all.
	ConfigTestExecutable
	// ConfigTestTimeout: the bounded test ran out of its deadline.
	ConfigTestTimeout
)

// String returns the fixed human-readable message for the category. It never
// quotes configuration, credentials, paths or core output.
func (c ConfigTestCategory) String() string {
	switch c {
	case ConfigTestPreparation:
		return "the candidate config could not be prepared for the config test"
	case ConfigTestExecutable:
		return "the Xray executable is unavailable for the config test"
	case ConfigTestTimeout:
		return "the Xray config test timed out"
	default:
		return "Xray rejected the candidate during its config test"
	}
}

// ConfigTestFailure is the typed result of a preflight config test. It keeps
// the underlying cause available to callers through Unwrap, while Error
// renders only the fixed category message.
type ConfigTestFailure struct {
	Category ConfigTestCategory
	err      error
}

// Error returns the fixed category message.
func (e *ConfigTestFailure) Error() string {
	return e.Category.String()
}

// Unwrap exposes the underlying cause for errors.Is/As without leaking it
// into rendered messages.
func (e *ConfigTestFailure) Unwrap() error {
	return e.err
}

// ConfigTestMessage renders the fixed, safe message for a config-test failure.
// A nil error renders as success and an untyped error keeps the generic
// rejection, so callers never fall back to raw error text.
func ConfigTestMessage(err error) string {
	if err == nil {
		return ""
	}
	var failure *ConfigTestFailure
	if errors.As(err, &failure) {
		return failure.Error()
	}
	return ConfigTestRejected.String()
}

// newConfigTestFailure wraps err in the fixed typed classification, or returns
// nil for a nil err.
func newConfigTestFailure(category ConfigTestCategory, err error) error {
	if err == nil {
		return nil
	}
	return &ConfigTestFailure{Category: category, err: err}
}

// classifyConfigTest maps one `run -test` outcome to its fixed category. The
// context state decides timeouts — never an exit code — and the executable
// category covers only failures to start the core at all. Everything else
// keeps the generic rejection.
func classifyConfigTest(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return newConfigTestFailure(ConfigTestTimeout, err)
	}
	var lookup *exec.Error
	if errors.As(err, &lookup) {
		return newConfigTestFailure(ConfigTestExecutable, err)
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Op == "fork/exec" {
		return newConfigTestFailure(ConfigTestExecutable, err)
	}
	return newConfigTestFailure(ConfigTestRejected, err)
}
