package service

import (
	"strings"
	"testing"
)

// A save that would crash the subscription server at startup is refused and
// leaves the stored paths alone.
func TestUpdateAllSettingRefusesSharedSubscriptionPath(t *testing.T) {
	setupConflictDB(t)
	s := &SettingService{}
	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	before := *all
	all.SubEnable, all.SubJsonEnable = true, true
	all.SubPath, all.SubJsonPath = "/feed/", "/feed/"
	err = s.UpdateAllSetting(all, SecretClears{})
	if err == nil || !strings.Contains(err.Error(), "each subscription format needs its own path") {
		t.Fatalf("UpdateAllSetting error = %v, want the shared-path refusal", err)
	}
	after, err := s.GetAllSetting()
	if err != nil {
		t.Fatalf("GetAllSetting: %v", err)
	}
	if after.SubPath != before.SubPath || after.SubJsonPath != before.SubJsonPath || after.SubJsonEnable != before.SubJsonEnable {
		t.Fatalf("stored subPath %q, subJsonPath %q, subJsonEnable %v after the refusal, want %q, %q, %v",
			after.SubPath, after.SubJsonPath, after.SubJsonEnable, before.SubPath, before.SubJsonPath, before.SubJsonEnable)
	}

	all.SubJsonPath = "/feed-json/"
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatalf("UpdateAllSetting with distinct paths: %v", err)
	}
}
