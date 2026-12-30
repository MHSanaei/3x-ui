package database

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The panel gave its private-DNS rules one ruleTag, and the core refuses a config with a duplicate,
// so an install with two DNS ports has to be repaired before the core starts, not on the next save.
func TestSeedersSplitDuplicateDnsAllowTags(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	if err := InitDB(config.GetDBPath()); err != nil {
		if strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Skipf("sqlite needs cgo: %v", err)
		}
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = CloseDB() })

	for _, tc := range []struct {
		name, rules string
		want        []any
	}{
		{
			"one managed rule keeps its tag",
			`{"ruleTag":"xui-dns-allow","ip":["10.0.0.6"],"port":"5353","outboundTag":"direct"},{"ip":["geoip:private"],"outboundTag":"blocked"}`,
			[]any{"xui-dns-allow", nil},
		},
		{
			"two ports",
			`{"ruleTag":"xui-dns-allow","ip":["10.0.0.5"],"port":"53","outboundTag":"direct"},{"ruleTag":"xui-dns-allow","ip":["10.0.0.6"],"port":"5353","outboundTag":"direct"}`,
			[]any{"xui-dns-allow", "xui-dns-allow-5353"},
		},
		{
			"a duplicate that names no free port loses the tag",
			`{"ruleTag":"xui-dns-allow","port":"53","outboundTag":"direct"},{"ruleTag":"xui-dns-allow","port":"5353","outboundTag":"direct"},{"ruleTag":"xui-dns-allow","port":5353,"outboundTag":"direct"},{"ruleTag":"xui-dns-allow","ip":["10.0.0.9"],"outboundTag":"direct"}`,
			[]any{"xui-dns-allow", "xui-dns-allow-5353", nil, nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seedDNSOutboundTemplate(t, `{"routing":{"rules":[`+tc.rules+`]}}`)
			if err := db.Where("seeder_name = ?", "DnsAllowRuleTagFix").
				Delete(&model.HistoryOfSeeders{}).Error; err != nil {
				t.Fatalf("clear seeder history: %v", err)
			}
			if err := runSeeders(false); err != nil {
				t.Fatalf("runSeeders: %v", err)
			}
			var cfg struct {
				Routing struct {
					Rules []map[string]any `json:"rules"`
				} `json:"routing"`
			}
			if err := json.Unmarshal([]byte(storedDNSOutboundTemplate(t)), &cfg); err != nil {
				t.Fatalf("stored template: %v", err)
			}
			var got []any
			for _, rule := range cfg.Routing.Rules {
				got = append(got, rule["ruleTag"])
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ruleTags = %v, want %v", got, tc.want)
			}
		})
	}
}
