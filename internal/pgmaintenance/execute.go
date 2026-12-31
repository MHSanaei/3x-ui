package pgmaintenance

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const maxSubprocessOutput = 16 << 10

type limitedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	if remaining := maxSubprocessOutput - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
			b.overflow = true
		}
		_, _ = b.buf.Write(p)
	} else if original > 0 {
		b.overflow = true
	}
	return original, nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

var credentialPattern = regexp.MustCompile(`(?i)(postgres(?:ql)?://[^/\s:@]+:)[^@\s/]+@`)

func sanitizeSubprocessOutput(raw string) string {
	text := credentialPattern.ReplaceAllString(raw, `${1}***@`)
	text = strings.ReplaceAll(text, "\x00", "")
	text = strings.TrimSpace(text)
	if len(text) > 1024 {
		text = text[:1024] + "…"
	}
	return text
}

// SanitizeError removes credential-bearing URL fragments from diagnostics.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return sanitizeSubprocessOutput(err.Error())
}

type execResult struct {
	Ok         bool
	Reason     string
	ExitCode   int
	TimedOut   bool
	Cancelled  bool
	ForcedKill bool
	Output     string
}

// runPgRepack executes only the fixed target/options vector under bounded limits.
func runPgRepack(parent context.Context, cfg *RunnerConfig, marker *Marker, hostLock *os.File) execResult {
	args := []string{
		"--table=" + TargetTable,
		fmt.Sprintf("--jobs=%d", RepackParallelJobs),
		fmt.Sprintf("--wait-timeout=%d", RepackLockWaitSeconds),
		"--no-kill-backend",
		"--no-superuser-check",
	}
	cmd := exec.CommandContext(context.WithoutCancel(parent), cfg.PGRepackPath, args...)
	cmd.Env = cfg.PGEnv()
	if marker != nil {
		cmd.ExtraFiles = []*os.File{marker.File(), hostLock}
	}
	var stdout, stderr limitedBuffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return execResult{Reason: "pg_repack_start_failed"}
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	runCtx, cancel := context.WithTimeout(parent, RepackOverallTimeout)
	defer cancel()
	var runErr error
	result := execResult{}
	select {
	case runErr = <-waitCh:
	case <-runCtx.Done():
		result.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		result.Cancelled = parent.Err() != nil
		_ = cmd.Process.Signal(os.Interrupt)
		grace := time.NewTimer(30 * time.Second)
		defer grace.Stop()
		select {
		case runErr = <-waitCh:
		case <-grace.C:
			result.ForcedKill = true
			_ = cmd.Process.Kill()
			runErr = <-waitCh
		}
	}
	if stdout.overflow || stderr.overflow {
		result.Output = sanitizeSubprocessOutput(stderr.String() + "\n" + stdout.String())
	} else {
		result.Output = sanitizeSubprocessOutput(stderr.String())
	}
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		} else if result.ExitCode == 0 {
			result.ExitCode = -1
		}
	}
	switch {
	case result.TimedOut:
		result.Reason = "pg_repack_timeout"
	case result.Cancelled:
		result.Reason = "pg_repack_cancelled"
	case result.ForcedKill:
		result.Reason = "pg_repack_forced_kill"
	case runErr != nil:
		result.Reason = "pg_repack_failed"
	default:
		result.Ok = true
	}
	return result
}
