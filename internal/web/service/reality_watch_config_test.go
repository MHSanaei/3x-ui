package service

import (
	"context"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const brokenRealityWatchConfig = `{"901":{"auto":true,"spares":["kept.example:443"]},`

func breakRealityWatchConfig(t *testing.T) {
	t.Helper()
	if err := (&SettingService{}).setString(realityWatchSetting, brokenRealityWatchConfig); err != nil {
		t.Fatal(err)
	}
}

func requireBrokenRealityWatchConfigKept(t *testing.T) {
	t.Helper()
	var row model.Setting
	if err := database.GetDB().Where("key = ?", realityWatchSetting).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Value != brokenRealityWatchConfig {
		t.Errorf("stored config = %s, want it untouched", row.Value)
	}
}

// The save used to start from an empty config and drop every other inbound's spares.
func TestRealityWatchSaveRefusesAnUnreadableConfig(t *testing.T) {
	setupBulkDB(t)
	stubRealityWatch(t, nil, nil)
	ib := realityInbound(t, 4449, "a.example:443", "a.example")
	breakRealityWatchConfig(t)
	if err := (&RealityWatchService{}).SaveConfig(ib.Id, RealityWatchEntry{Auto: true, Spares: []string{"b.example:443"}}); err == nil {
		t.Error("SaveConfig succeeded over a config it could not read")
	}
	requireBrokenRealityWatchConfigKept(t)
}

// A switch must find the config unreadable before it moves the inbound, not after.
func TestRealityWatchSwitchRefusesAnUnreadableConfig(t *testing.T) {
	works := map[string]bool{"b.example:443": true}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, s *RealityWatchService, id int)
	}{
		{"manual", func(t *testing.T, s *RealityWatchService, id int) {
			if _, err := s.SwitchTo(context.Background(), id, "b.example:443"); err == nil {
				t.Error("SwitchTo succeeded over a config it could not read")
			}
		}},
		{"automatic", func(t *testing.T, s *RealityWatchService, _ int) {
			for range realityWatchFailLimit {
				s.Tick(context.Background())
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			stubRealityWatch(t, works, works)
			ib := realityInbound(t, 4450, "a.example:443", "a.example")
			s := &RealityWatchService{}
			if err := s.SaveConfig(ib.Id, RealityWatchEntry{Auto: true, Spares: []string{"b.example:443"}}); err != nil {
				t.Fatal(err)
			}
			duringRealTest(t, func() { breakRealityWatchConfig(t) })
			tc.run(t, s, ib.Id)
			if target, _ := realityTargetOf(t, ib.Id); target != "a.example:443" {
				t.Errorf("target = %s, want it kept", target)
			}
			requireBrokenRealityWatchConfigKept(t)
			if state := realityWatchStates[ib.Id]; state != nil && len(state.events) != 0 {
				t.Errorf("events = %+v, want none: nothing switched and the spare works", state.events)
			}
		})
	}
}
