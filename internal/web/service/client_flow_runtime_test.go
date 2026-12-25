package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestGetXrayConfig_NormalizesUdp443VisionFlowAtRuntime(t *testing.T) {
	const tag = "udp443-flow"
	seedVlessInbound(t, tag, 43130, []model.Client{
		{Email: "udp@x", ID: "66666666-6666-4666-8666-666666666666", Enable: true, Flow: "xtls-rprx-vision-udp443"},
	})
	if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", tag).
		Updates(map[string]any{"stream_settings": `{"network":"tcp","security":"reality"}`}).Error; err != nil {
		t.Fatalf("set stream: %v", err)
	}
	value, present := emittedClients(t, tag)
	if !present {
		t.Fatal("clients key missing from generated config")
	}
	list, _ := value.([]any)
	if len(list) != 1 {
		t.Fatalf("settings.clients = %#v, want one client", value)
	}
	entry, _ := list[0].(map[string]any)
	if entry["flow"] != "xtls-rprx-vision" {
		t.Fatalf("runtime flow = %#v, want xtls-rprx-vision for stored udp443", entry["flow"])
	}
	var stored model.Inbound
	if err := database.GetDB().Where("tag = ?", tag).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	var link model.ClientInbound
	if err := database.GetDB().Where("inbound_id = ?", stored.Id).First(&link).Error; err != nil {
		t.Fatal(err)
	}
	if link.FlowOverride != "xtls-rprx-vision-udp443" {
		t.Fatalf("stored flow_override = %q, want exact xtls-rprx-vision-udp443", link.FlowOverride)
	}
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", "udp@x").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.Flow != "xtls-rprx-vision-udp443" {
		t.Fatalf("stored record flow = %q, want exact xtls-rprx-vision-udp443", rec.Flow)
	}
}
