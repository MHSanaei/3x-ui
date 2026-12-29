package service

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A master older than this build sends its own row ids along. One of them is likely to be an inbound or a host
// of this node too, but a different one.
func TestPushedClientIgnoresTheIdsOfItsMaster(t *testing.T) {
	const owner = "a1b2c3d4-0000-4000-8000-000000000001"
	setupBulkDB(t)
	ib := mkInbound(t, 51931, model.WireGuard, wgServerSettings())
	inbounds := &InboundService{FromNodeSync: true, MasterGuid: owner}
	clients := &ClientService{FromNodeSync: true, MasterGuid: owner}
	pushed := model.Client{
		Email: "a@x", SubID: "suba", Enable: true, AllowedIPs: []string{"10.0.0.7/32"},
		ClientHostRuleIds: []int{4}, AllowedIPsByInbound: map[int][]string{ib.Id: {"10.0.0.99/32"}},
	}
	check := func(step string, want []int) {
		t.Helper()
		if got := inboundClientByEmail(t, ib.Id, "a@x").AllowedIPs; !slices.Equal(got, []string{"10.0.0.7/32"}) {
			t.Fatalf("%s: address = %v, want the one meant for this inbound", step, got)
		}
		if got := lookupClientRecord(t, "a@x").ClientHostRuleIds; !slices.Equal(got, want) {
			t.Fatalf("%s: host rules = %v, want %v", step, got, want)
		}
	}

	if _, err := clients.Create(inbounds, &ClientCreatePayload{Client: pushed, InboundIds: []int{ib.Id}}); err != nil {
		t.Fatal(err)
	}
	check("created", nil)

	record := lookupClientRecord(t, "a@x")
	if err := database.GetDB().Model(&record).UpdateColumn("client_host_rule_ids", model.EncodeClientHostRuleIds([]int{9})).Error; err != nil {
		t.Fatal(err)
	}
	pushed.Comment = "edited"
	if _, err := clients.Update(inbounds, record.Id, pushed, 0); err != nil {
		t.Fatal(err)
	}
	check("edited", []int{9})

	push := *mustInbound(t, ib.Id)
	push.ClientStats = nil
	entry := inboundClientByEmail(t, ib.Id, "a@x")
	entry.ClientHostRuleIds, entry.Comment, entry.UpdatedAt = []int{4}, "again", entry.UpdatedAt+60_000
	var fields map[string]any
	if err := json.Unmarshal([]byte(push.Settings), &fields); err != nil {
		t.Fatal(err)
	}
	fields["clients"] = []model.Client{entry}
	settings, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	push.Settings = string(settings)
	if _, _, err := inbounds.UpdateInbound(&push); err != nil {
		t.Fatal(err)
	}
	if got := lookupClientRecord(t, "a@x").Comment; got != "again" {
		t.Fatalf("the edit did not arrive: comment = %q", got)
	}
	check("inbound edited", []int{9})

	copied := push
	copied.Tag, copied.Port, copied.Settings = "second", 51932, `{"decryption":"none","clients":[{"email":"b@x","subId":"subb","enable":true,"id":"c8d1c6a6-9a0f-4a59-8b4c-0f0d3e2b7a01","clientHostRuleIds":[4]}]}`
	copied.Protocol = model.VLESS
	if _, _, err := inbounds.AddInbound(&copied); err != nil {
		t.Fatal(err)
	}
	if got := lookupClientRecord(t, "b@x").ClientHostRuleIds; got != nil {
		t.Fatalf("inbound added: host rules = %v, want none", got)
	}
}

func mustInbound(t *testing.T, id int) *model.Inbound {
	t.Helper()
	ib, err := (&InboundService{}).GetInbound(id)
	if err != nil {
		t.Fatal(err)
	}
	return ib
}
