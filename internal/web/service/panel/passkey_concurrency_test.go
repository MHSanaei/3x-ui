package panel

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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
			t.Run("enroll_before_reset", testEnrollBeforeReset)
			t.Run("reset_before_enroll", testResetBeforeEnroll)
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
	db, err := gorm.Open(postgres.Open(dsn))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	schema := fmt.Sprintf("passkey_test_%d", time.Now().UnixNano())
	if err := db.Exec("CREATE SCHEMA " + schema).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP SCHEMA " + schema + " CASCADE").Error; err != nil {
			t.Error(err)
		}
	})
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema
	}
	t.Setenv("XUI_DB_DSN", dsn)
}

// Hold the first write uncommitted until the other connection is waiting on it.
// SQLite waits at BEGIN IMMEDIATE; Postgres waits on the user's row.
func overlappingWrites(t *testing.T, first func(*gorm.DB) error, second func() error) error {
	t.Helper()
	db := database.GetDB()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := first(tx); err != nil {
		t.Fatal(err)
	}
	var blocker int
	if database.IsPostgres() {
		if err := tx.Raw("SELECT pg_backend_pid()").Scan(&blocker).Error; err != nil {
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
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	return <-done
}

func testEnrollBeforeReset(t *testing.T) {
	var s UserService
	u, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	err = overlappingWrites(t, func(db *gorm.DB) error {
		return savePasskey(db, &model.Passkey{UserID: u.Id, CredentialID: "old"}, u.LoginEpoch)
	}, func() error {
		return s.UpdateFirstUser("reset", "new password")
	})
	if err != nil {
		t.Fatal(err)
	}
	if keys, err := s.Passkeys(u.Id); err != nil || len(keys) != 0 {
		t.Fatalf("after reset: %d keys, %v", len(keys), err)
	}
}

func testResetBeforeEnroll(t *testing.T) {
	var s UserService
	u, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	err = overlappingWrites(t, func(tx *gorm.DB) error {
		return updateCredentials(tx, u.Id, "changed", "different hash")
	}, func() error {
		return savePasskey(database.GetDB(), &model.Passkey{UserID: u.Id, CredentialID: "stale"}, u.LoginEpoch)
	})
	if !errors.Is(err, errPasskey) {
		t.Fatalf("stale enrollment: got %v, want errPasskey", err)
	}
	if keys, err := s.Passkeys(u.Id); err != nil || len(keys) != 0 {
		t.Fatalf("after stale enrollment: %d keys, %v", len(keys), err)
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
	err = overlappingWrites(t, func(tx *gorm.DB) error {
		return savePasskey(tx, &model.Passkey{UserID: u.Id, CredentialID: "last"}, u.LoginEpoch)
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
			if err := s.UpdateUser(u.Id, "changed", "different password"); !errors.Is(err, fail) {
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
