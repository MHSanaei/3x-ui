package service

import (
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func subJsonDomainStrategyRow(t *testing.T) (string, bool) {
	t.Helper()
	var row model.Setting
	err := database.GetDB().Where("key = ?", subJsonDomainStrategyKey).First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false
		}
		t.Fatalf("read subJsonDomainStrategy row: %v", err)
	}
	return row.Value, true
}

func TestSubJsonDomainStrategySettingCompatibility(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	// Missing row defaults to AsIs without persisting a row on read.
	if got, err := s.GetSubJsonDomainStrategy(); err != nil || got != "AsIs" {
		t.Fatalf("missing-row getter = %q, %v; want AsIs", got, err)
	}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubJsonDomainStrategy != "AsIs" {
		t.Fatalf("GetAllSetting missing-row strategy = %q, want AsIs", settings.SubJsonDomainStrategy)
	}
	if value, ok := subJsonDomainStrategyRow(t); ok {
		t.Fatalf("read created subJsonDomainStrategy row = %q", value)
	}

	// Save and reload an explicit nondefault selection.
	settings.SubJsonDomainStrategy = "IPOnDemand"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("save IPOnDemand: %v", err)
	}
	if value, ok := subJsonDomainStrategyRow(t); !ok || value != "IPOnDemand" {
		t.Fatalf("stored strategy = %q (exists=%t), want IPOnDemand", value, ok)
	}
	if got, err := s.GetSubJsonDomainStrategy(); err != nil || got != "IPOnDemand" {
		t.Fatalf("reloaded getter = %q, %v; want IPOnDemand", got, err)
	}

	// Older settings payloads omit the field (empty after binding); skip its write.
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubJsonDomainStrategy = ""
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("older payload save: %v", err)
	}
	if value, ok := subJsonDomainStrategyRow(t); !ok || value != "IPOnDemand" {
		t.Fatalf("omitted field overwrote strategy = %q (exists=%t), want IPOnDemand", value, ok)
	}
	if got, err := s.GetSubJsonDomainStrategy(); err != nil || got != "IPOnDemand" {
		t.Fatalf("getter after omitted payload = %q, %v; want IPOnDemand", got, err)
	}

	// Explicit AsIs resets the stored selection.
	settings.SubJsonDomainStrategy = "AsIs"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatalf("explicit AsIs reset: %v", err)
	}
	if value, ok := subJsonDomainStrategyRow(t); !ok || value != "AsIs" {
		t.Fatalf("reset strategy = %q (exists=%t), want AsIs", value, ok)
	}

	// Invalid input is rejected before writes and leaves the saved state untouched.
	settings.SubJsonDomainStrategy = "IPOnDemand"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	settings, err = s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	settings.SubJsonDomainStrategy = "Bogus"
	if err := s.UpdateAllSetting(settings, SecretClears{}); err == nil || !strings.Contains(err.Error(), "domain strategy") {
		t.Fatalf("invalid strategy error = %v, want domain strategy rejection", err)
	}
	if value, ok := subJsonDomainStrategyRow(t); !ok || value != "IPOnDemand" {
		t.Fatalf("invalid save altered strategy = %q (exists=%t), want IPOnDemand", value, ok)
	}

	// Factory defaults stay AsIs.
	if got := s.GetFactoryDefaults()[subJsonDomainStrategyKey]; got != "AsIs" {
		t.Fatalf("factory default = %q, want AsIs", got)
	}
}
