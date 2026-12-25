package service

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func registerSettingsQueryBlock(t *testing.T, fn func(*gorm.DB)) {
	t.Helper()
	db := database.GetDB()
	name := "test:settings-query-block"
	if err := db.Callback().Query().Before("gorm:query").Register(name, fn); err != nil {
		t.Fatalf("register settings query callback: %v", err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
}

func TestSubscriptionRenderSettingsContextFallbackDeadline(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	batchErr := errors.New("forced batch read failure")
	var seen atomic.Bool
	var fallbackOnce sync.Once
	fallbackEntered := make(chan struct{})
	registerSettingsQueryBlock(t, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "settings" {
			return
		}
		if !seen.Swap(true) {
			tx.AddError(batchErr)
			return
		}
		fallbackOnce.Do(func() { close(fallbackEntered) })
		<-tx.Statement.Context.Done()
	})
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := (&SettingService{}).GetSubscriptionRenderSettingsWithContext(ctx)
	elapsed := time.Since(started)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fallback error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("fallback wait took %v, want bounded by context deadline", elapsed)
	}
	select {
	case <-fallbackEntered:
	default:
		t.Fatal("fallback single-key read was never attempted")
	}
}

func TestSubscriptionRenderSettingsForDownloadPropagatesBatchError(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	batchErr := errors.New("forced batch read failure")
	var queries atomic.Int32
	registerSettingsQueryBlock(t, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "settings" {
			return
		}
		if queries.Add(1) == 1 {
			tx.AddError(batchErr)
		}
	})
	_, err := (&SettingService{}).GetSubscriptionRenderSettingsForDownload(t.Context())
	if !errors.Is(err, batchErr) {
		t.Fatalf("strict batch read error = %v, want %v", err, batchErr)
	}
	if got := queries.Load(); got != 1 {
		t.Fatalf("settings queries = %d, want only the failed batch read (no fallback)", got)
	}
}
