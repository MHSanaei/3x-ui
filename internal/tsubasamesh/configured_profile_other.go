//go:build !linux

package tsubasamesh

func readTrustedConfiguredProfile(string) ([]byte, error) {
	return nil, errConfiguredProfile
}
