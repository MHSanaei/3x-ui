package inboundsummary

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRollupPrecedence(t *testing.T) {
	members := []Membership{{"FULL", false}, {"expired", true}, {"disabled", false}, {"near", true}, {"missing", true}, {"", true}}
	stats := []Traffic{{Email: "full", Total: 10, Up: 8, Down: 2}, {Email: "expired", ExpiryTime: 100}, {Email: "near", Total: 10, Up: 9, ExpiryTime: 101}}
	if got, want := Rollup(true, members, stats, 100, 2, 2), (Counts{Total: 6, Active: 2, Disabled: 1, Depleted: 2, Expiring: 1}); got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if got, want := Rollup(false, members, stats, 100, 2, 2), (Counts{Total: 6, Disabled: 5}); got != want {
		t.Fatalf("disabled inbound: got %+v want %+v", got, want)
	}
}

func TestRollupStrictThreshold(t *testing.T) {
	m := []Membership{{"a", true}}
	s := []Traffic{{Email: "a", Total: 10, Up: 8, ExpiryTime: 102}}
	if got := Rollup(true, m, s, 100, 2, 2); got.Expiring != 0 {
		t.Fatalf("threshold equality must not be expiring: %+v", got)
	}
}

func TestRollupLegacyCounterArithmetic(t *testing.T) {
	m := []Membership{{"negative", true}, {"large", true}}
	s := []Traffic{{Email: "negative", Total: 10, Up: 12, Down: -5}, {Email: "large", Total: 20, Up: 1 << 62, Down: 1 << 62}}
	if got, want := Rollup(true, m, s, 100, 0, 4), (Counts{Total: 2, Active: 1, Expiring: 1, Depleted: 1}); got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

func TestObserveSchedulesStrictTimeOnlyTransitions(t *testing.T) {
	members := []Membership{{"active", true}, {"disabled", false}}
	traffic := map[string]Traffic{"active": {ExpiryTime: 120}, "disabled": {ExpiryTime: 112}}
	counts, _, next := ObserveIndexed(true, members, traffic, nil, 100, 10, 0)
	if counts.Expiring != 0 || next != 111 {
		t.Fatalf("at 100 got %+v, next %d; want the strict warning boundary at 111", counts, next)
	}
	counts, _, next = ObserveIndexed(true, members, traffic, nil, 111, 10, 0)
	if counts.Expiring != 1 || next != 112 {
		t.Fatalf("at 111 got %+v, next %d; want disabled-client expiry at 112", counts, next)
	}
}

func TestRowDoesNotExposeMemberships(t *testing.T) {
	b, err := json.Marshal(Row{ID: 1, OnlineAttribution: "pending"})
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"settings", "clientStats", "email", "password", "subId"} {
		if strings.Contains(string(b), forbidden) {
			t.Fatalf("unexpected field %s: %s", forbidden, b)
		}
	}
	if !strings.Contains(string(b), `"online":null`) {
		t.Fatal("unknown online must be null")
	}
}
