package panel

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xlzd/gotp"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
)

func TestUpdateUserWithEpochRollsBackOnTwoFactorWriteFailure(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	svc := &UserService{}
	if err := svc.UpdateFirstUser("epoch-admin", "old-password"); err != nil {
		t.Fatal(err)
	}
	const secret = "JBSWY3DPEHPK3PXP"
	if err := svc.settingService.SetTwoFactorToken(secret); err != nil {
		t.Fatal(err)
	}
	if err := svc.settingService.SetTwoFactorEnable(true); err != nil {
		t.Fatal(err)
	}
	user, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	fail := errors.New("injected 2FA token write failure")
	db := database.GetDB()
	key := model.Passkey{UserID: user.Id, CredentialID: "rollback"}
	if err := db.Create(&key).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().Before("gorm:update").Register("test:fail_two_factor_token", func(tx *gorm.DB) {
		if setting, ok := tx.Statement.Dest.(*model.Setting); ok && setting.Key == "twoFactorToken" {
			_ = tx.AddError(fail)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove("test:fail_two_factor_token") })
	if _, err := svc.UpdateUserWithEpoch(user.Id, user.LoginEpoch, "new-admin", "new-password"); !errors.Is(err, fail) {
		t.Fatalf("credential update returned %v, want injected failure", err)
	}
	after, err := svc.GetFirstUser()
	if err != nil {
		t.Fatal(err)
	}
	if after.LoginEpoch != user.LoginEpoch || after.Username != user.Username || after.Password != user.Password {
		t.Fatal("failed 2FA write committed credential changes")
	}
	if keys, err := svc.Passkeys(user.Id); err != nil || len(keys) != 1 || keys[0] != key {
		t.Fatalf("failed 2FA write changed passkeys: %v", err)
	}
	if enabled, err := svc.settingService.GetTwoFactorEnable(); err != nil || !enabled {
		t.Fatalf("failed 2FA write disabled 2FA: %v (%v)", enabled, err)
	}
	if token, err := svc.settingService.GetTwoFactorToken(); err != nil || token != secret {
		t.Fatalf("failed 2FA write altered the 2FA secret: %v", err)
	}
}

// install.sh replaces the credentials only while this reports true, and before
// the first start a database holds no user at all.
func TestHasDefaultCredential(t *testing.T) {
	hash := func(t *testing.T, password string) string {
		t.Helper()
		h, err := crypto.HashPasswordAsBcrypt(password)
		if err != nil {
			t.Fatalf("hash: %v", err)
		}
		return h
	}
	cases := []struct {
		name string
		user *model.User
		want bool
	}{
		{name: "no user before the first start", user: nil, want: true},
		{name: "legacy admin/admin", user: &model.User{Username: "admin", Password: hash(t, "admin")}, want: true},
		{name: "chosen credentials", user: &model.User{Username: "admin", Password: hash(t, "s3cret-Pass")}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			if err := database.GetDB().Where("1 = 1").Delete(&model.User{}).Error; err != nil {
				t.Fatalf("clear users: %v", err)
			}
			if tc.user != nil {
				if err := database.GetDB().Create(tc.user).Error; err != nil {
					t.Fatalf("create user: %v", err)
				}
			}
			got, err := (&UserService{}).HasDefaultCredential()
			if err != nil || got != tc.want {
				t.Fatalf("HasDefaultCredential() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// The login route refuses names over MaxUsernameLength unread, so storing one would lock
// the admin out of their own panel.
func TestUserSettersRefuseNamesTheLoginRouteRefuses(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	svc := &UserService{}
	if err := svc.UpdateFirstUser("admin", "s3cret-Pass"); err != nil {
		t.Fatalf("UpdateFirstUser: %v", err)
	}
	var user model.User
	if err := database.GetDB().First(&user).Error; err != nil {
		t.Fatalf("load user: %v", err)
	}
	long := strings.Repeat("a", MaxUsernameLength+1)
	if err := svc.UpdateFirstUser(long, "s3cret-Pass"); err == nil {
		t.Fatal("UpdateFirstUser stored a name the login route refuses")
	}
	if _, err := svc.UpdateUserWithEpoch(user.Id, user.LoginEpoch, long, "s3cret-Pass"); err == nil {
		t.Fatal("UpdateUserWithEpoch stored a name the login route refuses")
	}
	var stored model.User
	if err := database.GetDB().First(&stored, user.Id).Error; err != nil || stored.Username != "admin" {
		t.Fatalf("stored username = %q (%v), want it unchanged", stored.Username, err)
	}
}

// A stored 2FA secret in a form gotp cannot decode made every login panic (HTTP 500).
func TestCheckUserTwoFactorSecretForms(t *testing.T) {
	cases := []struct {
		name, stored, codeSecret string
		want                     bool
	}{
		{"canonical", "JBSWY3DPEHPK3PXP", "JBSWY3DPEHPK3PXP", true},
		{"lower case", "jbswy3dpehpk3pxp", "JBSWY3DPEHPK3PXP", true},
		{"not base32", "totp-secret", "JBSWY3DPEHPK3PXP", false},
		{"empty secret", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			svc := &UserService{}
			if err := svc.UpdateFirstUser("admin", "s3cret-Pass"); err != nil {
				t.Fatalf("UpdateFirstUser: %v", err)
			}
			if err := svc.settingService.SetTwoFactorEnable(true); err != nil {
				t.Fatal(err)
			}
			if err := svc.settingService.SetTwoFactorToken(tc.stored); err != nil {
				t.Fatal(err)
			}
			code := gotp.NewDefaultTOTP(tc.codeSecret).AtTime(time.Now())
			user, err := svc.CheckUser("admin", "s3cret-Pass", code)
			if got := err == nil && user != nil; got != tc.want {
				t.Fatalf("CheckUser with stored secret %q: ok = %v (%v), want %v", tc.stored, got, err, tc.want)
			}
		})
	}
}
