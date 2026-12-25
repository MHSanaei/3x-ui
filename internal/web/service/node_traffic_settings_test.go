package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

func setupNodeTrafficSettings(t *testing.T) {
	t.Helper()
	setupConflictDB(t)
	const template = `{"outbounds":[
		{"protocol":"freedom","tag":"direct"},
		{"protocol":"vless","tag":"edge-v4","settings":{"address":"192.0.2.1","port":443,"id":"11111111-1111-4111-8111-111111111111","encryption":"none"}},
		{"protocol":"vless","tag":"edge-v6","settings":{"address":"2001:db8::1","port":443,"id":"11111111-1111-4111-8111-111111111111","encryption":"none"}}
	]}`
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", template); err != nil {
		t.Fatal(err)
	}
}

func TestNodeTrafficSettingsSurviveLegacyUpdate(t *testing.T) {
	setupNodeTrafficSettings(t)
	svc := &NodeService{}
	request := func(extra string) *NodeMutationRequest {
		t.Helper()
		var req NodeMutationRequest
		if err := json.Unmarshal([]byte(`{"name":"edge","address":"192.0.2.1","port":2053,"enable":true`+extra+`}`), &req); err != nil {
			t.Fatal(err)
		}
		return &req
	}
	view, err := svc.CreateFromRequest(request(`,"apiToken":"token","trafficCheckInterval":60,"trafficProbeTag":" edge-v4 ","trafficCheck":{"tag":"edge-v4","status":"healthy","lastSuccess":123,"lastCheck":456,"failures":2}`))
	if err != nil {
		t.Fatal(err)
	}
	check := func(interval, threshold int, tag string) {
		t.Helper()
		got, err := svc.GetViewById(view.Id)
		if err != nil {
			t.Fatal(err)
		}
		if got.TrafficCheckInterval != interval || got.TrafficFailureThreshold != threshold || got.TrafficProbeTag != tag {
			t.Fatalf("traffic settings = %d / %d / %v, want %d / %d / %v", got.TrafficCheckInterval, got.TrafficFailureThreshold, got.TrafficProbeTag, interval, threshold, tag)
		}
		if interval == 0 {
			if got.TrafficCheck != nil {
				t.Fatalf("check while disabled: %+v", got.TrafficCheck)
			}
			return
		}
		want := NodeTrafficCheck{Tag: tag, Status: "unknown"}
		if got.TrafficCheck == nil || *got.TrafficCheck != want {
			t.Fatalf("traffic check = %+v, want %+v", got.TrafficCheck, want)
		}
	}
	check(60, 10, "edge-v4")
	for _, test := range []struct {
		fields              string
		interval, threshold int
		tag                 string
	}{
		{`,"trafficFailureThreshold":1`, 60, 1, "edge-v4"},
		{`,"trafficProbeTag":" edge-v6 "`, 60, 1, "edge-v6"},
		{`,"trafficCheckInterval":3600`, 3600, 1, "edge-v6"},
		{`,"remark":"legacy edit"`, 3600, 1, "edge-v6"},
		{`,"trafficFailureThreshold":10`, 3600, 10, "edge-v6"},
		{`,"trafficCheckInterval":0`, 0, 10, "edge-v6"},
		{`,"trafficCheckInterval":300`, 300, 10, "edge-v6"},
	} {
		if err := svc.UpdateFromRequest(view.Id, request(test.fields)); err != nil {
			t.Fatal(err)
		}
		check(test.interval, test.threshold, test.tag)
	}

	// Administrators can turn off probes even after deleting the outbound.
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"outbounds":[]}`); err != nil {
		t.Fatal(err)
	}
	legacy := request(`,"remark":"edited after proxy removal"`)
	if got, err := svc.NodeFromRequestForSave(view.Id, legacy); err != nil || got.TrafficProbeTag != "edge-v6" {
		t.Fatalf("legacy preflight lost the stored proxy: %v", err)
	}
	if err := svc.UpdateFromRequest(view.Id, legacy); err != nil {
		t.Fatalf("stale probe tag blocked a legacy edit: %v", err)
	}
	check(300, 10, "edge-v6")
	if got, err := svc.GetViewById(view.Id); err != nil || got.Remark != legacy.Remark {
		t.Fatalf("legacy edit did not persist: %v", err)
	}
	if err := (&XraySettingService{}).SaveXraySetting(`{"outbounds":[{"protocol":"freedom","tag":"direct"}]}`); err != nil {
		t.Fatalf("already missing proxy blocked an unrelated template change: %v", err)
	}
	if err := svc.UpdateFromRequest(view.Id, request(`,"trafficCheckInterval":0`)); err != nil {
		t.Fatal(err)
	}
	check(0, 10, "edge-v6")
	if err := svc.UpdateFromRequest(view.Id, request(`,"trafficProbeTag":""`)); err != nil {
		t.Fatal(err)
	}
	check(0, 10, "")
}

func TestNodeTrafficRejectsInvalidPartialEditsBeforeProbeAndSave(t *testing.T) {
	setupNodeTrafficSettings(t)
	svc := &NodeService{}
	req := NodeMutationRequest{Name: "edge", Address: "192.0.2.1", Port: 2053, Enable: true, ApiToken: new("token"), TrafficCheckInterval: new(120)}
	if _, err := svc.CreateFromRequest(&req); err == nil || !strings.Contains(err.Error(), "trafficProbeTag") {
		t.Fatalf("missing proxy tag: %v", err)
	}
	req.TrafficProbeTag = new("edge-v4")
	view, err := svc.CreateFromRequest(&req)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		interval, threshold *int
		tag                 *string
		want                string
	}{
		{"below minimum", new(59), nil, nil, "trafficCheckInterval"},
		{"above maximum", new(3601), nil, nil, "trafficCheckInterval"},
		{"zero threshold", nil, new(0), nil, "trafficFailureThreshold"},
		{"excessive threshold", nil, new(11), nil, "trafficFailureThreshold"},
		{"empty tag", nil, nil, new(""), "trafficProbeTag"},
		{"blank tag", nil, nil, new("  "), "trafficProbeTag"},
		{"unknown tag", nil, nil, new("missing"), "trafficProbeTag"},
		{"direct instead of proxy", nil, nil, new("direct"), "trafficProbeTag"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edit := req
			edit.TrafficCheckInterval, edit.TrafficFailureThreshold, edit.TrafficProbeTag = tc.interval, tc.threshold, tc.tag
			if _, err := svc.NodeFromRequestForSave(view.Id, &edit); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("pre-probe error = %v, want rejection (%q)", err, tc.want)
			}
			if err := svc.UpdateFromRequest(view.Id, &edit); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("save error = %v, want rejection (%q)", err, tc.want)
			}
		})
	}
	nodes, err := svc.ListOperational()
	if err != nil || len(nodes) != 1 || nodes[0].TrafficCheckInterval != 120 || nodes[0].TrafficFailureThreshold != 10 || nodes[0].TrafficProbeTag != *req.TrafficProbeTag {
		t.Fatalf("invalid edit reached the monitoring job, node count %d, error %v", len(nodes), err)
	}
}

func TestNodeTrafficStateClearsOnlyOnRouteOrEnableChanges(t *testing.T) {
	svc := &NodeService{}
	req := NodeMutationRequest{
		Name: "edge", Address: "192.0.2.1", Port: 2053, Enable: true, ApiToken: new("token"),
		TrafficCheckInterval: new(300), TrafficProbeTag: new("edge-v4"),
	}
	const saved = `{"failures":2}`
	for _, tc := range []struct {
		name                string
		interval, threshold *int
		tag                 *string
		setEnable           *bool
		want                string
	}{
		{"management edit", nil, nil, nil, nil, saved},
		{"timing edit", new(120), new(4), new(" edge-v4 "), nil, saved},
		{"new route", nil, nil, new("edge-v6"), nil, ""},
		{"monitor off", new(0), nil, nil, nil, ""},
		{"node disabled", nil, nil, nil, new(false), ""},
		{"node still enabled", nil, nil, nil, new(true), saved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupNodeTrafficSettings(t)
			n, err := svc.CreateFromRequest(&req)
			if err != nil {
				t.Fatal(err)
			}
			if err := database.GetDB().Exec("UPDATE nodes SET traffic_check_state = ? WHERE id = ?", saved, n.Id).Error; err != nil {
				t.Fatal(err)
			}
			if tc.setEnable != nil {
				err = svc.SetEnable(n.Id, *tc.setEnable)
			} else {
				edit := req
				edit.Remark = "updated"
				edit.TrafficCheckInterval, edit.TrafficFailureThreshold, edit.TrafficProbeTag = tc.interval, tc.threshold, tc.tag
				err = svc.UpdateFromRequest(n.Id, &edit)
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := svc.GetById(n.Id)
			if err != nil {
				t.Fatal(err)
			}
			if got.TrafficCheckState != tc.want {
				t.Fatalf("traffic state = %q, want %q", got.TrafficCheckState, tc.want)
			}
		})
	}
}
