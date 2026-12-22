package panel

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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

func TestPasskeyChallengeStoreEvictsOldestWhenFull(t *testing.T) {
	const origin = "https://panel.test"
	for _, tc := range []struct {
		name             string
		userID, capacity int
	}{
		{"login", 0, 1024},
		{"enrollment", 1, 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store PasskeyChallenges
			start := time.Now().Add(time.Minute)
			put := func(key string, n int) {
				t.Helper()
				if !store.Put(key, PasskeyFlow{Origin: origin, UserID: tc.userID, Deadline: start.Add(time.Duration(n) * time.Second)}) {
					t.Fatalf("rejected %s", key)
				}
			}
			for i := range tc.capacity {
				put(fmt.Sprint(i), i)
			}
			pool, _ := store.pool(tc.userID)
			if got := len(pool); got != tc.capacity {
				t.Fatalf("filled pool has %d entries, want %d", got, tc.capacity)
			}
			put("0", tc.capacity)
			if got := len(pool); got != tc.capacity {
				t.Fatalf("retry left %d entries, want %d", got, tc.capacity)
			}
			put("new", tc.capacity+1)
			if got := len(pool); got != tc.capacity {
				t.Fatalf("overflow left %d entries, want %d", got, tc.capacity)
			}
			if _, ok := store.Take("1", origin, tc.userID); ok {
				t.Fatal("oldest entry survived eviction")
			}
			for _, key := range []string{"new", "0", fmt.Sprint(tc.capacity - 1)} {
				if _, ok := store.Take(key, origin, tc.userID); !ok {
					t.Fatalf("lost entry %s", key)
				}
			}
		})
	}
}

func TestCredentialChangeRemovesPasskeys(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	var s UserService
	user, err := s.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	credID := 0
	seed := func() {
		t.Helper()
		credID++
		row := &model.Passkey{UserID: user.Id, Name: "k", Origin: "https://panel.example.org", Handle: "h", CredentialID: fmt.Sprintf("cred-%d", credID), Credential: "{}"}
		if err := database.GetDB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	count := func() int64 {
		t.Helper()
		var n int64
		if err := database.GetDB().Model(&model.Passkey{}).Where("user_id = ?", user.Id).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	seed()
	if _, err := s.UpdateUserWithEpoch(user.Id, user.LoginEpoch, "renamed", "new password value"); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 0 {
		t.Fatalf("UpdateUserWithEpoch left %d passkeys", got)
	}
	seed()
	if err := s.UpdateFirstUser("renamed-again", "another password"); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 0 {
		t.Fatalf("UpdateFirstUser left %d passkeys", got)
	}
}

func TestPasskeyChallengeCapacityIsolated(t *testing.T) {
	var store PasskeyChallenges
	const origin = "https://panel.test"
	start := time.Now().Add(time.Minute)
	store.Put("enroll", PasskeyFlow{Origin: origin, UserID: 1, Deadline: start})
	for i := range 1024 {
		store.Put(fmt.Sprint(i), PasskeyFlow{Origin: origin, Deadline: start.Add(time.Duration(i+1) * time.Second)})
	}
	store.Put("1", PasskeyFlow{Origin: origin, Deadline: start.Add(time.Hour)})
	if _, ok := store.Take("0", origin, 0); !ok {
		t.Error("login retry evicted another session")
	}
	store.Put("more", PasskeyFlow{Origin: origin})
	store.Put("overflow", PasskeyFlow{Origin: origin})
	if _, ok := store.Take("enroll", origin, 1); !ok {
		t.Error("anonymous logins evicted an authenticated enrollment")
	}
}
