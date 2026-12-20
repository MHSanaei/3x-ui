//go:build !linux

package xray

func runningBuildIdentity(int) string {
	return ""
}
