package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A node takes no push of a protocol that belongs to the panel itself, so after a move the inbound there could
// be neither edited nor switched on from here.
func TestMovePreviewRefusesAProtocolTheNodeCannotHost(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	db := database.GetDB()
	nodes := make([]*model.Node, 2)
	for i := range nodes {
		nodes[i] = &model.Node{Name: string(rune('a' + i)), Address: "127.0.0.1", Port: 1, Scheme: "http", ApiToken: "t", Enable: true, Status: "online", PanelVersion: "v3.12.0", AllowPrivateAddress: true}
		if err := db.Create(nodes[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, tc := range []struct {
		protocol model.Protocol
		from     *int
		to       int
		refused  bool
	}{
		{model.HTTP, nil, nodes[0].Id, true},
		{model.Tunnel, &nodes[0].Id, nodes[1].Id, true},
		{model.HTTP, &nodes[0].Id, 0, false},
		{model.VLESS, nil, nodes[0].Id, false},
	} {
		ib := &model.Inbound{UserId: 1, Tag: string(rune('k' + i)), Port: 45100 + i, Protocol: tc.protocol, NodeID: tc.from, Settings: `{"clients":[]}`}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		_, err := (&InboundService{}).PreviewDisabledInboundMove(t.Context(), 1, ib.Id, tc.to)
		if err == nil {
			t.Fatalf("%s: a move got through without a server", tc.protocol)
		}
		if refused := strings.Contains(err.Error(), "cannot be assigned to a node"); refused != tc.refused {
			t.Errorf("%s to node %d: %v, want refused for its protocol=%t", tc.protocol, tc.to, err, tc.refused)
		}
	}
}
