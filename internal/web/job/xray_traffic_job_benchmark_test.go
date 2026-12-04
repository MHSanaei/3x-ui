package job

import (
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var splitMovedBenchmarkResult struct {
	moved  []*xray.ClientTraffic
	emails []string
	active map[string]bool
}

func BenchmarkSplitMovedClientTraffics(b *testing.B) {
	for _, count := range []int{1_000, 10_000, 50_000} {
		for _, percent := range []int{0, 1, 10, 50, 100} {
			b.Run(fmt.Sprintf("rows=%d/active=%d%%", count, percent), func(b *testing.B) {
				clients := make([]xray.ClientTraffic, count)
				rows := make([]*xray.ClientTraffic, count)
				for i := range clients {
					clients[i].Email = fmt.Sprintf("client-%d@example.test", i)
					if i*37%100 < percent {
						clients[i].Up, clients[i].Down = 1_024, 2_048
					}
					rows[i] = &clients[i]
				}
				b.ReportAllocs()
				for b.Loop() {
					splitMovedBenchmarkResult.moved, splitMovedBenchmarkResult.emails, splitMovedBenchmarkResult.active = splitMovedClientTraffics(rows)
				}
			})
		}
	}
}
