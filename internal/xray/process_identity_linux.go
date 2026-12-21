//go:build linux

package xray

import "strconv"

func runningExecutableIdentity(pid int) string {
	if pid <= 0 {
		return ""
	}
	return executableDigestFromFile("/proc/" + strconv.Itoa(pid) + "/exe")
}
