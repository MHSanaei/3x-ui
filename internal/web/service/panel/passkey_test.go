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
	var store PasskeyChallenges
	now := time.Now()
	for i := 0; i < 1024; i++ {
		flow := PasskeyFlow{Origin: "https://panel.test", UserID: 1, Deadline: now.Add(time.Duration(i+1) * time.Second)}
		if !store.Put(fmt.Sprintf("k%d", i), flow) {
			t.Fatalf("fill %d rejected", i)
		}
	}
	if !store.Put("new", PasskeyFlow{Origin: "https://panel.test", UserID: 1, Deadline: now.Add(time.Hour)}) {
		t.Fatal("full store rejected a new ceremony")
	}
	if _, ok := store.Take("k0", "https://panel.test", 1); ok {
		t.Fatal("oldest ceremony was not evicted")
	}
	if _, ok := store.Take("new", "https://panel.test", 1); !ok {
		t.Fatal("new ceremony missing")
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
	if err := s.UpdateUser(user.Id, "renamed", "new password value"); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 0 {
		t.Fatalf("UpdateUser left %d passkeys", got)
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
