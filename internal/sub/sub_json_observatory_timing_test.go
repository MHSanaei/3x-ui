package sub

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/observatory/burst"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSubJson_BalancerObservatoryUnsafeTimingFallsBack(t *testing.T) {
	cases := []struct {
		name         string
		panel        string
		override     *model.SubBalancerObservatory
		wantDest     string
		wantInterval string
		wantSampling float64
	}{
		{
			name:         "override pair falls back to safe panel",
			panel:        `{"destination":"http://panel.example/204","interval":"90s","sampling":5}`,
			override:     &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "2600h", Sampling: 1000},
			wantDest:     "http://own.example/204",
			wantInterval: "90s",
			wantSampling: 5,
		},
		{
			name:         "sampling-only overflow keeps safe inherited interval",
			panel:        `{"interval":"2600h","sampling":5}`,
			override:     &model.SubBalancerObservatory{Destination: "http://own.example/204", Sampling: 1000},
			wantDest:     "http://own.example/204",
			wantInterval: "2600h",
			wantSampling: 5,
		},
		{
			name:         "interval-only overflow keeps safe inherited sampling",
			panel:        `{"interval":"90s","sampling":1000}`,
			override:     &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "2600h"},
			wantDest:     "http://own.example/204",
			wantInterval: "90s",
			wantSampling: 1000,
		},
		{
			name:         "unsafe panel and override use built-in timing",
			panel:        `{"interval":"2562047h47m16.854775807s","sampling":2}`,
			override:     &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "2600h", Sampling: 1000},
			wantDest:     "http://own.example/204",
			wantInterval: "1m",
			wantSampling: 2,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedSubDB(t)
			inb := seedSubInbound(t, "s1", fmt.Sprintf("fallback%d", i), 4900+i, 1, wsTLSStream)
			seedSubBalancer(t, &model.SubBalancer{
				Remark: "override", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
				Observatory: tc.override,
			})
			js := NewSubJsonService("", "", "", "", NewSubService(""))
			js.SetObservatoryConfig(tc.panel)
			out, _, err := js.GetJson("s1", "req.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), "override")
			if ping["destination"] != tc.wantDest {
				t.Errorf("destination = %v, want %q", ping["destination"], tc.wantDest)
			}
			if ping["interval"] != tc.wantInterval {
				t.Errorf("interval = %v, want %q", ping["interval"], tc.wantInterval)
			}
			if ping["sampling"] != tc.wantSampling {
				t.Errorf("sampling = %v, want %v", ping["sampling"], tc.wantSampling)
			}
		})
	}
}

func TestSubJson_BalancerObservatoryValidTimingStillApplies(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "valid", 4910, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "valid", Strategy: "leastLoad", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "3m", Sampling: 7},
	})
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"interval":"90s","sampling":5}`)
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), "valid")
	for field, want := range map[string]any{
		"destination": "http://own.example/204", "interval": "3m", "sampling": float64(7),
	} {
		if ping[field] != want {
			t.Errorf("pingConfig.%s = %v, want %v", field, ping[field], want)
		}
	}
}

func TestSubJson_BalancerObservatoryNoOverrideKeepsLegacyUnsafePanel(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "legacy", 4911, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "plain", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
	})
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "override", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 2, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "2600h", Sampling: 1000},
	})
	panelInterval := "2562047h47m16.854775807s"
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"interval":"` + panelInterval + `","sampling":2}`)
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	docs := parseSubJsonDocs(t, out)
	plain := observatoryPingConfig(t, docs, "plain")
	if plain["interval"] != panelInterval || plain["sampling"] != float64(2) {
		t.Fatalf("plain no-override ping = %v, want legacy panel timing unchanged", plain)
	}
	override := observatoryPingConfig(t, docs, "override")
	if override["interval"] != "1m" || override["sampling"] != float64(2) {
		t.Fatalf("override ping = %v, want built-in fallback timing", override)
	}
}

func TestSubJson_BalancerObservatoryCorrectedTimingStartsCoreScheduler(t *testing.T) {
	seedSubDB(t)
	inb := seedSubInbound(t, "s1", "sched", 4912, 1, wsTLSStream)
	seedSubBalancer(t, &model.SubBalancer{
		Remark: "sched", Strategy: "leastPing", InboundIds: []int{inb.Id}, SortOrder: 1, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000},
	})
	js := NewSubJsonService("", "", "", "", NewSubService(""))
	js.SetObservatoryConfig(`{"interval":"2562047h47m16.854775807s","sampling":2}`)
	out, _, err := js.GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	ping := observatoryPingConfig(t, parseSubJsonDocs(t, out), "sched")
	interval, err := time.ParseDuration(ping["interval"].(string))
	if err != nil {
		t.Fatalf("parse emitted interval: %v", err)
	}
	timeout, err := time.ParseDuration(ping["timeout"].(string))
	if err != nil {
		t.Fatalf("parse emitted timeout: %v", err)
	}
	hp := burst.NewHealthPing(context.Background(), nil, &burst.HealthPingConfig{
		Destination:   ping["destination"].(string),
		Interval:      int64(interval),
		SamplingCount: int32(ping["sampling"].(float64)),
		Timeout:       int64(timeout),
	})
	hp.StartScheduler(func() ([]string, error) { return nil, nil })
	hp.StopScheduler()
}
