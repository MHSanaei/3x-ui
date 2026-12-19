package panel

import (
	"testing"
	"time"
)

func TestPasskeyChallengeIsBoundAndSingleUse(t *testing.T) {
	var store PasskeyChallenges
	for _, tc := range []struct {
		session, origin string
		id              int
		expired, ok     bool
	}{
		{"other", "https://panel.test", 1, false, false},
		{"session", "https://other.test", 1, false, false},
		{"session", "https://panel.test", 0, false, false},
		{"session", "https://panel.test", 1, true, false},
		{"session", "https://panel.test", 1, false, true},
	} {
		flow := PasskeyFlow{Origin: "https://panel.test", UserID: 1, Name: "Laptop"}
		if tc.expired {
			flow.Deadline = time.Now().Add(-time.Minute)
		}
		if !store.Put("session", flow) {
			t.Fatal("store full")
		}
		got, ok := store.Take(tc.session, tc.origin, tc.id)
		if ok != tc.ok || ok && got.Name != "Laptop" {
			t.Fatalf("%+v: got %q, ok=%t", tc, got.Name, ok)
		}
		if _, again := store.Take(tc.session, tc.origin, tc.id); again {
			t.Fatal("accepted replay")
		}
	}
}
