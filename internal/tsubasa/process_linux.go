//go:build linux

package tsubasa

import (
	"os/exec"
	"runtime"
	"syscall"
)

// Linux delivers the parent-death signal when the particular thread that
// created the child exits. Keep that thread alive until the child's Wait.
func prepareOwnedChild(cmd *exec.Cmd) func() {
	runtime.LockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	return runtime.UnlockOSThread
}
