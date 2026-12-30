package service

import (
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// A node cuts a client off on what the node counted, of which this panel may have seen only a part.
func TestRaisedQuotaBringsBackAClientItsNodeCutOff(t *testing.T) {
	const email, seenHere, onTheNode, quota = "c@node", 600, 1000, 1000
	seed := func(t *testing.T) {
		t.Helper()
		setupBulkDB(t)
		db := database.GetDB()
		node := &model.Node{Name: "n", Address: "127.0.0.1", Port: 2096, Enable: true, Status: "offline"}
		if err := db.Create(node).Error; err != nil {
			t.Fatal(err)
		}
		ib := seedLocalDisabledClient(t, &ClientService{}, 52901, "", email, quota, 0, seenHere, 0)
		if err := db.Model(ib).Update("node_id", node.Id).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.NodeClientTraffic{NodeId: node.Id, Email: email, Up: onTheNode}).Error; err != nil {
			t.Fatal(err)
		}
	}
	raise := map[string]func(t *testing.T, by int64){
		"in the client's form": func(t *testing.T, by int64) {
			rec := lookupClientRecord(t, email)
			updated := *rec.ToClient()
			updated.TotalGB = quota + by
			if _, err := (&ClientService{}).Update(&InboundService{}, rec.Id, updated, rec.LimitHwid); err != nil {
				t.Fatal(err)
			}
		},
		"for many clients": func(t *testing.T, by int64) {
			if _, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{email}, 0, by, "", nil, ""); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, raise := range raise {
		t.Run(name, func(t *testing.T) {
			seed(t)
			raise(t, 500)
			if !recordEnableOf(t, &ClientService{}, email) || !trafficOf(t, email).Enable {
				t.Fatal("the client stays off below its new quota")
			}
		})
		t.Run(name+", below what the node counted", func(t *testing.T) {
			seed(t)
			raise(t, -200)
			if recordEnableOf(t, &ClientService{}, email) || trafficOf(t, email).Enable {
				t.Fatal("the client is on although its node has counted more than its quota")
			}
		})
	}
	t.Run("the directory does not bring it back", func(t *testing.T) {
		seed(t)
		depleted, err := (&InboundService{}).DepletedClientEmails([]string{email})
		if err != nil {
			t.Fatal(err)
		}
		if _, off := depleted[email]; !off {
			t.Fatal("a client over its quota on its node counts as usable")
		}
	})
}
