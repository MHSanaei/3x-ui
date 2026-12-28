package database

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func BenchmarkSnapshotRevisionCatalogCounters(b *testing.B) {
	clients := make([]model.Client, 2500)
	for i := range clients {
		clients[i] = model.Client{Email: fmt.Sprintf("client-%d", i), ID: fmt.Sprintf("uuid-%d", i), Enable: true, TotalGB: 1 << 30}
	}
	settings, err := json.Marshal(map[string]any{"clients": clients})
	if err != nil {
		b.Fatal(err)
	}
	for _, dialect := range []string{DialectSQLite, DialectPostgres} {
		b.Run(dialect, func(b *testing.B) {
			for _, mode := range []string{"scoped", "generic-baseline"} {
				b.Run(mode, func(b *testing.B) {
					db, _ := snapshotRevisionDDLDB(b, dialect)
					if mode == "generic-baseline" {
						replaceScopedInboundsTriggerWithGeneric(b, db, dialect)
					}
					for i := range 8 {
						if err := db.Create(&model.Inbound{Tag: fmt.Sprintf("catalog-%d", i), Settings: string(settings)}).Error; err != nil {
							b.Fatal(err)
						}
					}
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						if err := db.Exec("UPDATE inbounds SET up = up + 1, down = down + 1").Error; err != nil {
							b.Fatal(err)
						}
					}
					b.ReportMetric(8, "rows/op")
					b.ReportMetric(float64(8*len(settings)), "config-bytes/op")
				})
			}
		})
	}
}
