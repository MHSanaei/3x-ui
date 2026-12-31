//go:build !linux

package pgmaintenance

import "errors"

func statPathSpace(string) (string, int64, error) {
	return "", 0, errors.New("PostgreSQL maintenance disk headroom is only supported on Linux")
}
