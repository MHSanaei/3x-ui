package service

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func nestedVlessTemplate(testseed string) string {
	return `{"outbounds":[{"tag":"direct","protocol":"freedom"},{"tag":"edge","protocol":"vless","settings":{"vnext":[{"address":"1.2.3.4","port":443,
		"users":[{"id":"5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333","encryption":"none","flow":"xtls-rprx-vision","testseed":` + testseed + `}]}]},
		"streamSettings":{"network":"tcp","security":"tls"}}]}`
}

// A template pasted from a guide or an older panel nests the server; the core refuses
// that shape (#7505), so the save stores what the core can start.
func TestSaveXraySettingStoresNestedOutboundsFlat(t *testing.T) {
	setupSettingTestDB(t)
	svc := &XraySettingService{}
	if err := svc.SaveXraySetting(nestedVlessTemplate(`[100,50,99,30,1]`)); err != nil {
		t.Fatalf("SaveXraySetting: %v", err)
	}
	stored, err := svc.GetXrayConfigTemplate()
	if err != nil {
		t.Fatal(err)
	}
	var template struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(stored), &template); err != nil {
		t.Fatal(err)
	}
	var edge struct {
		Settings map[string]any `json:"settings"`
	}
	if err := json.Unmarshal(template.Outbounds[1], &edge); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"address": "1.2.3.4", "port": float64(443), "id": "5f2eb9d6-3a2f-4a55-9812-6ea1e2f7a333",
		"encryption": "none", "flow": "xtls-rprx-vision",
		"testseed": []any{float64(100), float64(50), float64(99), float64(30), float64(1)},
	}
	if !reflect.DeepEqual(edge.Settings, want) {
		t.Fatalf("stored settings = %v, want %v", edge.Settings, want)
	}
	if err := xray.ValidateOutboundConfig(template.Outbounds[1]); err != nil {
		t.Fatalf("the core refuses the stored outbound: %v", err)
	}
}

// Lifting the user must not launder a seed the core would panic on (#7693).
func TestSaveXraySettingStillRefusesABadNestedTestseed(t *testing.T) {
	setupSettingTestDB(t)
	err := (&XraySettingService{}).SaveXraySetting(nestedVlessTemplate(`[100,50,100,30,null]`))
	if err == nil || !strings.Contains(err.Error(), "testseed") {
		t.Fatalf("SaveXraySetting = %v, want the testseed refusal", err)
	}
}
