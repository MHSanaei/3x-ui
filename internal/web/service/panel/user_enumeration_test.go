package panel

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

// The unknown name is compared with the known one, so a slow or busy machine moves both.
func TestCheckUserTakesAsLongForAnUnknownUsername(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	svc := &UserService{}
	if err := svc.UpdateFirstUser("timing-admin", "s3cret-Pass"); err != nil {
		t.Fatalf("UpdateFirstUser: %v", err)
	}
	fastest := map[string]time.Duration{"timing-admin": time.Hour, "no-such-user": time.Hour}
	for range 5 {
		for username, best := range fastest {
			start := time.Now()
			_, err := svc.CheckUser(username, "wrong-password", "")
			fastest[username] = min(best, time.Since(start))
			if err == nil || err.Error() != "invalid credentials" {
				t.Fatalf("CheckUser(%q) = %v, want \"invalid credentials\"", username, err)
			}
		}
	}
	known, unknown := fastest["timing-admin"], fastest["no-such-user"]
	if unknown < known*2/3 || unknown > known*3/2 {
		t.Fatalf("a wrong password took %v for a known username and %v for an unknown one", known, unknown)
	}
}
