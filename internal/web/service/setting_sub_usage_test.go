package service

import "testing"

func TestSubShowUsageOnAllLinksDefaultsAndPersists(t *testing.T) {
	setupSettingTestDB(t)
	s := &SettingService{}

	if got, err := s.GetSubShowUsageOnAllLinks(); err != nil || got {
		t.Fatalf("missing setting = %t, %v; want false, nil", got, err)
	}
	settings, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.SubShowUsageOnAllLinks {
		t.Fatal("GetAllSetting returned true for a missing setting")
	}

	settings.SubShowUsageOnAllLinks = true
	if err := s.UpdateAllSetting(settings, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetSubShowUsageOnAllLinks(); err != nil || !got {
		t.Fatalf("persisted setting = %t, %v; want true, nil", got, err)
	}
	if render := s.GetSubscriptionRenderSettings(); !render.ShowUsageOnAllLinks {
		t.Fatal("render settings did not pick up the persisted setting")
	}
}
