//go:build !linux

package tsubasa

import "errors"

func ResolveTrustedBinary(path string) (string, error) {
	return "", errors.New("Tsubasa sidecar requires Linux")
}
