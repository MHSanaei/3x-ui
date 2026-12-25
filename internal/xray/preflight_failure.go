package xray

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
)

// ConfigTestCategory says how a preflight config test ended. It never comes from the core's
// output, which can quote credentials.
type ConfigTestCategory int

const (
	ConfigTestRejected ConfigTestCategory = iota
	ConfigTestPreparation
	ConfigTestExecutable
	ConfigTestTimeout
	ConfigTestKilled
)

// String returns text that is safe for the status page, logs and notifications.
func (c ConfigTestCategory) String() string {
	switch c {
	case ConfigTestPreparation:
		return "the candidate could not be written out for the config test"
	case ConfigTestExecutable:
		return "the Xray executable could not be started for the config test"
	case ConfigTestTimeout:
		return "the Xray config test timed out"
	case ConfigTestKilled:
		return "Xray was killed during the config test, which can mean the server is out of memory"
	default:
		return "Xray rejected the candidate during its config test"
	}
}

// ConfigTestFailure renders only its category; the cause stays reachable through Unwrap.
type ConfigTestFailure struct {
	Category ConfigTestCategory
	err      error
}

func (e *ConfigTestFailure) Error() string { return e.Category.String() }

func (e *ConfigTestFailure) Unwrap() error { return e.err }

// categorizeConfigTest explains the error checkConfig returned. For a core killed at the deadline
// that is the context error, so a signal alone means the system killed it.
func categorizeConfigTest(err error) ConfigTestCategory {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if exitErr.ExitCode() == -1 {
			return ConfigTestKilled
		}
		return ConfigTestRejected
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ConfigTestTimeout
	}
	if isConfigTestStartFailure(err) {
		return ConfigTestExecutable
	}
	if isConfigTestPreparation(err) {
		return ConfigTestPreparation
	}
	return ConfigTestRejected
}

// isConfigTestStartFailure reports an error from starting the core. Writing the candidate out
// fails with the same errnos, so only the lookup and the fork/exec count.
func isConfigTestStartFailure(err error) bool {
	var lookErr *exec.Error
	if errors.As(err, &lookErr) || errors.Is(err, exec.ErrNotFound) {
		return true
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) && pathErr.Op == "fork/exec" {
		return true
	}
	var sysErr *os.SyscallError
	return errors.As(err, &sysErr) && sysErr.Syscall == "fork/exec"
}

// isConfigTestPreparation reports an error from writing the candidate out: the marshaled
// config or the temporary file that carries it.
func isConfigTestPreparation(err error) bool {
	var marshalErr *json.MarshalerError
	if errors.As(err, &marshalErr) {
		return true
	}
	var unsupportedErr *json.UnsupportedValueError
	if errors.As(err, &unsupportedErr) {
		return true
	}
	var pathErr *fs.PathError
	return errors.As(err, &pathErr)
}
