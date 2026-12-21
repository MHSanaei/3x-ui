//go:build !windows

package procman

import (
	"os/exec"
	"syscall"
	"time"
)

// configureProcess puts the process in its own group so Stop reaches children.
func configureProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminate(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		return err
	}
	go func() {
		time.Sleep(3 * time.Second)
		// Signal 0 only probes; a recycled group is the price of no pidfd here.
		if syscall.Kill(-pid, 0) == nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	}()
	return nil
}
