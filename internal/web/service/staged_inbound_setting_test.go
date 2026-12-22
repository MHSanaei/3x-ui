package service

import "testing"

func TestStagedInboundSettingOptIn(t *testing.T) {
	initHappTestDB(t)
	s := &SettingService{}
	all, err := s.GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if all.NodeStagedInboundEnable == nil || *all.NodeStagedInboundEnable || s.StagedInboundEnabled() {
		t.Fatal("missing setting must be disabled")
	}
	if got := s.GetFactoryDefaults()[nodeStagedInboundEnableKey]; got != "false" {
		t.Fatalf("factory default = %q", got)
	}
	all.NodeStagedInboundEnable = new(true)
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if !s.StagedInboundEnabled() {
		t.Fatal("explicit opt-in did not take effect")
	}
	all.NodeStagedInboundEnable = nil
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if !s.StagedInboundEnabled() {
		t.Fatal("legacy save silently disabled the option")
	}
	all, err = s.GetAllSetting()
	if err != nil || all.NodeStagedInboundEnable == nil || !*all.NodeStagedInboundEnable {
		t.Fatalf("read after save: %v, %v", all, err)
	}
	all.NodeStagedInboundEnable = new(false)
	if err := s.UpdateAllSetting(all, SecretClears{}); err != nil {
		t.Fatal(err)
	}
	if s.StagedInboundEnabled() {
		t.Fatal("explicit disable did not take effect")
	}
	if err := s.setString(nodeStagedInboundEnableKey, "invalid"); err != nil {
		t.Fatal(err)
	}
	if s.StagedInboundEnabled() {
		t.Fatal("invalid setting must fail closed")
	}
}
