//go:build !(linux || darwin || freebsd)

package pgmaintenance

import (
	"errors"
	"os"
)

func flockExclusive(*os.File) error { return errors.New("maintenance markers require a Unix host") }

func flockIsHeld(*os.File) (bool, error) {
	return false, errors.New("maintenance markers require a Unix host")
}

func tryHostFlock(*os.File, bool) (bool, error) {
	return false, errors.New("host coordination requires a Unix host")
}
