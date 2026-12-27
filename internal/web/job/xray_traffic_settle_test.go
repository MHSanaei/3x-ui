package job

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestXrayTrafficSettleOutgoingCoreCommitsPendingAndFinalSample(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	db := database.GetDB()
	inbound := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := xray.ClientTraffic{Email: "retry@example", InboundId: inbound.Id, Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	fake, _, backendPort := startTrafficRetryStats(t)
	_, _ = startTrafficRetryCoreFixture(t, backendPort, "core")
	job := NewXrayTrafficJob()
	assertTotals := func(want int64) {
		t.Helper()
		var got xray.ClientTraffic
		if err := db.First(&got, client.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.Up != want || got.Down != 2*want {
			t.Fatalf("client traffic up/down = %d/%d, want %d/%d", got.Up, got.Down, want, 2*want)
		}
	}

	fake.counter.Store(0)
	job.Run()
	assertTotals(0)
	fake.counter.Store(100)
	job.Run()
	assertTotals(100)

	fake.counter.Store(220)
	if err := job.SettleOutgoingCore(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertTotals(220)
	if job.pending != nil {
		t.Fatal("settlement left a pending sample")
	}

	const fail = "test:settle_fail_client_traffic"
	if err := db.Callback().Raw().Before("gorm:raw").Register(fail, func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
			_ = tx.AddError(errors.New("injected client traffic write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	fake.counter.Store(300)
	job.Run()
	assertTotals(220)
	if job.pending == nil {
		t.Fatal("failed commit did not keep the sample pending")
	}
	if err := db.Callback().Raw().Remove(fail); err != nil {
		t.Fatal(err)
	}
	fake.counter.Store(360)
	if err := job.SettleOutgoingCore(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertTotals(360)
	if job.pending != nil {
		t.Fatal("settlement did not clear the pending sample after retry")
	}

	if err := job.SettleOutgoingCore(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertTotals(360)
}

func TestXrayTrafficSettleOutgoingCoreHonorsContextWhileCollectorBusy(t *testing.T) {
	job := NewXrayTrafficJob()
	job.runMu.Lock()
	defer job.runMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err := job.SettleOutgoingCore(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SettleOutgoingCore error = %v, want context deadline exceeded", err)
	}
}
