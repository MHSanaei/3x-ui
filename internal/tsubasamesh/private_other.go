//go:build !linux

package tsubasamesh

import "errors"

func validateMeshStateDir(string) error {
	return errors.New("Tsubasa mesh administrator state requires Linux")
}
func validateMeshSocket(string) error {
	return errors.New("Tsubasa mesh administrator status requires Linux")
}
