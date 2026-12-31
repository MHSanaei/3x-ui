package service

import (
	"context"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type sentInboundRuntime struct {
	fakeNodeRuntime
	settings []string
}

func (r *sentInboundRuntime) UpdateInbound(_ context.Context, _, sent *model.Inbound) error {
	r.settings = append(r.settings, sent.Settings)
	return nil
}

// Fallbacks live in their own table, and only the pushed payload carries them to the node.
func TestNodeInboundFallbacksReachTheNode(t *testing.T) {
	setupBulkDB(t)
	sent := &sentInboundRuntime{}
	node := &model.Node{Name: "n1", Address: "127.0.0.1", Port: 2096, ApiToken: "tok", Enable: true, Status: "online"}
	db := database.GetDB()
	if err := db.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	useTestRuntimeManager(t).SetRuntimeOverride(node.Id, sent)
	ib := nodeInbound(t, node.Id, 41931, nil)
	if err := db.Model(ib).Updates(map[string]any{
		"stream_settings": `{"network":"tcp","security":"reality","realitySettings":{}}`,
		"settings":        `{"clients":[],"decryption":"none"}`,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&FallbackService{}).SetByMaster(ib.Id, []FallbackInput{{Dest: "8080"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, dirty, _, err := (&NodeService{}).NodeSyncState(node.Id); err != nil || !dirty {
		t.Fatalf("changed fallbacks left the node with nothing to deliver: %v", err)
	}
	if _, err := (&InboundService{}).SetInboundEnable(ib.Id, false); err != nil {
		t.Fatal(err)
	}
	if len(sent.settings) != 1 || !strings.Contains(sent.settings[0], `"8080"`) {
		t.Fatalf("switching the inbound off sent %q, want its fallback included", sent.settings)
	}
	stored, err := (&InboundService{}).GetInbound(ib.Id)
	if err != nil {
		t.Fatal(err)
	}
	cutOff := []trafficInboundUpdatePlan{{oldInbound: *stored, newInbound: *stored}}
	(&InboundService{}).applyTrafficRemotePlans(cutOff, reserveTrafficRemoteTurns(cutOff))
	if len(sent.settings) != 2 || !strings.Contains(sent.settings[1], `"8080"`) {
		t.Fatalf("switching a client off sent %q, want the fallback included", sent.settings)
	}
}
