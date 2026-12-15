package sub

import (
	"encoding/json"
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
			// The bounds are inclusive on the render path: 60s, 1 and 1000.
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "edges", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 4, Enabled: true,
				Observatory: &model.SubBalancerObservatory{Interval: "60s", Sampling: 1},
			})
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "max", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 5, Enabled: true,
				Observatory: &model.SubBalancerObservatory{Sampling: 1000},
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
				"max":     {"sampling": float64(1000)},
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
// each bad field keeps the panel value, silently and without global state.
func TestSubJson_BalancerObservatoryInvalidStoredOverride(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "lp", 4841, 1, wsTLSStream)
	cases := []struct {
		name  string
		bad   model.SubBalancerObservatory
		field string
	}{
		{"destination", model.SubBalancerObservatory{Destination: "not-a-url"}, "destination"},
		{"sub-minute interval", model.SubBalancerObservatory{Interval: "5s"}, "interval"},
		{"unparseable interval", model.SubBalancerObservatory{Interval: "soon"}, "interval"},
		{"negative sampling", model.SubBalancerObservatory{Sampling: -3}, "sampling"},
		{"huge sampling", model.SubBalancerObservatory{Sampling: 1 << 31}, "sampling"},
		{"sampling above cap", model.SubBalancerObservatory{Sampling: 1001}, "sampling"},
		{"hostless destination", model.SubBalancerObservatory{Destination: "http://"}, "destination"},
		{"opaque destination", model.SubBalancerObservatory{Destination: "http:opaque"}, "destination"},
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
	if n := countWarningLines("bad-"); n != 0 {
		t.Errorf("invalid stored overrides logged %d warning line(s), want none", n)
	}
}

var wantPanelPing = map[string]any{
	"destination": "http://panel.example/204",
	"interval":    "90s",
	"sampling":    float64(5),
}

// Each override member is independent: valid ones apply while invalid ones
// are ignored and keep the panel value.
func TestSubJson_BalancerObservatoryMixedFields(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "mix", 4846, 1, wsTLSStream)
	cases := []struct {
		name  string
		ov    model.SubBalancerObservatory
		field map[string]any
	}{
		{
			name: "valid destination and sampling, invalid interval",
			ov:   model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "5s", Sampling: 7},
			field: map[string]any{
				"destination": "http://own.example/204", "interval": "90s", "sampling": float64(7),
			},
		},
		{
			name: "valid interval, invalid destination and sampling",
			ov:   model.SubBalancerObservatory{Destination: "not-a-url", Interval: "3m", Sampling: -2},
			field: map[string]any{
				"destination": "http://panel.example/204", "interval": "3m", "sampling": float64(5),
			},
		},
		{
			name: "valid sampling, invalid destination and interval",
			ov:   model.SubBalancerObservatory{Destination: "http:opaque", Interval: "soon", Sampling: 1},
			field: map[string]any{
				"destination": "http://panel.example/204", "interval": "90s", "sampling": float64(1),
			},
		},
	}
	for i, tc := range cases {
		ov := tc.ov
		seedSubBalancer(t, &model.SubBalancer{
			Remark: tc.name, Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: i + 1, Enabled: true,
			Observatory: &ov,
		})
	}
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"destination":"http://panel.example/204","interval":"90s","sampling":5}`)
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, out)
	for _, tc := range cases {
		ping := observatoryPingConfig(t, docs, tc.name)
		for field, want := range tc.field {
			if got := ping[field]; got != want {
				t.Errorf("%s: pingConfig.%s = %v, want %v", tc.name, field, got, want)
			}
		}
	}
}

// A stored override updated invalid -> valid -> invalid is re-resolved from
// the row every render; the resolver holds no per-balancer cache or log state.
func TestSubJson_BalancerObservatoryInvalidValidInvalidCycle(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "cycle", 4848, 1, wsTLSStream)
	stored := seedSubBalancer(t, &model.SubBalancer{
		Remark: "cycle", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "not-a-url", Interval: "5s", Sampling: -1},
	})
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"destination":"http://panel.example/204","interval":"90s","sampling":5}`)

	render := func() map[string]any {
		t.Helper()
		out, _, err := js.GetJson("s1", "req.example.com", true)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		return observatoryPingConfig(t, parseSubJsonDocs(t, out), "cycle")
	}
	expect := func(label string, want map[string]any) {
		t.Helper()
		ping := render()
		for field, value := range want {
			if ping[field] != value {
				t.Fatalf("%s: pingConfig.%s = %v, want %v", label, field, ping[field], value)
			}
		}
	}

	expect("invalid stored", wantPanelPing)

	db := database.GetDB()
	stored.Observatory = &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "3m", Sampling: 7}
	if err := db.Save(stored).Error; err != nil {
		t.Fatalf("save valid override: %v", err)
	}
	expect("valid override", map[string]any{
		"destination": "http://own.example/204", "interval": "3m", "sampling": float64(7),
	})

	stored.Observatory = &model.SubBalancerObservatory{Destination: "http://", Interval: "soon", Sampling: 1001}
	if err := db.Save(stored).Error; err != nil {
		t.Fatalf("save invalid override again: %v", err)
	}
	expect("invalid again", wantPanelPing)
	if n := countWarningLines("cycle"); n != 0 {
		t.Errorf("cycle logged %d warning line(s), want none", n)
	}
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

// Without an override the emitted burstObservatory is byte-identical to the
// panel baseline, and a sibling's override never changes it.
func TestSubJson_BalancerObservatoryNoOverrideByteIdentical(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "plain", 4878, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "plain", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
	})
	js := NewSubJsonService("", "", "", "", NewSubService(""))

	renderPlain := func() []byte {
		t.Helper()
		out, _, err := js.GetJson("s1", "req.example.com", true)
		if err != nil {
			t.Fatalf("GetJson: %v", err)
		}
		doc := findDocByRemarks(parseSubJsonDocs(t, out), "plain")
		if doc == nil {
			t.Fatalf("plain balancer missing:\n%s", out)
		}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatalf("marshal plain doc: %v", err)
		}
		return data
	}
	baseline := renderPlain()
	wantObs := `{"pingConfig":{"connectivity":"","destination":"https://www.google.com/generate_204","httpMethod":"HEAD","interval":"1m","sampling":2,"timeout":"5s"},"subjectSelector":["bal-1-"]}`
	var baselineDoc map[string]any
	if err := json.Unmarshal(baseline, &baselineDoc); err != nil {
		t.Fatalf("unmarshal baseline: %v", err)
	}
	gotObs, err := json.Marshal(baselineDoc["burstObservatory"])
	if err != nil {
		t.Fatalf("marshal baseline burstObservatory: %v", err)
	}
	if string(gotObs) != wantObs {
		t.Fatalf("no-override burstObservatory = %s, want %s", gotObs, wantObs)
	}

	seedSubBalancer(t, &model.SubBalancer{
		Remark: "override", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 2, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "3m", Sampling: 7},
	})
	if after := renderPlain(); string(after) != string(baseline) {
		t.Fatalf("sibling override changed no-override doc bytes:\nbefore=%s\nafter=%s", baseline, after)
	}
}

// Concurrent subscription fetches resolve overrides without shared state or races.
func TestSubJson_BalancerObservatoryConcurrentRender(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "race", 4891, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "race", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "5s", Sampling: -7},
	})
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			out, _, err := js.GetJson("s1", "req.example.com", true)
			if err != nil {
				t.Errorf("GetJson: %v", err)
				return
			}
			ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), "race")
			if ping["destination"] != "http://own.example/204" || ping["interval"] != "1m" || ping["sampling"] != float64(2) {
				t.Errorf("pingConfig = %v, want valid destination applied and panel interval/sampling", ping)
			}
		})
	}
	wg.Wait()
}
