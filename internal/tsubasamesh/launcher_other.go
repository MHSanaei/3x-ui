//go:build !linux

package tsubasamesh

import "errors"

func RunLauncher([]string) error {
	return errors.New("isolated Tsubasa mesh requires Linux")
}
