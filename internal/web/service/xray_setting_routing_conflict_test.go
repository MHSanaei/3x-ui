package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const taggedTemplate = `{"log":{"loglevel":%q},"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"loop","protocol":"loopback","settings":{"inboundTag":%q}}],"routing":{"rules":[{"type":"field","inboundTag":[%q,"kept"],"outboundTag":"direct"}]}}`

// saveAfterTemplateRead stores next(n) right after the nth database read of the template, so the
// reader goes on with a snapshot another save has already replaced. An empty string stops it.
func saveAfterTemplateRead(t *testing.T, next func(read int) string) {
	t.Helper()
	queries := database.GetDB().Callback().Query()
	const hook = "test:save_after_template_read"
	reads, saving := 0, false
	if err := queries.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		row, ok := tx.Statement.Dest.(*model.Setting)
		if !ok || row.Key != "xrayTemplateConfig" || saving {
			return
		}
		saving = true
		defer func() { saving = false }()
		reads++
		if template := next(reads); template != "" {
			if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
				t.Errorf("competing save: %v", err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = queries.Remove(hook) })
	InvalidateSettingsCache()
}

func TestInboundTagSyncSurvivesAConcurrentSave(t *testing.T) {
	svc := &XraySettingService{}
	rename := func() (bool, error) { return svc.PropagateInboundTagRename("old", "new") }
	remove := func() (bool, error) { return svc.RemoveInboundTagReferences("old") }
	for _, tc := range []struct {
		name        string
		sync        func() (bool, error)
		competing   string
		wantChanged bool
		wantTags    string
		wantLoop    any
	}{
		{"rename", rename, fmt.Sprintf(taggedTemplate, "debug", "old", "old"), true, "new,kept", "new"},
		{"removal", remove, fmt.Sprintf(taggedTemplate, "debug", "old", "old"), true, "kept", nil},
		{"rename already saved by the other edit", rename, fmt.Sprintf(taggedTemplate, "debug", "new", "new"), false, "new,kept", "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			seedXrayTemplate(t, fmt.Sprintf(taggedTemplate, "warning", "old", "old"))
			saveAfterTemplateRead(t, func(read int) string {
				if read == 1 {
					return tc.competing
				}
				return ""
			})
			if changed, err := tc.sync(); err != nil || changed != tc.wantChanged {
				t.Fatalf("changed=%t err=%v, want changed=%t", changed, err, tc.wantChanged)
			}
			raw, err := svc.GetXrayConfigTemplate()
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Log       struct{ Loglevel string }
				Outbounds []struct {
					Tag      string
					Settings map[string]any
				}
			}
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatal(err)
			}
			if got.Log.Loglevel != "debug" {
				t.Errorf("the other save was lost: %s", raw)
			}
			rules := routingRulesFromTemplate(t, raw)
			if tags := strings.Join(readInboundTags(rules[len(rules)-1]["inboundTag"]), ","); tags != tc.wantTags {
				t.Errorf("rule tags = %q, want %q", tags, tc.wantTags)
			}
			var loop any
			for _, outbound := range got.Outbounds {
				if outbound.Tag == "loop" {
					loop = outbound.Settings["inboundTag"]
				}
			}
			if loop != tc.wantLoop {
				t.Errorf("loopback tag = %v, want %v", loop, tc.wantLoop)
			}
		})
	}
}

func TestInboundTagSyncRetriesOnlyConflictsAndStops(t *testing.T) {
	svc := &XraySettingService{}
	t.Run("every attempt conflicts", func(t *testing.T) {
		setupSettingTestDB(t)
		seedXrayTemplate(t, fmt.Sprintf(taggedTemplate, "warning", "old", "old"))
		competing := func(read int) string { return fmt.Sprintf(taggedTemplate, fmt.Sprint("save-", read), "old", "old") }
		reads := 0
		saveAfterTemplateRead(t, func(read int) string { reads = read; return competing(read) })
		if changed, err := svc.PropagateInboundTagRename("old", "new"); changed || !errors.Is(err, errXrayTemplateConflict) {
			t.Fatalf("changed=%t err=%v, want the conflict", changed, err)
		}
		// Each attempt reads the template twice: its snapshot, then the check before publication.
		if reads != 2*inboundTagSyncAttempts {
			t.Fatalf("template read %d times, want %d", reads, 2*inboundTagSyncAttempts)
		}
	})
	t.Run("an invalid template is reported at once", func(t *testing.T) {
		setupSettingTestDB(t)
		valid := fmt.Sprintf(taggedTemplate, "debug", "old", "old")
		seedXrayTemplate(t, `{"adGuardLists":["http://plain.example/list"],`+valid[1:])
		saveAfterTemplateRead(t, func(read int) string {
			if read == 1 {
				return valid
			}
			return ""
		})
		changed, err := svc.PropagateInboundTagRename("old", "new")
		if changed || err == nil || err.Error() != "AdGuard list 1: expected an HTTPS filter URL without credentials" {
			t.Fatalf("changed=%t err=%v, want the validation error", changed, err)
		}
		if got, err := svc.GetXrayConfigTemplate(); err != nil || got != valid {
			t.Fatalf("a non-conflict error was retried: %s %v", got, err)
		}
	})
}
