package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	pushingMaster = "9a7f0c52-6f0e-4d39-9a55-0d3f3a1f4b10"
	otherMaster   = "2e4c1f7a-5a0b-4a0e-8d5a-64a0c0d9e911"
)

// pushTo adds an inbound with the client as a panel does here: a master, or the admin for an empty guid.
func pushTo(t *testing.T, master, tag string, port int, client string) (*model.Inbound, error) {
	t.Helper()
	svc := &InboundService{FromNodeSync: master != "", MasterGuid: master}
	added, _, err := svc.AddInbound(&model.Inbound{
		UserId: 1, Tag: tag, Port: port, Protocol: model.VLESS, StreamSettings: `{"network":"tcp","security":"none"}`, Sniffing: `{}`,
		Settings: `{"decryption":"none","clients":[` + client + `]}`,
	})
	return added, err
}

func dropInbound(t *testing.T, id int) {
	t.Helper()
	if _, err := (&InboundService{FromNodeSync: true, MasterGuid: pushingMaster}).DelInbound(id); err != nil {
		t.Fatal(err)
	}
}

func storedClient(t *testing.T, email string) model.ClientRecord {
	t.Helper()
	var record model.ClientRecord
	if err := database.GetDB().Where("email = ?", email).Take(&record).Error; err != nil {
		t.Fatal(err)
	}
	return record
}

// A client outlives its last inbound on a node. The master that put it there may bring it back changed; for
// anyone else the same name with another subscription is another client.
func TestMasterBringsItsClientBackChanged(t *testing.T) {
	const (
		before = `{"id":"` + oursUUID + `","email":"c","subId":"old","enable":true,"group":"vip","reverse":{"tag":"home"}}`
		after  = `{"id":"` + heldUUID + `","email":"c","subId":"new","enable":true}`
	)
	for _, tc := range []struct {
		name, first, second string
		taken               bool
	}{
		{"its own", pushingMaster, pushingMaster, true},
		{"one of another master", otherMaster, pushingMaster, false},
		{"one of the node's admin", "", pushingMaster, false},
		{"the node's admin takes one of a master", pushingMaster, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			first, err := pushTo(t, tc.first, "in-41001-tcp", 41001, before)
			if err != nil {
				t.Fatal(err)
			}
			dropInbound(t, first.Id)
			_, err = pushTo(t, tc.second, "in-41002-tcp", 41002, after)
			if !tc.taken {
				if err == nil || !strings.Contains(err.Error(), "Duplicate email") {
					t.Fatalf("answer = %v, want a duplicate email", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := storedClient(t, "c"); got.SubID != "new" || got.UUID != heldUUID || got.Group != "" || got.Reverse != "" {
				t.Errorf("client is %q %q, group %q, reverse %q; want what the master sent", got.SubID, got.UUID, got.Group, got.Reverse)
			}
		})
	}
}
