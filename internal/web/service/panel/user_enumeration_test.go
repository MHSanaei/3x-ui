package panel

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
)

func TestCheckUserUnknownUsernameBurnsCredentialComparison(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	svc := &UserService{}
	if err := svc.UpdateFirstUser("timing-admin", "s3cret-Pass"); err != nil {
		t.Fatalf("UpdateFirstUser: %v", err)
	}

	cost, err := bcrypt.Cost([]byte(dummyCredentialHash))
	if err != nil {
		t.Fatalf("dummyCredentialHash does not parse: %v", err)
	}
	if cost != bcrypt.DefaultCost {
		t.Fatalf("dummyCredentialHash cost = %d, want bcrypt.DefaultCost (%d)", cost, bcrypt.DefaultCost)
	}
	if crypto.CheckPasswordHash(dummyCredentialHash, "s3cret-Pass") {
		t.Fatal("dummyCredentialHash matched a password; it must be the hash of a discarded preimage")
	}

	start := time.Now()
	user, err := svc.CheckUser("no-such-user", "whatever-password", "")
	elapsed := time.Since(start)
	if user != nil || err == nil || err.Error() != "invalid credentials" {
		t.Fatalf("CheckUser(unknown username) = %v, %v; want nil, \"invalid credentials\"", user, err)
	}
	if elapsed < 10*time.Millisecond {
		t.Fatalf("CheckUser(unknown username) took %v; the bcrypt timing equalizer did not run", elapsed)
	}
	if _, err := svc.CheckUser("timing-admin", "s3cret-Pass", ""); err != nil {
		t.Fatalf("known username with the right password failed: %v", err)
	}
	if _, err := svc.CheckUser("timing-admin", "wrong-password", ""); err == nil || err.Error() != "invalid credentials" {
		t.Fatalf("known username with a wrong password = %v; want \"invalid credentials\"", err)
	}
}
