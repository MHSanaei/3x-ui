package service

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
)

var subBalancerLoggerOnce sync.Once

func setupSubBalancerDB(t *testing.T) {
	t.Helper()
	subBalancerLoggerOnce.Do(func() { xuilogger.InitLogger(logging.ERROR) })
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
}

func TestSubBalancerServiceCRUD(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	created, err := svc.Create(&model.SubBalancer{
		Remark: "auto", Strategy: "", InboundIds: []int{1, 2}, SortOrder: 0, Enabled: false,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created.Strategy != "random" {
		t.Fatalf("strategy = %q, want normalized random", created.Strategy)
	}
	if created.SortOrder != 1 {
		t.Fatalf("sortOrder = %d, want normalized 1", created.SortOrder)
	}
	stored, err := svc.Get(created.Id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.Enabled {
		t.Fatal("explicit disabled balancer must be stored disabled")
	}

	second, err := svc.Create(&model.SubBalancer{
		Remark: "second", Strategy: "leastPing", InboundIds: []int{1}, SortOrder: 3, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create second: %v", err)
	}

	list, err := svc.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 2 || list[0].Id != created.Id || list[1].Id != second.Id {
		t.Fatalf("list order = [%d %d], want [%d %d]", list[0].Id, list[1].Id, created.Id, second.Id)
	}

	enabledFalse := false
	updated, err := svc.Update(second.Id, &model.SubBalancer{
		Remark: "renamed", Strategy: "leastLoad", InboundIds: []int{2}, SortOrder: 2,
	}, &enabledFalse)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Remark != "renamed" || updated.Strategy != "leastLoad" || updated.SortOrder != 2 || updated.Enabled {
		t.Fatalf("update stored wrong row: %+v", updated)
	}
	after, err := svc.Get(second.Id)
	if err != nil {
		t.Fatalf("get after update: %v", err)
	}
	if after.Enabled || after.Strategy != "leastLoad" || len(after.InboundIds) != 1 || after.InboundIds[0] != 2 {
		t.Fatalf("update did not persist: %+v", after)
	}

	if err := svc.Delete(created.Id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	list, err = svc.List()
	if err != nil {
		t.Fatalf("list after delete: %v", err)
	}
	if len(list) != 1 || list[0].Id != second.Id {
		t.Fatalf("list after delete = %v", list)
	}
}

// roundRobin is a valid xray routing strategy (selects outbounds in order) and
// must pass the same validation as the other three.
func TestSubBalancerServiceRoundRobin(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	created, err := svc.Create(&model.SubBalancer{
		Remark: "rr", Strategy: "roundRobin", InboundIds: []int{1, 2}, SortOrder: 1, Enabled: true,
	})
	if err != nil {
		t.Fatalf("create roundRobin: %v", err)
	}
	if created.Strategy != "roundRobin" {
		t.Fatalf("strategy = %q, want roundRobin", created.Strategy)
	}
	stored, err := svc.Get(created.Id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if stored.Strategy != "roundRobin" {
		t.Fatalf("stored strategy = %q, want roundRobin", stored.Strategy)
	}
}

// Deleting a missing balancer reports not-found instead of success:true, so
// a stale UI row can't claim a delete that touched nothing.
func TestSubBalancerServiceDeleteNotFound(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}
	if err := svc.Delete(999); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("Delete(999) = %v, want a not-found error", err)
	}
}

func TestSubBalancerServiceValidation(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	cases := []struct {
		name string
		row  model.SubBalancer
		want string
	}{
		{"empty remark", model.SubBalancer{Strategy: "random", InboundIds: []int{1}}, "remark is required"},
		{"bad strategy", model.SubBalancer{Remark: "x", Strategy: "fastest", InboundIds: []int{1}}, "invalid balancer strategy"},
		{"no inbounds", model.SubBalancer{Remark: "x", Strategy: "random"}, "at least one inbound"},
		{"long remark", model.SubBalancer{Remark: strings.Repeat("x", 257), Strategy: "random", InboundIds: []int{1}}, "max 256"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(&tc.row)
			if err == nil {
				t.Fatal("create must fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

// Weights are a leastLoad-only knob (xray ignores costs elsewhere); non-positive
// weights are rejected rather than defaulted — a zero means "never pick this".
func TestSubBalancerServiceWeightValidation(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	if _, err := svc.Create(&model.SubBalancer{
		Remark: "w", Strategy: "random", InboundIds: []int{1},
		MemberWeights: map[int]float64{1: 0.5},
	}); err == nil || !strings.Contains(err.Error(), "leastLoad strategy") {
		t.Fatalf("weights with random = %v, want leastLoad-strategy error", err)
	}

	if _, err := svc.Create(&model.SubBalancer{
		Remark: "w", Strategy: "leastLoad", InboundIds: []int{1},
		MemberWeights: map[int]float64{1: -0.5},
	}); err == nil || !strings.Contains(err.Error(), "positive float32") {
		t.Fatalf("negative weight = %v, must be rejected", err)
	}

	if _, err := svc.Create(&model.SubBalancer{
		Remark: "w", Strategy: "leastLoad", InboundIds: []int{1},
		MemberWeights: map[int]float64{1: 1e39},
	}); err == nil || !strings.Contains(err.Error(), "positive float32") {
		t.Fatalf("above-float32 weight = %v, must be rejected", err)
	}

	if _, err := svc.Create(&model.SubBalancer{
		Remark: "w", Strategy: "leastLoad", InboundIds: []int{1},
		MemberWeights: map[int]float64{1: 1e-50},
	}); err == nil || !strings.Contains(err.Error(), "positive float32") {
		t.Fatalf("underflowing weight = %v, must be rejected", err)
	}

	stray, err := svc.Create(&model.SubBalancer{
		Remark: "stray", Strategy: "leastLoad", InboundIds: []int{1, 2},
		MemberWeights: map[int]float64{2: 0.25, 99: 3.0},
	})
	if err != nil {
		t.Fatalf("create with stray weight id: %v", err)
	}
	stored, err := svc.Get(stray.Id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(stored.MemberWeights) != 1 || stored.MemberWeights[2] != 0.25 {
		t.Fatalf("memberWeights = %v, want only {2:0.25} (id 99 dropped)", stored.MemberWeights)
	}

	reweighted, err := svc.Update(stray.Id, &model.SubBalancer{
		Remark: "stray", Strategy: "leastLoad", InboundIds: []int{1, 2},
		MemberWeights: map[int]float64{1: 2.5}, SortOrder: 1,
	}, nil)
	if err != nil {
		t.Fatalf("update weights: %v", err)
	}
	if reweighted.MemberWeights[1] != 2.5 || len(reweighted.MemberWeights) != 1 {
		t.Fatalf("updated memberWeights = %v, want {1:2.5}", reweighted.MemberWeights)
	}

	cleared, err := svc.Update(stray.Id, &model.SubBalancer{
		Remark: "stray", Strategy: "leastLoad", InboundIds: []int{1, 2}, SortOrder: 1,
	}, nil)
	if err != nil {
		t.Fatalf("update without weights: %v", err)
	}
	if cleared.MemberWeights != nil {
		t.Fatalf("absent memberWeights must clear stored weights, got %v", cleared.MemberWeights)
	}

	// A toggle-style update (weights key absent) must not erase stored weights
	// when the payload carries them back — re-Get to prove the column survived.
	toggled, err := svc.Update(stray.Id, &model.SubBalancer{
		Remark: "stray", Strategy: "leastLoad", InboundIds: []int{1, 2},
		MemberWeights: map[int]float64{1: 2.5}, SortOrder: 1,
	}, nil)
	if err != nil {
		t.Fatalf("toggle-style update with weights: %v", err)
	}
	reget, err := svc.Get(toggled.Id)
	if err != nil {
		t.Fatalf("get after toggle-style update: %v", err)
	}
	if len(reget.MemberWeights) != 1 || reget.MemberWeights[1] != 2.5 {
		t.Fatalf("re-Get memberWeights = %v, want persisted {1:2.5}", reget.MemberWeights)
	}
}

// A per-balancer override is probing-strategy only, and each field is checked
// on write so the renderer never has to drop a value the admin typed.
func TestSubBalancerServiceObservatoryValidation(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	cases := []struct {
		name string
		row  model.SubBalancer
		want string
	}{
		{"random strategy", model.SubBalancer{Remark: "x", Strategy: "random", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "2m"}}, "leastPing/leastLoad strategy"},
		{"roundRobin strategy", model.SubBalancer{Remark: "x", Strategy: "roundRobin", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Sampling: 3}}, "leastPing/leastLoad strategy"},
		{"relative destination", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "/generate_204"}}, "absolute http(s) URL"},
		{"non-http scheme", model.SubBalancer{Remark: "x", Strategy: "leastLoad", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "ftp://probe.example/204"}}, "absolute http(s) URL"},
		{"unparseable interval", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "soon"}}, "at least 60s"},
		{"unitless interval", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "60"}}, "at least 60s"},
		{"spaced compound interval", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "1m 30s"}}, "at least 60s"},
		{"sub-minute interval", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "59s"}}, "at least 60s"},
		{"zero interval", model.SubBalancer{Remark: "x", Strategy: "leastLoad", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Interval: "0s"}}, "at least 60s"},
		{"negative sampling", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Sampling: -1}}, "between 1 and 1000"},
		// xray reads the count into an int32: an overflowed value must not be stored.
		{"sampling above cap", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Sampling: 1001}}, "between 1 and 1000"},
		{"sampling int32 overflow", model.SubBalancer{Remark: "x", Strategy: "leastLoad", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Sampling: 1 << 31}}, "between 1 and 1000"},
		{"hostless destination", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "http://"}}, "with a host"},
		{"opaque destination", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "http:opaque"}}, "with a host"},
		{"port-only destination", model.SubBalancer{Remark: "x", Strategy: "leastPing", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "https://:443"}}, "with a host"},
		{"hostless https destination", model.SubBalancer{Remark: "x", Strategy: "leastLoad", InboundIds: []int{1}, Observatory: &model.SubBalancerObservatory{Destination: "https:///generate_204"}}, "with a host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Create(&tc.row)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Create = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestSubBalancerServiceObservatoryAccepted(t *testing.T) {
	setupSubBalancerDB(t)
	svc := &SubBalancerService{}

	created, err := svc.Create(&model.SubBalancer{
		Remark: "probe", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Destination: " https://probe.example/204 ", Interval: " 60s ", Sampling: 3},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	stored, err := svc.Get(created.Id)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	want := &model.SubBalancerObservatory{Destination: "https://probe.example/204", Interval: "60s", Sampling: 3}
	if *stored.Observatory != *want {
		t.Fatalf("stored observatory = %+v, want %+v", stored.Observatory, want)
	}

	for i, interval := range []string{"60s", "1m0s", "1h", " 90s "} {
		if _, err := svc.Create(&model.SubBalancer{
			Remark: fmt.Sprintf("dur-%d", i), Strategy: "leastPing", InboundIds: []int{1},
			Observatory: &model.SubBalancerObservatory{Interval: interval},
		}); err != nil {
			t.Fatalf("create with interval %q: %v", interval, err)
		}
	}

	partial, err := svc.Create(&model.SubBalancer{
		Remark: "partial", Strategy: "leastLoad", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Interval: "2m"},
	})
	if err != nil {
		t.Fatalf("create partial: %v", err)
	}
	if partial.Observatory.Interval != "2m" || partial.Observatory.Destination != "" || partial.Observatory.Sampling != 0 {
		t.Fatalf("partial observatory = %+v, want interval only", partial.Observatory)
	}

	// The sampling bounds are inclusive; 1 is a real count, not "unset".
	for _, sampling := range []int{1, SubBalancerMaxObservatorySampling} {
		if _, err := svc.Create(&model.SubBalancer{
			Remark: fmt.Sprintf("edge-%d", sampling), Strategy: "leastLoad", InboundIds: []int{1},
			Observatory: &model.SubBalancerObservatory{Sampling: sampling},
		}); err != nil {
			t.Fatalf("create with sampling %d: %v", sampling, err)
		}
	}

	// An override with no value set means "use the panel setting": store nothing.
	empty, err := svc.Create(&model.SubBalancer{
		Remark: "empty", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Destination: "  ", Interval: ""},
	})
	if err != nil {
		t.Fatalf("create empty: %v", err)
	}
	if empty.Observatory != nil {
		t.Fatalf("all-empty observatory = %+v, want nil", empty.Observatory)
	}

	// Update is a full-row replace: the override is saved when sent and cleared when absent.
	updated, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "probe", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Sampling: 5},
	}, nil)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if updated.Observatory.Destination != "" || updated.Observatory.Interval != "" || updated.Observatory.Sampling != 5 {
		t.Fatalf("updated observatory = %+v, want sampling 5 only", updated.Observatory)
	}
	cleared, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "probe", Strategy: "leastPing", InboundIds: []int{1},
	}, nil)
	if err != nil {
		t.Fatalf("update without observatory: %v", err)
	}
	if cleared.Observatory != nil {
		t.Fatalf("absent observatory must clear the stored override, got %+v", cleared.Observatory)
	}

	// Switching to a non-probing strategy clears the override; sending one is rejected.
	seeded, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "probe", Strategy: "leastPing", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Sampling: 4},
	}, nil)
	if err != nil {
		t.Fatalf("seed override before switch: %v", err)
	}
	if seeded.Observatory == nil {
		t.Fatal("seed override before switch: observatory nil")
	}
	switched, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "probe", Strategy: "random", InboundIds: []int{1},
	}, nil)
	if err != nil {
		t.Fatalf("switch to random: %v", err)
	}
	if switched.Observatory != nil {
		t.Fatalf("switch to random kept observatory %+v, want nil", switched.Observatory)
	}
	if _, err := svc.Update(created.Id, &model.SubBalancer{
		Remark: "probe", Strategy: "roundRobin", InboundIds: []int{1},
		Observatory: &model.SubBalancerObservatory{Sampling: 4},
	}, nil); err == nil || !strings.Contains(err.Error(), "leastPing/leastLoad strategy") {
		t.Fatalf("override on roundRobin = %v, want strategy error", err)
	}
}
