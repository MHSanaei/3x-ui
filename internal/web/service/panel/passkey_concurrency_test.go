package panel

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

func TestPasskeyCredentialTransactions(t *testing.T) {
	for _, kind := range []string{database.DialectSQLite, database.DialectPostgres} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("XUI_DB_TYPE", kind)
			t.Setenv("XUI_DB_MAX_OPEN_CONNS", "4")
			if kind == database.DialectPostgres {
				usePasskeyTestSchema(t)
			}
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			t.Run("enroll_before_reset", func(t *testing.T) { testEnrollmentAndReset(t, false, false) })
			t.Run("reset_before_enroll", func(t *testing.T) { testEnrollmentAndReset(t, false, true) })
			t.Run("enroll_before_ui_reset", func(t *testing.T) { testEnrollmentAndReset(t, true, false) })
			t.Run("ui_reset_before_enroll", func(t *testing.T) { testEnrollmentAndReset(t, true, true) })
			t.Run("concurrent_limit", testPasskeyLimit)
			t.Run("reset_rollback", testPasskeyRollback)
		})
	}
}

func usePasskeyTestSchema(t *testing.T) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN for Postgres passkey transactions")
	}
	t.Setenv("XUI_DB_DSN", dsn)
	cleanup, err := testpg.IsolatePackage("passkey_transactions")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
}

// Start the second write inside the first transaction's callback, before commit.
// SQLite waits at BEGIN IMMEDIATE and Postgres waits on the user's row.
func waitForPasskeyWrite(t *testing.T, tx *gorm.DB, second func() error) <-chan error {
	t.Helper()
	db := database.GetDB()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	var blocker int
	if database.IsPostgres() {
		if err := tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&blocker).Error; err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- second() }()
	timeout := time.After(8 * time.Second)
	for {
		waiting := pool.Stats().InUse >= 2
		if database.IsPostgres() {
			if err := db.Raw("SELECT EXISTS (SELECT FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))", blocker).Scan(&waiting).Error; err != nil {
				t.Fatal(err)
			}
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("second write finished before commit: %v", err)
		case <-timeout:
			t.Fatal("second write never waited for the first")
		case <-time.After(5 * time.Millisecond):
		}
	}
	return done
}

func overlappingWrites(t *testing.T, resetFirst bool, first, second func() error) error {
	t.Helper()
	db := database.GetDB()
	cb, step := db.Callback().Create(), "gorm:create"
	if resetFirst {
		cb, step = db.Callback().Delete(), "gorm:delete"
	}
	var done <-chan error
	started := false
	const hook = "test:passkey_overlap"
	if err := cb.After(step).Register(hook, func(tx *gorm.DB) {
		if tx.Error == nil && tx.Statement.Table == "passkeys" && !started {
			started = true
			done = waitForPasskeyWrite(t, tx, second)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cb.Remove(hook) })
	if err := first(); err != nil {
		t.Fatal(err)
	}
	if done == nil {
		t.Fatal("first write did not touch passkeys")
	}
	return <-done
}

func testEnrollmentAndReset(t *testing.T, ui, resetFirst bool) {
	t.Helper()
	var s UserService
	u, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	enroll := func() error {
		return savePasskey(database.GetDB(), &model.Passkey{UserID: u.Id, CredentialID: "pending"}, u.LoginEpoch)
	}
	reset := func() error {
		if ui {
			_, err := s.UpdateUserWithEpoch(u.Id, u.LoginEpoch, "reset", "new password")
			return err
		}
		return s.UpdateFirstUser("reset", "new password")
	}
	if resetFirst {
		if err := overlappingWrites(t, true, reset, enroll); !errors.Is(err, errPasskey) {
			t.Fatalf("stale enrollment: got %v, want errPasskey", err)
		}
	} else if err := overlappingWrites(t, false, enroll, reset); err != nil {
		t.Fatal(err)
	}
	if keys, err := s.Passkeys(u.Id); err != nil || len(keys) != 0 {
		t.Fatalf("after reset: %d keys, %v", len(keys), err)
	}
	if after, err := s.GetFirstUser(); err != nil || after.LoginEpoch != u.LoginEpoch+1 {
		t.Fatalf("reset did not advance epoch once: %v", err)
	}
}

func testPasskeyLimit(t *testing.T) {
	var s UserService
	u, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	t.Cleanup(func() {
		if err := db.Where("user_id = ?", u.Id).Delete(&model.Passkey{}).Error; err != nil {
			t.Error(err)
		}
	})
	keys := make([]model.Passkey, 31)
	for i := range keys {
		keys[i] = model.Passkey{UserID: u.Id, CredentialID: fmt.Sprintf("seed-%d", i)}
	}
	if err := db.Create(&keys).Error; err != nil {
		t.Fatal(err)
	}
	err = overlappingWrites(t, false, func() error {
		return savePasskey(db, &model.Passkey{UserID: u.Id, CredentialID: "last"}, u.LoginEpoch)
	}, func() error {
		return savePasskey(db, &model.Passkey{UserID: u.Id, CredentialID: "over"}, u.LoginEpoch)
	})
	if !errors.Is(err, errPasskey) {
		t.Fatalf("33rd key: got %v, want errPasskey", err)
	}
	if keys, err := s.Passkeys(u.Id); err != nil || len(keys) != 32 {
		t.Fatalf("after concurrent enrollment: %d keys, %v", len(keys), err)
	}
}

func testPasskeyRollback(t *testing.T) {
	var s UserService
	u, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.settingService.SetTwoFactorToken("test-secret"); err != nil {
		t.Fatal(err)
	}
	if err := s.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	key := model.Passkey{UserID: u.Id, CredentialID: "rollback"}
	if err := db.Create(&key).Error; err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"passkeys", "settings"} {
		t.Run(table, func(t *testing.T) {
			fail := errors.New("failed to write " + table)
			cb, step := db.Callback().Delete(), "gorm:delete"
			if table == "settings" {
				cb, step = db.Callback().Update(), "gorm:update"
			}
			if err := cb.After(step).Register("test:fail_reset", func(tx *gorm.DB) {
				if tx.Statement.Table == table {
					tx.AddError(fail)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cb.Remove("test:fail_reset") })
			if _, err := s.UpdateUserWithEpoch(u.Id, u.LoginEpoch, "changed", "different password"); !errors.Is(err, fail) {
				t.Fatalf("reset returned %v, want %v", err, fail)
			}
			if got, err := s.GetFirstUser(); err != nil || *got != *u {
				t.Fatalf("failed reset changed the user: %v", err)
			}
			if keys, err := s.Passkeys(u.Id); err != nil || len(keys) != 1 || keys[0] != key {
				t.Fatalf("failed reset changed the passkeys: %v", err)
			}
			if on, err := s.settingService.GetTwoFactorEnable(); err != nil || !on {
				t.Fatalf("failed reset disabled TOTP: %v", err)
			}
			if token, err := s.settingService.GetTwoFactorToken(); err != nil || token != "test-secret" {
				t.Fatalf("failed reset changed the TOTP secret: %v", err)
			}
		})
	}
}
