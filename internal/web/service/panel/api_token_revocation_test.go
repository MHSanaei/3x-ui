package panel

import (
	"path/filepath"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
)

func openIndependentDB(t *testing.T, dbPath string) *gorm.DB {
	t.Helper()
	var dialector gorm.Dialector
	if database.IsPostgres() {
		dialector = postgres.Open(config.GetDBDSN())
	} else {
		dialector = sqlite.Open(dbPath)
	}
	peerDB, err := gorm.Open(dialector, &gorm.Config{})
	if err != nil {
		t.Fatalf("open independent db: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := peerDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return peerDB
}

// Simulates CLI `x-ui setting -getApiToken` rotating or revoking a token from a
// separate OS process; MatchToken must reject the revoked token on the next call.
func TestMatchTokenRejectsExternalProcessRevocationImmediately(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "x-ui.db")
	dbtest.InitDB(t, dbPath)

	svc := &ApiTokenService{}
	first, err := svc.Create("cli-fallback", model.ApiScopeAdmin, 0)
	if err != nil {
		t.Fatalf("Create token: %v", err)
	}
	if got, ok := svc.MatchToken(first.Token); !ok || got == nil || got.Id != first.Id {
		t.Fatalf("initial MatchToken = (%v, %v), want matched token %d", got, ok, first.Id)
	}

	peerDB := openIndependentDB(t, dbPath)
	replacementPlain := "replacement-cli-rotated-token-value-1234567890"
	replacementRow := &model.ApiToken{
		Name:    "cli-fallback",
		Token:   crypto.HashTokenSHA256(replacementPlain),
		Enabled: true,
		Scope:   model.ApiScopeAdmin,
	}
	if err := peerDB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("name = ?", "cli-fallback").Delete(&model.ApiToken{}).Error; err != nil {
			return err
		}
		return tx.Create(replacementRow).Error
	}); err != nil {
		t.Fatalf("external rotation tx: %v", err)
	}

	if got, ok := svc.MatchToken(first.Token); ok || got != nil {
		t.Fatalf("revoked token remained accepted after external rotation: (%+v, %v)", got, ok)
	}
	if got, ok := svc.MatchToken(replacementPlain); !ok || got == nil || got.Scope != model.ApiScopeAdmin {
		t.Fatalf("replacement token MatchToken = (%+v, %v), want matched admin token", got, ok)
	}

	if err := peerDB.Model(&model.ApiToken{}).Where("id = ?", replacementRow.Id).Update("enabled", false).Error; err != nil {
		t.Fatalf("external disable: %v", err)
	}
	if got, ok := svc.MatchToken(replacementPlain); ok || got != nil {
		t.Fatalf("disabled token remained accepted after external disable: (%+v, %v)", got, ok)
	}
}
