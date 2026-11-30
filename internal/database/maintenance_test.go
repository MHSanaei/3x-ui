package database

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestMaintenanceLockHelper(t *testing.T) {
	if os.Getenv("XUI_TEST_MAINTENANCE_HELPER") != "1" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaintenanceWait)
	defer cancel()
	lease, err := AcquireConfiguredMaintenance(ctx, os.Getenv("XUI_TEST_EXCLUSIVE") == "true")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	fmt.Println("maintenance-lock-held")
	time.Sleep(time.Minute)
}

func TestMaintenanceAcrossProcesses(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	if os.Getenv("XUI_DB_TYPE") == DialectPostgres && os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("PostgreSQL fixture DSN required")
	}
	for _, exclusive := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclusive=%t", exclusive), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMaintenanceLockHelper$")
			child.Env = append(os.Environ(), "XUI_TEST_MAINTENANCE_HELPER=1", fmt.Sprintf("XUI_TEST_EXCLUSIVE=%t", exclusive))
			child.Stderr = os.Stderr
			stdout, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if child.ProcessState == nil {
					_ = child.Process.Kill()
					_ = child.Wait()
				}
			}()
			scanner := bufio.NewScanner(stdout)
			for scanner.Scan() && scanner.Text() != "maintenance-lock-held" {
				t.Log(scanner.Text())
			}
			if scanner.Text() != "maintenance-lock-held" {
				t.Fatalf("subprocess exited before acquiring maintenance lock: %v", scanner.Err())
			}
			if lease, err := TryConfiguredMaintenance(ctx, true); !errors.Is(err, ErrMaintenanceBusy) {
				if lease != nil {
					_ = lease.Close()
				}
				t.Fatalf("exclusive lock with subprocess running: %v, want busy", err)
			}
			if exclusive {
				if lease, err := TryConfiguredMaintenance(ctx, false); !errors.Is(err, ErrMaintenanceBusy) {
					if lease != nil {
						_ = lease.Close()
					}
					t.Fatalf("runtime lock with maintenance running: %v, want busy", err)
				}
			} else {
				lease, err := TryConfiguredMaintenance(ctx, false)
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Close()
				if err := lease.SetExclusive(context.WithValue(ctx, noMaintenanceRetry{}, true), true); !errors.Is(err, ErrMaintenanceBusy) {
					t.Fatalf("runtime lock upgrade with another holder: %v, want busy", err)
				}
				_ = lease.Close()
			}
			if err := child.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := child.Wait(); err == nil {
				t.Fatal("subprocess exited normally")
			}
			lease, err := AcquireConfiguredMaintenance(ctx, true)
			if err != nil {
				t.Fatalf("acquire after abrupt subprocess exit: %v", err)
			}
			defer lease.Close()
			if err := lease.SetExclusive(ctx, false); err != nil {
				t.Fatal(err)
			}
			peer, err := TryConfiguredMaintenance(ctx, false)
			if err != nil {
				t.Fatalf("acquire shared after downgrade: %v", err)
			}
			defer peer.Close()
		})
	}
}

func TestSQLiteMaintenanceSurvivesFileReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	lease, err := AcquireSQLiteMaintenance(t.Context(), path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if peer, err := AcquireSQLiteMaintenance(ctx, path, false); !errors.Is(err, ErrMaintenanceBusy) {
		if peer != nil {
			_ = peer.Close()
		}
		t.Fatalf("shared lock on replacement file: %v, want busy", err)
	}
}
