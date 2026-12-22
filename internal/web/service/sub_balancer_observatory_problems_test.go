package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestSubBalancerProblemsObservatoryTiming(t *testing.T) {
	cases := []struct {
		name       string
		panel      string
		strategy   string
		ov         *model.SubBalancerObservatory
		wantCodes  []string
		wantDetail string
	}{
		{
			name:       "both timing fields",
			ov:         &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000},
			wantCodes:  []string{SubBalancerProblemInvalidObservatoryTiming},
			wantDetail: "interval,sampling",
		},
		{
			name:       "sampling only with inherited interval",
			panel:      `{"interval":"2600h","sampling":5}`,
			ov:         &model.SubBalancerObservatory{Sampling: 1000},
			wantCodes:  []string{SubBalancerProblemInvalidObservatoryTiming},
			wantDetail: "sampling",
		},
		{
			name:       "interval only with inherited sampling",
			panel:      `{"interval":"90s","sampling":1000}`,
			ov:         &model.SubBalancerObservatory{Interval: "2600h"},
			wantCodes:  []string{SubBalancerProblemInvalidObservatoryTiming},
			wantDetail: "interval",
		},
		{
			name: "safe override",
			ov:   &model.SubBalancerObservatory{Destination: "http://own.example/204", Interval: "3m", Sampling: 3},
		},
		{
			name:       "invalid individual field is not a joint timing problem",
			ov:         &model.SubBalancerObservatory{Interval: "soon", Sampling: 3},
			wantCodes:  []string{SubBalancerProblemInvalidObservatoryInterval},
			wantDetail: "soon",
		},
		{
			name:       "non-probing strategy still reports stored timing",
			strategy:   "random",
			ov:         &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000},
			wantCodes:  []string{SubBalancerProblemInvalidObservatoryTiming},
			wantDetail: "interval,sampling",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSubBalancerDB(t)
			seedDiagInbound(t, 1, model.VLESS, true)
			setPanelObservatory(t, tc.panel)
			strategy := tc.strategy
			if strategy == "" {
				strategy = "leastPing"
			}
			svc := &SubBalancerService{}
			bal, err := svc.Create(&model.SubBalancer{
				Remark: "timing", Strategy: strategy, InboundIds: []int{1}, SortOrder: 1, Enabled: true,
			})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			bal.Observatory = tc.ov
			if err := database.GetDB().Save(bal).Error; err != nil {
				t.Fatalf("save override: %v", err)
			}
			list, err := svc.ListWithProblems()
			if err != nil {
				t.Fatalf("ListWithProblems: %v", err)
			}
			problems := list[0].Problems
			got := problemCodes(problems)
			if diff := wantCodes(got, tc.wantCodes...); diff != "" {
				t.Fatal(diff)
			}
			if tc.wantDetail != "" {
				for _, p := range problems {
					if p.Code == tc.wantCodes[0] && p.Detail != tc.wantDetail {
						t.Fatalf("detail = %q, want %q", p.Detail, tc.wantDetail)
					}
				}
			}
		})
	}
}

func TestSubBalancerProblemsTimingSkippedWhenPanelLookupFails(t *testing.T) {
	setupSubBalancerDB(t)
	seedDiagInbound(t, 1, model.VLESS, true)
	svc := &SubBalancerService{}
	bal, err := svc.Create(&model.SubBalancer{
		Remark: "no-panel", Strategy: "leastPing", InboundIds: []int{1}, SortOrder: 1, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	bal.Observatory = &model.SubBalancerObservatory{Interval: "2600h", Sampling: 1000}
	if err := database.GetDB().Save(bal).Error; err != nil {
		t.Fatalf("save override: %v", err)
	}
	if err := database.GetDB().Migrator().DropTable(&model.Setting{}); err != nil {
		t.Fatalf("drop settings table: %v", err)
	}
	list, err := svc.ListWithProblems()
	if err != nil {
		t.Fatalf("ListWithProblems: %v", err)
	}
	for _, p := range list[0].Problems {
		if p.Code == SubBalancerProblemInvalidObservatoryTiming {
			t.Fatalf("timing advisory emitted without panel lookup: %+v", p)
		}
	}
}
