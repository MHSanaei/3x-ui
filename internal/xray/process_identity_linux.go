//go:build linux

package xray

import (
	"debug/buildinfo"
	"strconv"
)

func runningBuildIdentity(pid int) string {
	if pid <= 0 {
		return ""
	}
	info, err := buildinfo.ReadFile("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	return buildIdentityFromInfo(info)
}
