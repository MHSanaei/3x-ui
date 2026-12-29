package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// An inbound moves onto a node that knows its client already, from before or from another inbound.
func TestInboundMovesToANodeThatKnowsItsClient(t *testing.T) {
	keepAlive := model.KeepAliveValue("25")
	moved := model.Client{
		ID: oursUUID, Password: "of-a-trojan-inbound", KeepAlive: &keepAlive, Email: "c", SubID: "sub", Enable: true, TotalGB: 2 << 30,
		TrafficReset: "never", TrafficResetDay: 1, ClientHostRuleIds: []int{3},
	}
	entry := func(id, email, sub string) string {
		return `{"id":"` + id + `","email":"` + email + `","subId":"` + sub + `","enable":true,"totalGB":1024,"group":"vip"}`
	}
	for _, tc := range []struct {
		name, by, held string
		attached       bool
		want           error
	}{
		{"left from before with other limits", pushingMaster, entry(oursUUID, "c", "sub"), false, nil},
		{"left from before its credentials and subscription changed", pushingMaster, entry(heldUUID, "c", "old"), false, nil},
		{"on another inbound of the master", pushingMaster, entry(oursUUID, "c", "sub"), true, nil},
		{"the same client on an inbound of another master", otherMaster, entry(oursUUID, "c", "sub"), true, nil},
		{"left by another master with other credentials", otherMaster, entry(heldUUID, "c", "sub"), false, nil},
		{"on an inbound of another master with another password", otherMaster, strings.Replace(entry(oursUUID, "c", "sub"), `"enable"`, `"password":"of-that-inbound","enable"`, 1), true, nil},
		{"on an inbound of another master with other credentials", otherMaster, entry(heldUUID, "c", "sub"), true, ErrMoveDestinationConflict},
		{"another client of the node's admin", "", entry(oursUUID, "c", "theirs"), false, ErrMoveDestinationConflict},
		{"another client of that name in capitals", "", entry(oursUUID, "C", "sub"), false, ErrMoveDestinationConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			held, err := pushTo(t, tc.by, "in-41001-tcp", 41001, tc.held)
			if err != nil {
				t.Fatal(err)
			}
			// SQLite gives the id of the last inbound out again, so that one is another.
			if _, err := pushTo(t, tc.by, "in-41003-tcp", 41003, entry(secondUUID, "neighbour", "neighbour")); err != nil {
				t.Fatal(err)
			}
			if !tc.attached {
				dropInbound(t, held.Id)
			}
			payload := &MoveStagePayload{Clients: []model.Client{moved}, Inbound: model.Inbound{
				Tag: "in-443-tcp", Port: 443, Protocol: model.VLESS, Settings: `{"decryption":"none","clients":[]}`,
				StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{}`,
			}}
			receipt := &model.InboundMoveParticipant{
				OperationID: uuid.NewString(), CoordinatorGUID: pushingMaster, Role: inboundmove.Destination, Resource: "tag:in-443-tcp",
				Epoch: 1, InboundID: 7, KeepDisabled: true,
			}
			if err := db.Create(receipt).Error; err != nil {
				t.Fatal(err)
			}
			asked := CheckInboundMoveParticipant(t.Context(), inboundmove.ParticipantRequest{
				CoordinatorGUID: pushingMaster, Role: inboundmove.Destination, Resource: receipt.Resource, KeepDisabled: true,
			}, payload, "")
			staged := stageMoveParticipantInbound(db, receipt, payload)
			// The check goes on to the core, which does not run in this test.
			if tc.want == nil && errors.Is(asked, ErrXrayNotRunning) {
				asked = nil
			}
			if !errors.Is(asked, tc.want) || !errors.Is(staged, tc.want) || (tc.want == nil) != (asked == nil && staged == nil) {
				t.Fatalf("check = %v, stage = %v, want %v", asked, staged, tc.want)
			}
			if tc.want != nil {
				return
			}
			got := storedClient(t, "c")
			if got.UUID != moved.ID || got.Password != moved.Password || got.SubID != moved.SubID || got.TotalGB != moved.TotalGB {
				t.Errorf("client is %+v, want it as the master sent it", got)
			}
			if got.ClientHostRuleIds != nil {
				t.Errorf("client is bound to host rules %v, which are ids of the master", got.ClientHostRuleIds)
			}
			var stats xray.ClientTraffic
			if err := db.Where("email = ?", "c").Take(&stats).Error; err != nil || stats.Total != moved.TotalGB {
				t.Errorf("the client is held to %d bytes (%v), want %d", stats.Total, err, moved.TotalGB)
			}
			// A move that is given up takes the staged inbound away again.
			home := held.Id
			if !tc.attached {
				home = receipt.LocalInboundID
			}
			if stats.InboundId != home {
				t.Errorf("its usage belongs to inbound %d, want %d", stats.InboundId, home)
			}
		})
	}
}
