package panel

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestInviteSingleUseAndExpiry(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	owner := model.User{Username: "owner"}
	if err := database.GetDB().Create(&owner).Error; err != nil {
		t.Fatal(err)
	}
	var s UserService
	now := time.Now()
	token, err := s.NewInvite(&owner, "second@example.org", now)
	if err != nil {
		t.Fatal(err)
	}
	const password = "long test password"
	if err = s.AcceptInvite(token, password, now.Add(12*time.Hour)); !errors.Is(err, ErrInvalidInvite) {
		t.Fatalf("expired: %v", err)
	}
	if err = s.AcceptInvite(token, password, now.Add(12*time.Hour-time.Second)); err != nil {
		t.Fatal(err)
	}
	if err = s.AcceptInvite(token, "another password", now); !errors.Is(err, ErrInvalidInvite) {
		t.Fatalf("replayed: %v", err)
	}
	user, err := s.CheckUser("second@example.org", password, "")
	if err != nil || user.Id == owner.Id || user.InboundOwnerID() != owner.Id {
		t.Fatalf("wrong admin or workspace: %v", err)
	}
}

func TestInvitationDoesNotShareOwnerTOTP(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	var svc UserService
	if err := svc.UpdateFirstUser("primary", "owner password"); err != nil {
		t.Fatal(err)
	}
	owner, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	const secret = "JBSWY3DPEHPK3PXP"
	if err = svc.settingService.SetTwoFactorToken(secret); err != nil {
		t.Fatal(err)
	}
	if err = svc.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := svc.NewInvite(owner, "member@example.org", now)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.AcceptInvite(token, "member password", now); err != nil {
		t.Fatal(err)
	}
	user, err := svc.CheckUser("member@example.org", "member password", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.UpdateUser(user.Id, user.Username, "updated password"); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.CheckUser(owner.Username, "owner password", ""); got != nil || err == nil || err.Error() != "invalid 2fa code" {
		t.Fatal("owner TOTP no longer required")
	}
	if err = svc.RevokeAdmin(owner, user.Username, false); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.CheckUser(user.Username, "updated password", ""); got != nil || err == nil || err.Error() != "invalid credentials" {
		t.Fatal("removed account still has access")
	}
}

func TestWithdrawnInvitationCannotBeRedeemed(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	var svc UserService
	if err := svc.UpdateFirstUser("primary", "owner password"); err != nil {
		t.Fatal(err)
	}
	owner, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token, err := svc.NewInvite(owner, "withdraw@example.org", now)
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.RevokeAdmin(owner, "withdraw@example.org", true); err != nil {
		t.Fatal(err)
	}
	if err = svc.AcceptInvite(token, "member password", now); !errors.Is(err, ErrInvalidInvite) {
		t.Fatalf("withdrawn link accepted: %v", err)
	}
}
