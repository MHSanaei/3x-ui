//go:build !linux

package tsubasa

import (
	"context"
	"errors"
)

func StageSignedRelease(context.Context, string, string, []byte, []byte, []byte) (string, error) {
	return "", errors.New("Tsubasa release staging requires Linux")
}
