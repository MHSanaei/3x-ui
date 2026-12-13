package sub

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// Bad observatory settings (malformed JSON, non-URL destination, bad duration)
// must not leak into the emitted burstObservatory — each falls back to the
// built-in defaults instead of poisoning the client config.
func TestSubJson_ObservatoryConfigInvalidValuesFallBack(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "lp", 4821, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "pinger", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
	})

	def := defaultSubBalancerObservatoryConfig()
	cases := []struct {
		name string
		cfg  string
	}{
		{"bad json", `{not-json`},
		{"bad destination", `{"destination":"not-a-url"}`},
		{"bad interval", `{"interval":"xyz"}`},
		{"bad timeout", `{"timeout":"5x"}`},
		{"bad connectivity", `{"connectivity":"ftp://bad"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			js := NewSubJsonService("", "", "", "", NewSubService(""))
			js.SetObservatoryConfig(tc.cfg)
			out, _, err := js.GetJson("s1", "req.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), "pinger")
			if ping["destination"] != def.Destination {
				t.Fatalf("destination = %v, want default %q (cfg=%s)", ping["destination"], def.Destination, tc.cfg)
			}
			if ping["interval"] != def.Interval {
				t.Fatalf("interval = %v, want default %q (cfg=%s)", ping["interval"], def.Interval, tc.cfg)
			}
			if ping["timeout"] != def.Timeout {
				t.Fatalf("timeout = %v, want default %q (cfg=%s)", ping["timeout"], def.Timeout, tc.cfg)
			}
			if ping["connectivity"] != def.Connectivity {
				t.Fatalf("connectivity = %v, want default %q (cfg=%s)", ping["connectivity"], def.Connectivity, tc.cfg)
			}
		})
	}
}

func countWarningLines(needles ...string) int {
	n := 0
	for _, line := range logger.GetLogs(maxSubLogScan, "warning") {
		if slices.ContainsFunc(needles, func(needle string) bool { return !strings.Contains(line, needle) }) {
			continue
		}
		n++
	}
	return n
}

// The effective ping config is default <- panel setting <- balancer override,
// per field: a balancer without one, or with a partial one, follows the panel.
func TestSubJson_BalancerObservatoryOverrideLayers(t *testing.T) {
	cases := []struct {
		name  string
		panel string
	}{
		{"panel setting", `{"destination":"http://panel.example/204","interval":"90s","sampling":5}`},
		{"empty panel setting", ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			inb := seedSubInbound(t, "s1", "lp", 4831, 1, wsTLSStream)
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "plain", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
			})
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "full", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 2, Enabled: true,
				Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "3m", Sampling: 7},
			})
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "partial", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 3, Enabled: true,
				Observatory: &model.SubBalancerObservatory{Interval: "4m"},
			})
			// The bounds are inclusive on the render path: 60s and a count of 1.
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "edges", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 4, Enabled: true,
				Observatory: &model.SubBalancerObservatory{Interval: "60s", Sampling: 1},
			})

			js := NewSubJsonService("", "", "", "", NewSubService(""))
			js.SetObservatoryConfig(tc.panel)
			out, _, err := js.GetJson("s1", "req.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			docs := parseSubJsonDocs(t, out)
			want := map[string]any{"destination": "https://www.google.com/generate_204", "interval": "1m", "sampling": float64(2)}
			if tc.panel != "" {
				want = map[string]any{"destination": "http://panel.example/204", "interval": "90s", "sampling": float64(5)}
			}
			for remarks, override := range map[string]map[string]any{
				"plain":   {},
				"full":    {"destination": "http://own.example/204", "interval": "3m", "sampling": float64(7)},
				"partial": {"interval": "4m"},
				"edges":   {"interval": "60s", "sampling": float64(1)},
			} {
				expect := map[string]any{}
				for k, v := range want {
					expect[k] = v
				}
				maps.Copy(expect, override)
				ping := observatoryPingConfig(t, docs, remarks)
				for field, value := range expect {
					if ping[field] != value {
						t.Errorf("%s pingConfig.%s = %v, want %v", remarks, field, ping[field], value)
					}
				}
			}
		})
	}
}

// An override can reach the DB without validate (node sync, hand-edited row):
// each bad field keeps the panel value with one warning, and nothing panics.
func TestSubJson_BalancerObservatoryInvalidStoredOverride(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "lp", 4841, 1, wsTLSStream)
	cases := []struct {
		name   string
		bad    model.SubBalancerObservatory
		field  string
		warnOn string
	}{
		{"destination", model.SubBalancerObservatory{Destination: "not-a-url"}, "destination", `invalid destination "not-a-url", keeping "http://panel.example/204"`},
		{"sub-minute interval", model.SubBalancerObservatory{Interval: "5s"}, "interval", `invalid interval "5s", keeping "90s"`},
		{"unparseable interval", model.SubBalancerObservatory{Interval: "soon"}, "interval", `invalid interval "soon"`},
		{"negative sampling", model.SubBalancerObservatory{Sampling: -3}, "sampling", "invalid sampling -3, keeping 5"},
	}
	for i, tc := range cases {
		seedSubBalancer(t, &model.SubBalancer{
			Remark: fmt.Sprintf("bad-%s", tc.name), Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: i + 1, Enabled: true,
			Observatory: &tc.bad,
		})
	}

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"destination":"http://panel.example/204","interval":"90s","sampling":5}`)
	for fetch := 0; fetch < 2; fetch++ {
		out, _, err := js.GetJson("s1", "req.example.com", true)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		docs := parseSubJsonDocs(t, out)
		for _, tc := range cases {
			ping := observatoryPingConfig(t, docs, "bad-"+tc.name)
			if got := ping[tc.field]; got != wantPanelPing[tc.field] {
				t.Errorf("bad %s: pingConfig.%s = %v, want panel value %v", tc.name, tc.field, got, wantPanelPing[tc.field])
			}
		}
	}
	for _, tc := range cases {
		needle := fmt.Sprintf(`balancer "bad-%s" (#`, tc.name)
		if n := countWarningLines(needle, tc.warnOn); n != 1 {
			t.Errorf("bad %s: warning lines = %d, want exactly 1 across two fetches", tc.name, n)
		}
	}
}

var wantPanelPing = map[string]any{
	"destination": "http://panel.example/204",
	"interval":    "90s",
	"sampling":    float64(5),
}

// random/roundRobin carry no observatory at all, so a stray stored override
// must not make the renderer emit one for them.
func TestSubJson_BalancerObservatoryOverrideIgnoredWithoutProbing(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "lp", 4851, 1, wsTLSStream)
	for i, strategy := range []string{"random", "roundRobin"} {
		seedSubBalancer(t, &model.SubBalancer{
			Remark: strategy, Strategy: strategy, InboundIds: []int{inb.Id}, SortOrder: i + 1, Enabled: true,
			Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204"},
		})
	}

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, out)
	for _, strategy := range []string{"random", "roundRobin"} {
		doc := findDocByRemarks(docs, strategy)
		if doc == nil {
			t.Fatalf("balancer doc %q missing:\n%s", strategy, out)
		}
		if _, has := doc["burstObservatory"]; has {
			t.Errorf("%s balancer must not emit a burstObservatory", strategy)
		}
	}
}

// The panel setting keeps its historical lax parsing: an install that stored
// a negative, hostless or huge value renders exactly as before the override
// feature and logs nothing new for it.
func TestSubJson_PanelObservatoryStaysLax(t *testing.T) {
	cases := []struct {
		name string
		cfg  string
		want map[string]any
	}{
		{"negative sampling", `{"sampling":-3}`, map[string]any{"sampling": float64(2)}},
		{"zero sampling", `{"sampling":0}`, map[string]any{"sampling": float64(2)}},
		{"huge sampling", `{"sampling":2147483648}`, map[string]any{"sampling": float64(2147483648)}},
		{"hostless destination", `{"destination":"http://"}`, map[string]any{"destination": "http://"}},
		{"opaque destination", `{"destination":"http:opaque"}`, map[string]any{"destination": "http:opaque"}},
		{"sub-minute interval", `{"interval":"5s"}`, map[string]any{"interval": "5s"}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			inb := seedSubInbound(t, "s1", fmt.Sprintf("lax%d", i), 4860+i, 1, wsTLSStream)
			seedSubBalancer(t, &model.SubBalancer{
				Remark: fmt.Sprintf("lax-%d", i), Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
			})
			js := NewSubJsonService("", "", "", "", NewSubService(""))
			js.SetObservatoryConfig(tc.cfg)
			out, _, err := js.GetJson("s1", "req.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), fmt.Sprintf("lax-%d", i))
			for field, value := range tc.want {
				if ping[field] != value {
					t.Errorf("panel pingConfig.%s = %v (%T), want %v", field, ping[field], ping[field], value)
				}
			}
			// The log buffer is package-global, so look for this case's own line.
			if n := countWarningLines("subJsonObservatory:", "sampling"); n != 0 {
				t.Errorf("panel setting logged %d sampling warning(s), want none", n)
			}
		})
	}
}

// A stored override can bypass validate (node sync, hand-edited row): an
// out-of-range sampling or a hostless URL keeps the panel value and warns once.
func TestSubJson_BalancerObservatoryOutOfRangeStoredOverride(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "cap", 4871, 1, wsTLSStream)
	cases := []struct {
		name   string
		bad    model.SubBalancerObservatory
		field  string
		warnOn string
	}{
		{"huge sampling", model.SubBalancerObservatory{Sampling: 1 << 31}, "sampling", "invalid sampling 2147483648, keeping 5"},
		{"sampling above cap", model.SubBalancerObservatory{Sampling: 1001}, "sampling", "invalid sampling 1001, keeping 5"},
		{"hostless destination", model.SubBalancerObservatory{Destination: "http://"}, "destination", `invalid destination "http://", keeping "http://panel.example/204"`},
		{"opaque destination", model.SubBalancerObservatory{Destination: "http:opaque"}, "destination", `invalid destination "http:opaque", keeping "http://panel.example/204"`},
	}
	for i, tc := range cases {
		seedSubBalancer(t, &model.SubBalancer{
			Remark: fmt.Sprintf("cap-%s", tc.name), Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: i + 1, Enabled: true,
			Observatory: &tc.bad,
		})
	}
	// The sampling bounds are inclusive on the render path too.
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "cap-max", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 9, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Sampling: 1000},
	})

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"destination":"http://panel.example/204","interval":"90s","sampling":5}`)
	for fetch := 0; fetch < 2; fetch++ {
		out, _, err := js.GetJson("s1", "req.example.com", true)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		docs := parseSubJsonDocs(t, out)
		for _, tc := range cases {
			ping := observatoryPingConfig(t, docs, "cap-"+tc.name)
			if got := ping[tc.field]; got != wantPanelPing[tc.field] {
				t.Errorf("bad %s: pingConfig.%s = %v, want panel value %v", tc.name, tc.field, got, wantPanelPing[tc.field])
			}
		}
		if got := observatoryPingConfig(t, docs, "cap-max")["sampling"]; got != float64(1000) {
			t.Errorf("sampling 1000 = %v, want it kept", got)
		}
	}
	for _, tc := range cases {
		needle := fmt.Sprintf(`balancer "cap-%s" (#`, tc.name)
		if n := countWarningLines(needle, tc.warnOn); n != 1 {
			t.Errorf("bad %s: warning lines = %d, want exactly 1 across two fetches", tc.name, n)
		}
	}
	if n := countWarningLines(`balancer "cap-max" (#`); n != 0 {
		t.Errorf("in-range override logged %d warning(s), want none", n)
	}
}

// One override with two broken fields warns once per field, not once per
// render and not on every render: interleaved lines must not evict each other.
func TestSubJson_BalancerObservatoryTwoInvalidFieldsWarnOnceEach(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "two", 4881, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "two-bad", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://", Sampling: -3},
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "three-bad", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 2, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http:opaque", Interval: "soon", Sampling: 1 << 31},
	})

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"destination":"http://panel.example/204","interval":"90s","sampling":5}`)
	for fetch := 0; fetch < 3; fetch++ {
		out, _, err := js.GetJson("s1", "req.example.com", true)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		docs := parseSubJsonDocs(t, out)
		for remarks, fields := range map[string][]string{
			"two-bad":   {"destination", "sampling"},
			"three-bad": {"destination", "interval", "sampling"},
		} {
			ping := observatoryPingConfig(t, docs, remarks)
			for _, field := range fields {
				if ping[field] != wantPanelPing[field] {
					t.Errorf("%s pingConfig.%s = %v, want panel value %v", remarks, field, ping[field], wantPanelPing[field])
				}
			}
		}
	}
	want := []struct{ needle, what string }{
		{`balancer "two-bad" (#`, `invalid destination "http://"`},
		{`balancer "two-bad" (#`, `invalid sampling -3`},
		{`balancer "three-bad" (#`, `invalid destination "http:opaque"`},
		{`balancer "three-bad" (#`, `invalid interval "soon"`},
		{`balancer "three-bad" (#`, `invalid sampling 2147483648`},
	}
	for _, w := range want {
		if n := countWarningLines(w.needle, w.what); n != 1 {
			t.Errorf("%s %q: warning lines = %d across three fetches, want exactly 1", w.needle, w.what, n)
		}
	}
}

// The dedup is hit from every subscription render: concurrent fetches of the
// same broken balancer must still log each line once.
func TestSubJson_BalancerObservatoryWarningsAreConcurrencySafe(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "race", 4891, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "race-bad", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://", Sampling: -7},
	})

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if _, _, err := js.GetJson("s1", "req.example.com", true); err != nil {
				t.Errorf("GetJson: %v", err)
			}
		})
	}
	wg.Wait()
	for _, what := range []string{`invalid destination "http://"`, "invalid sampling -7"} {
		if n := countWarningLines(`balancer "race-bad" (#`, what); n != 1 {
			t.Errorf("%q: warning lines = %d across concurrent fetches, want exactly 1", what, n)
		}
	}
}

// Once an override renders clean it is forgotten, so the same balancer warns
// again if it is stored broken later.
func TestSubJson_BalancerObservatoryWarnsAgainAfterRecovery(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "again", 4901, 1, wsTLSStream)
	stored := seedSubBalancer(t, &model.SubBalancer{
		Remark: "again", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Sampling: -1},
	})
	id := stored.Id

	js := NewSubJsonService("", "", "", "", NewSubService(""))
	const needle = "invalid sampling -1, keeping 2"
	render := func() int {
		if _, _, err := js.GetJson("s1", "req.example.com", true); err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		return countWarningLines(`balancer "again" (#`, needle)
	}
	render()
	render()
	if n := render(); n != 1 {
		t.Fatalf("broken override: warning lines = %d, want 1", n)
	}
	db := database.GetDB()
	if err := db.Model(&model.SubBalancer{}).Where("remark = ?", "again").Update("observatory", nil).Error; err != nil {
		t.Fatalf("clear override: %v", err)
	}
	if n := render(); n != 1 {
		t.Fatalf("after clearing the override: warning lines = %d, want still 1 (nothing new logged)", n)
	}
	if err := db.Where("remark = ?", "again").Delete(&model.SubBalancer{}).Error; err != nil {
		t.Fatalf("delete balancer: %v", err)
	}
	seedSubBalancer(t, &model.SubBalancer{
		Id: id, Remark: "again", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Sampling: -1},
	})
	if n := render(); n != 2 {
		t.Fatalf("override broken again: warning lines = %d, want 2 (a fresh warning)", n)
	}
}
