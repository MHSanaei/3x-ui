package service

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v4/process"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSQLiteMembershipTriggerBulkCost(t *testing.T) {
	if os.Getenv("XUI_SQLITE_MEMBERSHIP_COST") != "1" || os.Getenv("XUI_DB_TYPE") == "postgres" {
		t.Skip("set XUI_SQLITE_MEMBERSHIP_COST=1 on SQLite to measure the bulk trigger cost")
	}
	path := filepath.Join(t.TempDir(), "membership-cost.db")
	dbtest.InitDB(t, path)
	db := database.GetDB()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	exec := func(statement string) {
		t.Helper()
		if err := db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec("PRAGMA wal_autocheckpoint=0")
	links := seedMembershipBenchmark(t, db)
	var ddl []struct{ Name, SQL string }
	if err := db.Table("sqlite_master").Select("name, sql").
		Where("type = ? AND tbl_name = ? AND name LIKE ?", "trigger", "client_inbounds", "membership_revision_%").
		Order("name").Find(&ddl).Error; err != nil {
		t.Fatal(err)
	}
	if len(ddl) != 3 || len(links) != 46000 {
		t.Fatalf("want 3 revision triggers and 46000 target links, got %d and %d", len(ddl), len(links))
	}
	const target = "inbound_id IN (SELECT id FROM inbounds WHERE node_id = 1)"
	initBenchForeground(t, db)
	startSerializedWriter(t)

	proc, err := process.NewProcess(int32(os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	cpu := func() (float64, error) {
		times, err := proc.Times()
		if err != nil {
			return 0, err
		}
		return times.User + times.System, nil
	}
	type trial struct {
		wall, cpu []time.Duration
		wal       int64
		writer    foregroundLatencies
	}
	measurements := [2][3]trial{}
	exec("DELETE FROM client_inbounds WHERE " + target)
	stages := []struct {
		name  string
		write func(*gorm.DB) *gorm.DB
	}{
		{"insert", func(tx *gorm.DB) *gorm.DB { return tx.CreateInBatches(slices.Clone(links), 200) }},
		{"update", func(tx *gorm.DB) *gorm.DB {
			return tx.Model(&model.ClientInbound{}).Where(target).Update("flow_override", "xtls-rprx-vision")
		}},
		{"delete", func(tx *gorm.DB) *gorm.DB { return tx.Where(target).Delete(&model.ClientInbound{}) }},
	}
	triggered := true
	const trialsPerMode = 24
	for sample := range 2 * trialsPerMode {
		mode := (sample / 2) % 2
		enable := mode == 0
		if enable != triggered {
			for _, row := range ddl {
				if enable {
					exec(row.SQL)
				} else {
					exec("DROP TRIGGER " + row.Name)
				}
			}
			triggered = enable
		}
		for stage, step := range stages {
			exec("PRAGMA wal_checkpoint(TRUNCATE)")
			stats := &measurements[mode][stage]
			started := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				done <- submitTrafficWriteBackground(func() error {
					beforeCPU, err := cpu()
					if err != nil {
						return err
					}
					start := time.Now()
					close(started)
					if err := db.Transaction(func(tx *gorm.DB) error {
						result := step.write(tx)
						if result.Error != nil {
							return result.Error
						}
						if result.RowsAffected != int64(len(links)) {
							return fmt.Errorf("%s affected %d rows, want %d", step.name, result.RowsAffected, len(links))
						}
						return nil
					}); err != nil {
						return err
					}
					stats.wall = append(stats.wall, time.Since(start))
					afterCPU, err := cpu()
					if err != nil {
						return err
					}
					stats.cpu = append(stats.cpu, time.Duration((afterCPU-beforeCPU)*float64(time.Second)))
					info, err := os.Stat(path + "-wal")
					if err != nil {
						return err
					}
					stats.wal += info.Size()
					return nil
				})
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("%s did not start: %v", step.name, err)
			}
			queued := time.Now()
			var waited time.Duration
			writerErr := runSerializedTx(func(tx *gorm.DB) error {
				waited = time.Since(queued)
				return tx.Exec(benchForegroundUpdate).Error
			})
			total := time.Since(queued)
			if err := <-done; err != nil || writerErr != nil {
				t.Fatalf("%s: bulk=%v, foreground=%v", step.name, err, writerErr)
			}
			stats.writer.wait = append(stats.writer.wait, waited)
			stats.writer.total = append(stats.writer.total, total)
		}
	}
	for i, mode := range []string{"revision-triggers", "control"} {
		for stage, step := range stages {
			stats := measurements[i][stage]
			if len(stats.wall) != trialsPerMode || len(stats.writer.wait) != trialsPerMode {
				t.Fatalf("insufficient %s/%s observations: %+v", mode, step.name, stats)
			}
			t.Logf("SQLITE_MEMBERSHIP mode=%s stage=%s edges=%d trials=%d wall_p50/p95/p99_ms=%s cpu_p50/p95/p99_ms=%s wal_B/op=%d %s",
				mode, step.name, len(links), len(stats.wall), metricPercentiles(stats.wall), metricPercentiles(stats.cpu), stats.wal/int64(len(stats.wall)), stats.writer)
		}
	}
}
