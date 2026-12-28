package trafficalert

import (
	"reflect"
	"testing"
	"time"
)

var firstCheck = time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)

type check struct {
	minute int
	used   map[int]int64
	want   []Offender
}

func runChecks(t *testing.T, d *Detector, limit int64, checks []check) {
	t.Helper()
	for _, c := range checks {
		counters := make([]Counter, 0, len(c.used))
		for id, used := range c.used {
			counters = append(counters, Counter{ID: id, Used: used})
		}
		got := d.Observe(firstCheck.Add(time.Duration(c.minute)*time.Minute), limit, counters)
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("minute %d: reported %v, want %v", c.minute, got, c.want)
		}
	}
}

func TestDetectorCountsOnlyBytesUsedInsideTheWindow(t *testing.T) {
	d := New(3*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 500}},
		{minute: 1, used: map[int]int64{1: 540}},
		{minute: 2, used: map[int]int64{1: 580}},
		{minute: 3, used: map[int]int64{1: 600}},
		{minute: 4, used: map[int]int64{1: 641}, want: []Offender{{ID: 1, Bytes: 101}}},
	})
}

func TestDetectorTakesARowFirstSeenLaterAsABaseline(t *testing.T) {
	d := New(3*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 0}},
		{minute: 1, used: map[int]int64{1: 0, 2: 900}},
		{minute: 2, used: map[int]int64{1: 0, 2: 950}},
		{minute: 3, used: map[int]int64{1: 0, 2: 1060}, want: []Offender{{ID: 2, Bytes: 160}}},
	})
}

func TestDetectorCountsNothingForACounterThatWentBack(t *testing.T) {
	d := New(3*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 0}},
		{minute: 1, used: map[int]int64{1: 80}},
		{minute: 2, used: map[int]int64{1: 5}},
		{minute: 3, used: map[int]int64{1: 30}, want: []Offender{{ID: 1, Bytes: 105}}},
	})
}

func TestDetectorDropsHistoryAfterAMissedCheck(t *testing.T) {
	d := New(5*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 0}},
		{minute: 1, used: map[int]int64{1: 90}},
		{minute: 4, used: map[int]int64{1: 590}},
		{minute: 5, used: map[int]int64{1: 610}},
		{minute: 6, used: map[int]int64{1: 700}, want: []Offender{{ID: 1, Bytes: 110}}},
	})
}

func TestDetectorReportsAClientOncePerEpisode(t *testing.T) {
	t.Run("staying over the limit is one episode", func(t *testing.T) {
		d := New(2*time.Minute, time.Minute)
		checks := []check{
			{minute: 0, used: map[int]int64{1: 0}},
			{minute: 1, used: map[int]int64{1: 150}, want: []Offender{{ID: 1, Bytes: 150}}},
		}
		used := int64(150)
		for minute := 2; minute <= 70; minute++ {
			used += 150
			checks = append(checks, check{minute: minute, used: map[int]int64{1: used}})
		}
		checks = append(checks,
			check{minute: 71, used: map[int]int64{1: used}},
			check{minute: 72, used: map[int]int64{1: used}},
			check{minute: 73, used: map[int]int64{1: used + 150}, want: []Offender{{ID: 1, Bytes: 150}}},
		)
		runChecks(t, d, 100, checks)
	})

	t.Run("a second episode waits out the hour", func(t *testing.T) {
		d := New(2*time.Minute, time.Minute)
		checks := []check{
			{minute: 0, used: map[int]int64{1: 0}},
			{minute: 1, used: map[int]int64{1: 150}, want: []Offender{{ID: 1, Bytes: 150}}},
			{minute: 2, used: map[int]int64{1: 150}},
			{minute: 3, used: map[int]int64{1: 150}},
		}
		used := int64(150)
		for minute := 4; minute <= 60; minute++ {
			used += 150
			checks = append(checks, check{minute: minute, used: map[int]int64{1: used}})
		}
		used += 150
		checks = append(checks, check{minute: 61, used: map[int]int64{1: used}, want: []Offender{{ID: 1, Bytes: 300}}})
		runChecks(t, d, 100, checks)
	})
}

func TestDetectorKeepsADayLongWindowInSixtyCounters(t *testing.T) {
	d := New(24*time.Hour, time.Minute)
	checks := []check{{minute: 0, used: map[int]int64{1: 0, 2: 0}}}
	for minute := 1; minute <= 1441; minute++ {
		c := check{minute: minute, used: map[int]int64{1: 90, 2: 90}}
		switch minute {
		case 1440:
			c.used[1] = 110
			c.want = []Offender{{ID: 1, Bytes: 110}}
		case 1441:
			c.used[1], c.used[2] = 110, 110
		}
		checks = append(checks, c)
	}
	runChecks(t, d, 100, checks[:1441])
	if got := len(d.clients[1].ring); got != 60 {
		t.Fatalf("a day-long window holds %d counters per client, want 60", got)
	}
	runChecks(t, d, 100, checks[1441:])
}

func TestDetectorListsTheHeaviestClientFirst(t *testing.T) {
	d := New(3*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 0, 2: 0, 3: 0, 4: 0}},
		{minute: 1, used: map[int]int64{1: 200, 2: 900, 3: 200, 4: 100}, want: []Offender{
			{ID: 2, Bytes: 900}, {ID: 1, Bytes: 200}, {ID: 3, Bytes: 200},
		}},
	})
}

func TestDetectorForgetsAClientThatIsGone(t *testing.T) {
	d := New(3*time.Minute, time.Minute)
	runChecks(t, d, 100, []check{
		{minute: 0, used: map[int]int64{1: 0, 2: 0}},
		{minute: 1, used: map[int]int64{1: 50, 2: 50}},
		{minute: 2, used: map[int]int64{2: 60}},
	})
	if _, kept := d.clients[1]; kept || len(d.clients) != 1 {
		t.Fatalf("clients still tracked: %d (deleted client kept: %t), want only the remaining one", len(d.clients), kept)
	}
}
