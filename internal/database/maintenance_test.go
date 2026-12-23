package database

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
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

// Only a single probe may stay quiet about a busy lock: a wait that ran out
// is a real failure and must still be logged as one.
func TestExclusiveMaintenanceWaitThatRunsOutIsLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x-ui.db")
	holder, err := AcquireSQLiteMaintenance(t.Context(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	var logged bytes.Buffer
	output, flags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetFlags(flags)
	})

	wait, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()
	if lease, err := AcquireSQLiteMaintenance(wait, path, true); !errors.Is(err, ErrMaintenanceBusy) {
		if lease != nil {
			_ = lease.Close()
		}
		t.Fatalf("exclusive lock beside a shared holder: %v, want busy", err)
	}
	want := regexp.MustCompile(fmt.Sprintf(`^database maintenance: pid=%d lock_wait_ms=\d+ acquired=false\n$`, os.Getpid()))
	if got := logged.String(); !want.MatchString(got) {
		t.Fatalf("log = %q, want a match for %q", got, want)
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

func TestSQLiteMaintenanceKeepsDanglingAliasLocked(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.db")
	alias := filepath.Join(dir, "alias.db")
	if err := os.WriteFile(live, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("live.db", alias); err != nil {
		t.Skipf("cannot create SQLite symlink: %v", err)
	}
	lease, err := AcquireSQLiteMaintenance(t.Context(), alias, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := os.Rename(live, live+".backup"); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), noMaintenanceRetry{}, true)
	if peer, err := AcquireSQLiteMaintenance(ctx, alias, true); !errors.Is(err, ErrMaintenanceBusy) {
		if peer != nil {
			_ = peer.Close()
		}
		t.Fatalf("second exclusive lock while the alias target is absent: %v, want busy", err)
	}
}

func TestPostgresRuntimeMaintenanceReacquiresAfterSessionLoss(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != DialectPostgres || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	lease, err := AcquireConfiguredMaintenance(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	SetRuntimeMaintenanceLease(lease)
	defer SetRuntimeMaintenanceLease(nil)

	other, err := pgx.Connect(ctx, os.Getenv("XUI_DB_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close(ctx)
	var killed bool
	pid := lease.backend.(*postgresMaintenance).conn.PgConn().PID()
	if err := other.QueryRow(ctx, "SELECT pg_terminate_backend($1)", int32(pid)).Scan(&killed); err != nil || !killed {
		t.Fatalf("terminate the fixture lease: %v, killed = %t", err, killed)
	}
	if err := lease.CheckRuntimeConnection(ctx); err == nil || RuntimeMaintenanceAvailable() {
		t.Fatalf("lost session still admits work: %v", err)
	}

	maintenance, err := AcquireConfiguredMaintenance(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.Close()
	tryOnce := context.WithValue(ctx, noMaintenanceRetry{}, true)
	if err := lease.RecoverRuntimeConnection(tryOnce); !errors.Is(err, ErrMaintenanceBusy) || RuntimeMaintenanceAvailable() {
		t.Fatalf("recovery ignored an exclusive holder: %v", err)
	}
	if err := maintenance.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lease.RecoverRuntimeConnection(ctx); err != nil || !RuntimeMaintenanceAvailable() {
		t.Fatalf("did not recover the previous shared lease: %v", err)
	}
	if peer, err := TryConfiguredMaintenance(ctx, true); !errors.Is(err, ErrMaintenanceBusy) {
		if peer != nil {
			_ = peer.Close()
		}
		t.Fatalf("recovered session did not hold the lock: %v", err)
	}
}

func TestPostgresExclusiveRestoreFenceSurvivesSessionLoss(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != DialectPostgres || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires PostgreSQL")
	}
	cleanup, err := testpg.IsolatePackage("restore_fence")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	lease, err := AcquireConfiguredMaintenance(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if err := lease.InitDB("", MarkPostgresRestorePending); err != nil {
		t.Fatal(err)
	}
	defer CloseDB()
	fence, err := lease.PostgresFence()
	if err != nil {
		t.Fatal(err)
	}
	worker, err := pgx.Connect(ctx, os.Getenv("XUI_DB_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Close(ctx)
	importTx, err := worker.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer importTx.Rollback(ctx)
	if _, err := importTx.Exec(ctx, fence.TransactionFenceSQL()); err != nil {
		t.Fatalf("take the same transaction fence as the archive restore: %v", err)
	}
	if _, err := importTx.Exec(ctx, "INSERT INTO settings (key, value) VALUES ('restore-probe', 'uncommitted')"); err != nil {
		t.Fatal(err)
	}

	var terminated bool
	err = GetDB().Raw("SELECT pg_terminate_backend(?)", fence.pid).Scan(&terminated).Error
	if err != nil || !terminated {
		t.Fatalf("terminate the fixture's coordinating session: %t, %v", terminated, err)
	}
	if err := lease.CheckRuntimeConnection(ctx); err == nil {
		t.Fatal("lease did not detect the lost session")
	}
	if fence.Context.Err() == nil {
		t.Fatal("the archive command was not canceled")
	}
	if err := lease.RecoverRuntimeConnection(ctx); !errors.Is(err, ErrMaintenanceUnavailable) {
		t.Fatalf("an exclusive restore was allowed to reconnect: %v", err)
	}
	for _, exclusive := range []bool{true, false} {
		if other, err := TryConfiguredMaintenance(ctx, exclusive); !errors.Is(err, ErrMaintenanceBusy) {
			if other != nil {
				_ = other.Close()
			}
			t.Fatalf("another lease entered while archive writes could commit: exclusive=%t, %v", exclusive, err)
		}
	}
	if err := lease.WithPostgresWork(GetDB(), ClearPostgresRestorePending); !errors.Is(err, ErrMaintenanceUnavailable) {
		t.Fatalf("the old owner could clear the recovery marker: %v", err)
	}
	if err := importTx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var written int64
	if err := GetDB().Table("settings").Where("key = ?", "restore-probe").Count(&written).Error; err != nil || written != 0 {
		t.Fatalf("aborted archive writes persisted: %d, %v", written, err)
	}
	if pending, err := PostgresRestorePending(GetDB()); err != nil || !pending {
		t.Fatalf("recovery marker disappeared after session loss: %t, %v", pending, err)
	}
	other, err := TryConfiguredMaintenance(ctx, true)
	if err != nil {
		t.Fatalf("new exclusive owner cannot enter recovery: %v", err)
	}
	defer other.Close()
	if err := other.WithPostgresWork(GetDB(), ClearPostgresRestorePending); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresCLIWorkFenceSurvivesSessionLoss(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != DialectPostgres || os.Getenv("XUI_DB_DSN") == "" {
		t.Skip("requires PostgreSQL")
	}
	cleanup, err := testpg.IsolatePackage("cli_work_fence")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	for _, exclusive := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclusive=%t", exclusive), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := InitDB(""); err != nil {
				t.Fatal(err)
			}
			defer CloseDB()
			observer, err := pgx.Connect(ctx, os.Getenv("XUI_DB_DSN"))
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close(ctx)
			lease, err := AcquireConfiguredMaintenance(ctx, exclusive)
			if err != nil {
				t.Fatal(err)
			}
			defer lease.Close()

			entered := make(chan context.Context, 1)
			proceed, done := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(proceed) })
			var commandErr error
			go func() {
				defer close(done)
				commandErr = lease.RunCLIWork(func() error {
					// Ordinary CLI services use GetDB and open their own transactions.
					return GetDB().Transaction(func(tx *gorm.DB) error {
						if err := tx.Exec("INSERT INTO settings (key, value) VALUES ('cli-fence-probe', 'uncommitted')").Error; err != nil {
							return err
						}
						entered <- tx.Statement.Context
						<-proceed
						return tx.Exec("UPDATE settings SET value = 'after loss' WHERE key = 'cli-fence-probe'").Error
					})
				})
			}()
			defer func() {
				release()
				<-done
			}()
			var workContext context.Context
			select {
			case workContext = <-entered:
			case <-done:
				t.Fatalf("CLI failed to reach the transaction barrier: %v", commandErr)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			// Hold the watcher before terminating only its session so the
			// competing process tests the execution fence before cancellation.
			func() {
				pg := lease.backend.(*postgresMaintenance)
				pg.mu.Lock()
				defer pg.mu.Unlock()
				var terminated bool
				pid := int32(pg.conn.PgConn().PID())
				if err := observer.QueryRow(ctx, "SELECT pg_terminate_backend($1, 2000)", pid).Scan(&terminated); err != nil || !terminated {
					t.Fatalf("terminate the CLI lease backend: %t, %v", terminated, err)
				}
				if other, err := TryConfiguredMaintenance(ctx, true); !errors.Is(err, ErrMaintenanceBusy) {
					if other != nil {
						_ = other.Close()
					}
					t.Fatalf("exclusive maintenance entered while CLI writes were still active: %v", err)
				}
			}()
			select {
			case <-workContext.Done():
			case <-ctx.Done():
				t.Fatal("CLI work context was not canceled after losing the lease")
			}
			release()
			<-done
			if !errors.Is(commandErr, context.Canceled) && !errors.Is(commandErr, ErrMaintenanceUnavailable) {
				t.Fatalf("CLI did not fail after lease loss: %v", commandErr)
			}
			var persisted bool
			if err := observer.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM settings WHERE key = 'cli-fence-probe')").Scan(&persisted); err != nil || persisted {
				t.Fatalf("interrupted CLI transaction persisted: %t, %v", persisted, err)
			}
			other, err := TryConfiguredMaintenance(ctx, true)
			if err != nil {
				t.Fatalf("exclusive maintenance cannot enter after CLI work ended: %v", err)
			}
			defer other.Close()
		})
	}
}
