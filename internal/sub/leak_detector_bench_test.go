package sub

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"testing"
	"time"
)

func fillLeakDetector(d *subLeakDetector, keys, ipsPerKey int) {
	for i := 0; i < keys; i++ {
		key := leakTestKey(fmt.Sprintf("bench-sub-%d", i))
		for j := 0; j < ipsPerKey; j++ {
			d.observe(key, fmt.Sprintf("198.51.%d.%d", (i/200)%250, (i+j)%250+1))
		}
	}
}

func leakObserveForBench(d *subLeakDetector, key [32]byte, ip string) bool {
	if d == nil {
		return false
	}
	_, hit := d.observe(key, ip)
	return hit
}

func TestSubLeakDetectorRetainedHeapBudget(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	d := newUnthrottledLeakDetector(5, 24*time.Hour)
	d.now = func() time.Time { return now }
	fillLeakDetector(d, d.capacity, 2)
	assertLeakAccounting(t, d)

	runtime.GC()
	runtime.ReadMemStats(&after)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if retained < 0 {
		retained = 0
	}
	t.Logf("saturated detector retained heap: %.1f MiB (%.0f bytes) for %d buckets / %d addresses",
		float64(retained)/(1<<20), float64(retained), len(d.buckets), d.totalIPs)
	runtime.KeepAlive(d)
	if retained > 32<<20 {
		t.Fatalf("retained heap = %d bytes, want <= 32 MiB", retained)
	}
}

func TestSubLeakDetectorAgedHeapBudget(t *testing.T) {
	now := time.Unix(1, 0)
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	d := newUnthrottledLeakDetector(100, time.Hour)
	d.now = func() time.Time { return now }
	keyFor := func(i int) (key [32]byte) {
		binary.LittleEndian.PutUint64(key[:], uint64(i+1))
		return key
	}
	refresh := func() {
		for i := range d.capacity {
			d.observe(keyFor(i), "198.51.100.1")
		}
	}
	var addresses [100]string
	for i := range addresses {
		addresses[i] = fmt.Sprintf("203.0.113.%d", i+1)
	}
	refresh()
	const cohortSize = 256
	for start := 0; start < d.capacity; start += cohortSize {
		for i := start; i < start+cohortSize; i++ {
			for _, ip := range addresses {
				d.observe(keyFor(i), ip)
			}
		}
		assertLeakAccounting(t, d)
		now = now.Add(30 * time.Minute)
		refresh()
		now = now.Add(30*time.Minute + time.Second)
		refresh()
		assertLeakAccounting(t, d)
		if d.totalIPs != d.capacity {
			t.Fatalf("aged cohort retained %d addresses, want %d", d.totalIPs, d.capacity)
		}
		for _, bucket := range d.buckets {
			if cap(bucket.ips) > 2*len(bucket.ips) {
				t.Fatalf("aged bucket length=%d capacity=%d", len(bucket.ips), cap(bucket.ips))
			}
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	t.Logf("aged detector retained heap: %.2f MiB for %d buckets", float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/(1<<20), len(d.buckets))
	runtime.KeepAlive(d)
	if retained := int64(after.HeapAlloc) - int64(before.HeapAlloc); retained > 32<<20 {
		t.Fatalf("aged detector retained %d bytes, want <= 32 MiB", retained)
	}
}

func BenchmarkSubLeakDetectorObservation(b *testing.B) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{"disabled", false},
		{"enabled_representative_10k", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var d *subLeakDetector
			if tc.enabled {
				d = newUnthrottledLeakDetector(5, 24*time.Hour)
				d.now = func() time.Time { return now }
				fillLeakDetector(d, 10000, 2)
			}
			key := leakTestKey("bench-hot")
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				leakObserveForBench(d, key, "198.51.100.250")
			}
		})
	}
}

func BenchmarkSubLeakDetectorSaturatedChurn(b *testing.B) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	d := newUnthrottledLeakDetector(5, 24*time.Hour)
	d.now = func() time.Time { return now }
	fillLeakDetector(d, d.capacity, 2)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		key := leakTestKey(fmt.Sprintf("churn-%d", i%d.capacity))
		d.observe(key, fmt.Sprintf("203.0.%d.%d", (i/d.capacity)%250, i%250+1))
	}
}
