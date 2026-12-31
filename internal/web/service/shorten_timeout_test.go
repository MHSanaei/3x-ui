package service

import (
	"testing"
	"time"
)

// shortenTimeout lowers a package timeout until t ends, for tests that wait it out. Call it
// before starting anything that reads the timeout, so it is restored after that has stopped.
func shortenTimeout(t *testing.T, timeout *time.Duration, d time.Duration) {
	t.Helper()
	previous := *timeout
	*timeout = d
	t.Cleanup(func() { *timeout = previous })
}
