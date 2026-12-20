package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	noderuntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Reuses the two-node cycle fixture, measuring the master's target-node merge
// separately so outside ownership can vary without changing its reported workload.
func TestNodeSnapshotSharedCacheScale(t *testing.T) {
	if os.Getenv("XUI_SHARED_CACHE_BENCH") != "1" {
		t.Skip("set XUI_SHARED_CACHE_BENCH=1 and XUI_SCALE_TEST=1 or PostgreSQL to measure")
	}
	for _, n := range scaleSizes(t, 512, 4096) {
		for _, sharing := range []string{"none", "mixed", "all"} {
			t.Run(fmt.Sprintf("%d/8/2/%s", n, sharing), func(t *testing.T) {
				source, _ := snapshotSourceFixture(t, n, 8)
				db := database.GetDB()
				seedSnapshotMaster(t, source, 2)
				var clients []model.ClientRecord
				if err := db.Order("id").Find(&clients).Error; err != nil {
					t.Fatal(err)
				}
				shared := n
				switch sharing {
				case "none":
					shared = 0
				case "mixed":
					shared = n / 2
				}
				if shared < n {
					if err := db.Exec(`DELETE FROM client_inbounds WHERE inbound_id IN
						(SELECT id FROM inbounds WHERE node_id = 2) AND client_id >= ?`, clients[shared].Id).Error; err != nil {
						t.Fatal(err)
					}
				}
				svc := &InboundService{}
				rows, err := svc.getInboundsFromDB(source, 1)
				if err != nil {
					t.Fatal(err)
				}
				snap := &noderuntime.TrafficSnapshot{Inbounds: rows, StructuralRevision: "shared-scale-catalog"}
				startSerializedWriter(t)
				initBenchForeground(t, db)
				poll := func() {
					t.Helper()
					if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
						t.Fatal(err)
					}
				}
				for range 5 {
					poll()
				}
				active := make(map[string]bool)
				for _, client := range clients[:min(100, n)] {
					active[client.Email] = true
				}
				const samples = 24
				for _, scenario := range []string{"idle", "counters"} {
					meter := &snapshotQueryMeter{Interface: logger.Discard}
					oldLog := db.Logger
					db.Logger = meter
					stop := sampleForegroundWrites(t.Context())
					var times []time.Duration
					var allocated, allocs uint64
					for sample := range samples {
						if scenario == "counters" {
							for _, ib := range snap.Inbounds {
								for i := range ib.ClientStats {
									if active[ib.ClientStats[i].Email] {
										ib.ClientStats[i].Up = int64(sample+1) * 100
										ib.ClientStats[i].Down = int64(sample+1) * 200
									}
								}
							}
						}
						runtime.GC()
						var before, after runtime.MemStats
						runtime.ReadMemStats(&before)
						start := time.Now()
						poll()
						times = append(times, time.Since(start))
						runtime.ReadMemStats(&after)
						allocated += after.TotalAlloc - before.TotalAlloc
						allocs += after.Mallocs - before.Mallocs
					}
					foreground, err := stop()
					db.Logger = oldLog
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("SHARED scenario=%s sharing=%s n=%d inbounds=8 nodes=2 target_nodes=1 samples=%d cache_hits=%d sql=%.1f rows_read=%.0f rows_written=%.0f allocs=%d allocated=%d p50/p95/p99_ms=%s writer_%s",
						scenario, sharing, n, samples, max(int64(0), samples-meter.fullSettingsReads), float64(meter.count)/samples, float64(meter.readRows)/samples,
						float64(meter.writtenRows)/samples, allocs/samples, allocated/samples, metricPercentiles(times), foreground)
				}
				assertAccounting := func() {
					t.Helper()
					var traffic []xray.ClientTraffic
					if err := db.Order("email").Find(&traffic).Error; err != nil {
						t.Fatal(err)
					}
					if len(traffic) != n {
						t.Fatalf("traffic rows=%d, want %d", len(traffic), n)
					}
					type usage struct {
						Email    string
						Up, Down int64
						Enable   bool
					}
					var result []usage
					for _, row := range traffic {
						up, down := int64(0), int64(0)
						if active[row.Email] {
							up, down = samples*100, samples*200
						}
						if row.Up != up || row.Down != down || !row.Enable {
							t.Fatalf("accounting changed for %s: %d/%d/%v, want %d/%d/true", row.Email, row.Up, row.Down, row.Enable, up, down)
						}
						result = append(result, usage{row.Email, row.Up, row.Down, row.Enable})
					}
					wire, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					t.Logf("ACCOUNTING sharing=%s n=%d digest=%x", sharing, n, sha256.Sum256(wire))
				}
				assertAccounting()
				var sibling model.Inbound
				if err := db.Where("node_id = ?", 2).First(&sibling).Error; err != nil {
					t.Fatal(err)
				}
				for _, event := range []string{"detach", "attach", "cold recovery"} {
					if err := runSerializedTx(func(tx *gorm.DB) error {
						switch event {
						case "detach":
							return tx.Exec("DELETE FROM client_inbounds WHERE client_id = ? AND inbound_id IN (SELECT id FROM inbounds WHERE node_id = 2)", clients[0].Id).Error
						case "attach":
							return tx.Create(&model.ClientInbound{ClientId: clients[0].Id, InboundId: sibling.Id}).Error
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if event == "cold recovery" {
						if err := svc.RetainNodeSnapshotCaches(nil); err != nil {
							t.Fatal(err)
						}
					}
					start := time.Now()
					poll()
					t.Logf("RECOVERY sharing=%s n=%d event=%s ms=%.2f", sharing, n, event, float64(time.Since(start).Microseconds())/1000)
					assertAccounting()
				}
			})
		}
	}
}
