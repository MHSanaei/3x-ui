package service

import "testing"

func TestSubPageEnableDefaultsOnAndPersists(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	if got, err := s.GetSubPageEnable(); err != nil || !got {
		t.Fatalf("missing setting = %t, %v; want true, nil", got, err)
	}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if !settings.SubPageEnable {
		t.Fatal("GetAllSetting returned false for a missing setting")
	}

	settings.SubPageEnable = false
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetSubPageEnable(); err != nil || got {
		t.Fatalf("persisted setting = %t, %v; want false, nil", got, err)
	}
}
