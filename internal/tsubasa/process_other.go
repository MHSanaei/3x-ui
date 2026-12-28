//go:build !linux

package tsubasa

import "os/exec"

func prepareOwnedChild(_ *exec.Cmd) func() { return func() {} }
