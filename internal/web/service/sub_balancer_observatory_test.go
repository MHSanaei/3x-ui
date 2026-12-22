package service

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func setPanelObservatory(t *testing.T, cfg string) {
	t.Helper()
	if err := (&SettingService{}).saveSetting("subJsonObservatory", cfg); err != nil {
		t.Fatalf("save subJsonObservatory: %v", err)
	}
}

func TestSafeSubBalancerObservatoryTiming(t *testing.T) {
	maxAt1000 := time.Duration(math.MaxInt64 / 1000)
	cases := []struct {
		name     string
		interval string
		sampling int
		want     bool
	}{
		{"defaults", "1m", 2, true},
		{"ordinary floor", "60s", 1, true},
		{"zero interval normalizes to 1m", "0s", 10, true},
		{"sub-10s interval normalizes to 10s", "5s", 1000, true},
		{"nonpositive sampling normalizes to 10", "1m", -5, true},
		{"max boundary", maxAt1000.String(), 1000, true},
		{"max boundary plus one ns", (maxAt1000 + 1).String(), 1000, false},
		{"negative wrap", "2600h", 1000, false},
		{"unparseable interval", "soon", 2, false},
		{"empty interval", "", 2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SafeSubBalancerObservatoryTiming(tc.interval, tc.sampling); got != tc.want {
				t.Fatalf("SafeSubBalancerObservatoryTiming(%q, %d) = %v, want %v", tc.interval, tc.sampling, got, tc.want)
			}
		})
	}
}

func TestSubBalancerServiceRejectsOverflowingObservatoryTiming(t *testing.T) {
	cases := []struct {
		name   string
		panel  string
		ov     *model.SubBalancerObservatory
		reason string
	}{
		{
			name:   "explicit pair",
			ov:     &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000},
			reason: "2600h * 1000 overflows int64",
		},
		{
			name:   "interval-only with inherited sampling",
			panel:  `{"interval":"90s","sampling":1000}`,
			ov:     &model.SubBalancerObservatory{Interval: "2600h"},
			reason: "2600h * inherited 1000 overflows int64",
		},
		{
			name:   "sampling-only with inherited interval",
			panel:  `{"interval":"2600h","sampling":5}`,
			ov:     &model.SubBalancerObservatory{Sampling: 1000},
			reason: "inherited 2600h * 1000 overflows int64",
		},
		{
			name:   "positive wrap",
			panel:  `{"interval":"90s","sampling":5}`,
			ov:     &model.SubBalancerObservatory{Interval: "2000000h", Sampling: 5},
			reason: "positive-wrap product must be rejected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSubBalancerDB(t)
			setPanelObservatory(t, tc.panel)
			svc := &SubBalancerService{}
			_, err := svc.Create(&model.SubBalancer{
				Remark: tc.name, Strategy: "leastPing", InboundIds: []int{1}, Observatory: tc.ov,
			})
			if err == nil || !strings.Contains(err.Error(), "together exceed") {
				t.Fatalf("Create error = %v, want combined timing error (%s)", err, tc.reason)
			}
			var count int64
			if err := database.GetDB().Model(&model.SubBalancer{}).Count(&count).Error; err != nil {
				t.Fatalf("count: %v", err)
			}
			if count != 0 {
				t.Fatalf("stored %d balancer row(s), want 0 after rejected create", count)
			}
		})
	}
}

func TestSubBalancerServiceAcceptsSafePartialOverrideTiming(t *testing.T) {
	setupSubBalancerDB(t)
	setPanelObservatory(t, `{"interval":"90s","sampling":5}`)
	svc := &SubBalancerService{}
	for i, ov := range []*model.SubBalancerObservatory{
		{Sampling: 1000},
		{Interval: "2600h"},
	} {
		if _, err := svc.Create(&model.SubBalancer{
			Remark: "safe", Strategy: "leastPing", InboundIds: []int{1}, Observatory: ov,
		}); err != nil {
			t.Fatalf("case %d: safe partial override rejected: %v", i, err)
		}
	}
}

func TestSubBalancerServiceRejectedTimingUpdateLeavesRowIntact(t *testing.T) {
	setupSubBalancerDB(t)
	setPanelObservatory(t, `{"interval":"90s","sampling":5}`)
	svc := &SubBalancerService{}
	created, err := svc.Create(&model.SubBalancer{
		Remark: "intact", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Interval: "2m", Sampling: 7},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_, err = svc.Update(created.Id, &model.SubBalancer{
		Remark: "changed", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "together exceed") {
		t.Fatalf("Update error = %v, want combined timing error", err)
	}
	stored, err := svc.Get(created.Id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.Remark != "intact" || stored.Observatory == nil ||
		stored.Observatory.Interval != "2m" || stored.Observatory.Sampling != 7 {
		t.Fatalf("rejected update mutated row: %+v observatory=%+v", stored, stored.Observatory)
	}
}

func TestSubBalancerServiceGlobalChangeRecovery(t *testing.T) {
	setupSubBalancerDB(t)
	setPanelObservatory(t, `{"interval":"90s","sampling":5}`)
	svc := &SubBalancerService{}
	created, err := svc.Create(&model.SubBalancer{
		Remark: "recover", Strategy: "leastPing", InboundIds: []int{1}, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Sampling: 1000},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	setPanelObservatory(t, `{"interval":"2600h","sampling":5}`)

	disabled := false
	if _, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "recover", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Sampling: 1000},
	}, &disabled); err == nil || !strings.Contains(err.Error(), "together exceed") {
		t.Fatalf("toggle after global change error = %v, want timing error", err)
	}
	stored, err := svc.Get(created.Id)
	if err != nil {
		t.Fatalf("get after rejected toggle: %v", err)
	}
	if !stored.Enabled || stored.Observatory == nil || stored.Observatory.Sampling != 1000 {
		t.Fatalf("rejected toggle changed row: %+v observatory=%+v", stored, stored.Observatory)
	}

	cleared, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "recover", Strategy: "leastPing", InboundIds: []int{1},
	}, &disabled)
	if err != nil {
		t.Fatalf("clear override and disable: %v", err)
	}
	if cleared.Enabled || cleared.Observatory != nil {
		t.Fatalf("recovery result enabled=%v observatory=%+v, want disabled and cleared", cleared.Enabled, cleared.Observatory)
	}

	if _, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "recover", Strategy: "leastPing", InboundIds: []int{1}, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Sampling: 1000},
	}, nil); err == nil || !strings.Contains(err.Error(), "together exceed") {
		t.Fatalf("edit keeping unsafe inherited interval error = %v, want timing error", err)
	}
	recovered, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "recover", Strategy: "leastPing", InboundIds: []int{1}, Enabled: true,
		Observatory: &model.SubBalancerObservatory{Interval: "2m", Sampling: 1000},
	}, nil)
	if err != nil {
		t.Fatalf("explicit edit to safe pair: %v", err)
	}
	if recovered.Observatory == nil || recovered.Observatory.Interval != "2m" || recovered.Observatory.Sampling != 1000 {
		t.Fatalf("recovered override = %+v, want 2m/1000", recovered.Observatory)
	}
}

func TestSubBalancerServicePanelLookupFailureDoesNotSaveTiming(t *testing.T) {
	setupSubBalancerDB(t)
	if err := database.GetDB().Migrator().DropTable(&model.Setting{}); err != nil {
		t.Fatalf("drop settings table: %v", err)
	}
	svc := &SubBalancerService{}
	_, err := svc.Create(&model.SubBalancer{
		Remark: "no-panel", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Sampling: 3},
	})
	if err == nil || !strings.Contains(err.Error(), "cannot be validated against the panel setting") {
		t.Fatalf("Create error = %v, want panel lookup error", err)
	}
	var count int64
	if err := database.GetDB().Model(&model.SubBalancer{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("stored %d balancer row(s), want 0", count)
	}
}
