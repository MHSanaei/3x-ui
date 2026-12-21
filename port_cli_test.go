package main

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/panel"
)

// A refused port must make `x-ui setting` fail (#7726), while the other options
// in the same command still apply as before.
func TestUpdateSettingRefusedPortFails(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	dbtest.InitDB(t, config.GetDBPath())
	s := &service.SettingService{}
	before, err := s.GetPort()
	if err != nil {
		t.Fatalf("GetPort: %v", err)
	}

	err = updateSetting(70000, "admin2", "admin2-pass", "", "", false, false)
	if want := "failed to set port: web port 70000 is not a valid port: use 1-65535"; err == nil || err.Error() != want {
		t.Fatalf("updateSetting error = %v, want %q", err, want)
	}
	if got, _ := s.GetPort(); got != before {
		t.Fatalf("webPort = %d after the refusal, want %d", got, before)
	}
	user, err := (&panel.UserService{}).GetFirstUser()
	if err != nil || user.Username != "admin2" {
		t.Fatalf("username = %v (err %v), want admin2 applied alongside the refused port", user, err)
	}

	if err := updateSetting(2054, "", "", "", "", false, false); err != nil {
		t.Fatalf("updateSetting with a valid port: %v", err)
	}
}
