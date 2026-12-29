package web

import (
	"context"
	"fmt"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// The node hands a reset on to a node of its own that is away. One of the cycle that server makes by itself,
// and to repeat it later wiped what was used there since.
func TestNodePassesAScheduledResetOnAsOne(t *testing.T) {
	node := startContractNode(t)
	master := node.masterWithToken(t, model.ApiScopeNodeSync)
	db := database.GetDB()
	if err := master.AddInbound(t.Context(), masterInbound("middle", true, "c0", "c1", "c2")); err != nil {
		t.Fatal(err)
	}
	below := model.Node{Name: "below", Scheme: "http", Address: "127.0.0.1", Port: 1, BasePath: "/", ApiToken: "tok", Enable: true, AllowPrivateAddress: true}
	if err := db.Create(&below).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("tag = ?", contractTag).
		Updates(map[string]any{"node_id": below.Id, "origin_node_guid": "below"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, scheduled := range []bool{true, false} {
		t.Run(fmt.Sprintf("scheduled=%t", scheduled), func(t *testing.T) {
			ctx := t.Context()
			if scheduled {
				ctx = runtime.WithScheduledReset(ctx)
			}
			for name, reset := range map[string]func(context.Context) error{
				"client":  func(ctx context.Context) error { return master.ResetClientTraffic(ctx, nil, "c0") },
				"clients": func(ctx context.Context) error { return master.ResetClientTraffics(ctx, []string{"c1", "c2"}) },
				"inbound": func(ctx context.Context) error { return master.ResetInboundTraffic(ctx, masterInbound("middle", true)) },
			} {
				if err := reset(ctx); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			var clients []model.NodePendingReset
			var inbounds []model.NodePendingInboundReset
			if err := db.Order("email").Find(&clients).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Find(&inbounds).Error; err != nil {
				t.Fatal(err)
			}
			if len(clients) != 3 || len(inbounds) != 1 {
				t.Fatalf("%d clients and %d inbounds wait for the server below, want 3 and 1", len(clients), len(inbounds))
			}
			for _, row := range clients {
				if row.OnSchedule != scheduled {
					t.Errorf("%s waits with on schedule=%t", row.Email, row.OnSchedule)
				}
			}
			if inbounds[0].OnSchedule != scheduled {
				t.Errorf("the inbound waits with on schedule=%t", inbounds[0].OnSchedule)
			}
		})
	}
}
