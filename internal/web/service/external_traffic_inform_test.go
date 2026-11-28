package service

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestExternalTrafficInformIntervalSurvivesLegacySave(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	service := new(SettingService)
	all, err := service.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if all.TrafficInformInterval != 5 {
		t.Fatalf("default interval = %d, want 5s", all.TrafficInformInterval)
	}
	all.ExternalTrafficInformEnable = true
	all.ExternalTrafficInformURI = "https://example.test/traffic"
	all.TrafficInformInterval = 60
	if err := service.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	all.TrafficInformInterval = 0
	if err := service.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	all.TrafficInformInterval = 3601
	if err := service.UpdateAllSetting(all, SecretClears{}); err == nil || err.Error() != "external traffic inform interval must be between 5 and 3600 seconds" {
		t.Fatalf("invalid interval save = %v", err)
	}
	cfg, err := service.GetExternalTrafficInformConfig(t.Context())
	if err != nil || cfg.Interval != time.Minute || cfg.URI != "https://example.test/traffic" {
		t.Fatalf("effective configuration = %+v, error = %v", cfg, err)
	}
}
