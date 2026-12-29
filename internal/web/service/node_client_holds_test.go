package service

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A client runs on a node while every panel there allows it. A panel that knows nothing of the reason would
// otherwise switch it on again and again, and each cut-off restarts the node's core.
func TestNodeKeepsOffWhatAnotherPanelOrItsOwnLimitsCutOff(t *testing.T) {
	const quota = 1000
	past, future := time.Now().Add(-time.Minute).UnixMilli(), time.Now().Add(time.Hour).UnixMilli()
	for _, route := range []string{"inbound", "client"} {
		t.Run(route, func(t *testing.T) {
			type node struct {
				t    *testing.T
				db   *gorm.DB
				id   int
				step int64
			}
			start := func(t *testing.T) *node {
				t.Helper()
				setupConflictDB(t)
				return &node{t: t, db: database.GetDB()}
			}
			client := func(n *node, on bool, total, expiry int64) model.Client {
				n.step++
				return model.Client{ID: oursUUID, Email: "a", SubID: "s-a", Enable: on, TotalGB: total, ExpiryTime: expiry, UpdatedAt: n.step}
			}
			push := func(n *node, master string, c model.Client) {
				n.t.Helper()
				body, err := json.Marshal(c)
				if err != nil {
					n.t.Fatal(err)
				}
				svc := &InboundService{FromNodeSync: true, MasterGuid: master}
				ib := identityInbound("in-443-tcp", 443, "a", oursUUID, 0)
				ib.Id, ib.Settings = n.id, fmt.Sprintf(`{"clients":[%s],"decryption":"none"}`, body)
				switch {
				case n.id == 0:
					var made *model.Inbound
					if made, _, err = svc.AddInbound(&ib); err == nil {
						n.id = made.Id
					}
				case route == "inbound":
					_, _, err = svc.UpdateInbound(&ib)
				default:
					_, err = (&ClientService{FromNodeSync: true, MasterGuid: master}).UpdateByEmailJSON(svc, "a", body, n.id)
				}
				if err != nil {
					n.t.Fatal(err)
				}
			}
			want := func(n *node, on bool, when string) {
				n.t.Helper()
				var row model.Inbound
				var stats xray.ClientTraffic
				var record model.ClientRecord
				if err := n.db.Take(&row, n.id).Error; err != nil {
					n.t.Fatal(err)
				}
				entries, err := ParseInboundSettingsClients(row.Settings)
				if err != nil || len(entries) != 1 {
					n.t.Fatalf("%s: entries %v, err %v", when, entries, err)
				}
				if err := n.db.Take(&stats, "email = ?", "a").Error; err != nil {
					n.t.Fatal(err)
				}
				if err := n.db.Take(&record, "email = ?", "a").Error; err != nil {
					n.t.Fatal(err)
				}
				if entries[0].Enable != on || stats.Enable != on || record.Enable != on {
					n.t.Fatalf("%s: on in the inbound %v, for the counter %v, as a client %v; want %v", when, entries[0].Enable, stats.Enable, record.Enable, on)
				}
			}
			cutOff := func(n *node) {
				n.t.Helper()
				if err := n.db.Transaction(func(tx *gorm.DB) error {
					_, _, _, err := (&InboundService{}).disableInvalidClients(tx, &trafficMutationBatch{})
					return err
				}); err != nil {
					n.t.Fatal(err)
				}
				want(n, false, "after the cut-off")
			}

			t.Run("quota by the count of another panel", func(t *testing.T) {
				n := start(t)
				push(n, "m1", client(n, true, quota, 0))
				if err := (&InboundService{}).AcceptGlobalTraffic("m2", []*xray.ClientTraffic{{Email: "a", Up: 2 * quota}}); err != nil {
					t.Fatal(err)
				}
				cutOff(n)
				push(n, "m1", client(n, true, quota, 0))
				want(n, false, "pushed on within the same quota")
				push(n, "m1", client(n, true, 5*quota, 0))
				want(n, true, "pushed on with a quota that covers it")
			})
			t.Run("deadline by the clock of the node", func(t *testing.T) {
				n := start(t)
				push(n, "m1", client(n, true, 0, past))
				cutOff(n)
				push(n, "m1", client(n, true, 0, past))
				want(n, false, "pushed on with the same deadline")
				push(n, "m1", client(n, true, 0, future))
				want(n, true, "pushed on with a later deadline")
			})
			t.Run("switched off by another panel", func(t *testing.T) {
				n := start(t)
				push(n, "m1", client(n, true, quota, 0))
				push(n, "m2", client(n, false, quota, 0))
				want(n, false, "switched off by the second panel")
				push(n, "m1", client(n, true, quota, 0))
				want(n, false, "pushed on by the first")
				push(n, "m2", client(n, true, quota, 0))
				want(n, true, "switched on by the second again")
			})
			t.Run("cut off here since the other panel allowed it again", func(t *testing.T) {
				n := start(t)
				push(n, "m1", client(n, true, quota, 0))
				push(n, "m2", client(n, false, quota, 0))
				if err := n.db.Model(&xray.ClientTraffic{}).Where("email = ?", "a").Updates(map[string]any{"enable": true, "up": 2 * quota}).Error; err != nil {
					t.Fatal(err)
				}
				cutOff(n)
				push(n, "m1", client(n, true, 5*quota, 0))
				want(n, true, "pushed on with a quota that covers it")
			})
		})
	}
}
