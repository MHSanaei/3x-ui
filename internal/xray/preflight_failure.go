package xray

import (
	"context"
	"errors"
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

// categorizeConfigTest explains the error cmd.Run returned. A core killed at the deadline
// reports only the signal, so the context is asked first.
func categorizeConfigTest(ctx context.Context, cmd *exec.Cmd, err error) ConfigTestCategory {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ConfigTestTimeout
	}
	if cmd.Process == nil {
		return ConfigTestExecutable
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == -1 {
		return ConfigTestKilled
	}
	return ConfigTestRejected
}
