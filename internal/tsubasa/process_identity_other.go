//go:build !linux

package tsubasa

import "errors"

func readOwnedProcessIdentity(_ int) (ProcessIdentity, error) {
	return ProcessIdentity{}, errors.New("Tsubasa process identity requires Linux")
}

func OwnedProcessGone(_ ProcessIdentity) (bool, error) {
	return false, errors.New("Tsubasa process identity requires Linux")
}
