//go:build !linux

package xray

func runningExecutableIdentity(int) string {
	return ""
}
