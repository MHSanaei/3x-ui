package service

import (
	"context"
	"errors"
	"slices"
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
	if _, err := (&RealityWatchService{}).SaveConfig(ib.Id, RealityWatchEntry{Auto: true, Spares: []string{"b.example:443"}}); !errors.Is(err, errRealityWatchConfig) {
		t.Errorf("SaveConfig over a config it could not read = %v, want %v", err, errRealityWatchConfig)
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
			if _, err := s.SwitchTo(context.Background(), id, "b.example:443"); !errors.Is(err, errRealityWatchConfig) {
				t.Errorf("SwitchTo over a config it could not read = %v, want %v", err, errRealityWatchConfig)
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
			if _, err := s.SaveConfig(ib.Id, RealityWatchEntry{Auto: true, Spares: []string{"b.example:443"}}); err != nil {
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

// Reported as failed, a finished switch left the editor on the old target, and its Save put it back.
func TestRealityWatchSwitchAnswersFromWhatItStored(t *testing.T) {
	setupBulkDB(t)
	works := map[string]bool{"b.example:443": true}
	stubRealityWatch(t, works, works)
	ib := realityInbound(t, 4451, "a.example:443", "a.example")
	s := &RealityWatchService{}
	if _, err := s.SaveConfig(ib.Id, RealityWatchEntry{Auto: true, Spares: []string{"b.example:443"}}); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Exec(`CREATE TRIGGER break_reread AFTER UPDATE ON settings WHEN NEW.key = 'realityWatch'
		BEGIN UPDATE settings SET value = '{' WHERE key = 'realityWatch'; END`).Error; err != nil {
		t.Fatal(err)
	}
	st, err := s.SwitchTo(context.Background(), ib.Id, "b.example:443")
	if err != nil {
		t.Fatalf("a finished switch answered as failed: %v", err)
	}
	if st.Target != "b.example:443" || !slices.Equal(st.ServerNames, []string{"b.example"}) ||
		!st.Auto || !slices.Equal(st.Spares, []string{"a.example:443"}) || len(st.Events) != 1 {
		t.Errorf("reply = %+v, want the new target and names, the old target as spare and one event", st)
	}
}
