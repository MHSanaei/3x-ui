//go:build !windows

package xray

import (
	"os"
	"path/filepath"
	"syscall"
	"time"

	psprocess "github.com/shirou/gopsutil/v4/process"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// stopLeftoverCores stops the cores of a panel that was killed before it could stop them.
// They still hold the ports, so the next core could not start.
func stopLeftoverCores() {
	leftovers := leftoverCores()
	if len(leftovers) == 0 {
		return
	}
	logger.Warningf("xray: stopping the core a killed panel left running, pid %v", leftovers)
	leftovers = signalLeftoverCores(leftovers, syscall.SIGTERM, xrayGracefulStopTimeout)
	leftovers = signalLeftoverCores(leftovers, syscall.SIGKILL, xrayForceStopTimeout)
	if len(leftovers) > 0 {
		logger.Warningf("xray: a leftover core could not be stopped, pid %v", leftovers)
	}
}

// signalLeftoverCores returns the cores that still run when the timeout ends.
func signalLeftoverCores(pids []int32, sig syscall.Signal, timeout time.Duration) []int32 {
	for _, pid := range pids {
		if err := syscall.Kill(int(pid), sig); err != nil && err != syscall.ESRCH {
			logger.Warningf("xray: %v to leftover core %d: %v", sig, pid, err)
		}
	}
	deadline := time.Now().Add(timeout)
	for {
		running := pids[:0]
		for _, pid := range pids {
			if isLeftoverCore(pid) {
				running = append(running, pid)
			}
		}
		pids = running
		if len(pids) == 0 || time.Now().After(deadline) {
			return pids
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func leftoverCores() []int32 {
	// As PID 1 the panel is the parent orphans are handed to, and no core outlives it.
	if os.Getpid() == 1 {
		return nil
	}
	pids, err := psprocess.Pids()
	if err != nil {
		logger.Warning("xray: cannot look for leftover cores:", err)
		return nil
	}
	var leftovers []int32
	for _, pid := range pids {
		if isLeftoverCore(pid) {
			leftovers = append(leftovers, pid)
		}
	}
	return leftovers
}

// isLeftoverCore reports whether pid is this folder's core, run on the panel's own config,
// and has lost its parent. A core whose panel still runs keeps that panel as its parent.
func isLeftoverCore(pid int32) bool {
	proc := &psprocess.Process{Pid: pid}
	parent, err := proc.Ppid()
	if err != nil || !adoptsOrphans(parent) {
		return false
	}
	args, err := proc.CmdlineSlice()
	if err != nil || len(args) != 3 || args[1] != "-c" || filepath.Base(args[0]) != GetBinaryName() {
		return false
	}
	cwd, err := proc.Cwd()
	if err != nil {
		return false
	}
	return isSamePath(cwd, args[0], GetBinaryPath()) &&
		(args[2] == "stdin:" || isSamePath(cwd, args[2], GetConfigPath()))
}

// adoptsOrphans: init takes orphans, except in a desktop session, where systemd --user does.
func adoptsOrphans(pid int32) bool {
	if pid == 1 {
		return true
	}
	name, err := (&psprocess.Process{Pid: pid}).Name()
	return err == nil && name == "systemd"
}

// isSamePath compares folders, not files: an update replaces the binary a leftover runs from.
func isSamePath(cwd, path, own string) bool {
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	if filepath.Base(path) != filepath.Base(own) {
		return false
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return false
	}
	ownDir, err := os.Stat(filepath.Dir(own))
	return err == nil && os.SameFile(dir, ownDir)
}
