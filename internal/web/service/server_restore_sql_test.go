package service

import (
	"errors"
	"runtime"
	"syscall"
	"testing"
)

// A failed read is its own diagnosis: reported as a missing \restrict line, it
// blames pg_restore for what the disk did.
func TestCheckRestrictedRestoreSQLReportsReadFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("opening a directory fails before any read on Windows")
	}
	err := checkRestrictedRestoreSQL(t.TempDir())
	if !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("checkRestrictedRestoreSQL(directory) = %v, want the read error EISDIR", err)
	}
}
