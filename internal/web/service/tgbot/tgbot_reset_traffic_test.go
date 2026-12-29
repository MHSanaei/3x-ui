package tgbot

import (
	"testing"

	"github.com/mymmrac/telego"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A reset from the bot zeroed only the panel's own counters: the node kept the old usage and switched
// the client off again, and a client cut off by its quota stayed off.
func TestBotResetReachesTheNodeAndRestoresTheClient(t *testing.T) {
	for _, data := range []string{"reset_traffic_c a@x", "reset_all_traffics_c"} {
		t.Run(data, func(t *testing.T) {
			mock, _ := captureReportServer(t)
			swapTestBot(t, mock.URL)
			defer mock.Close()
			tb := initReportDB(t)
			seedReportClients(t, "hosted", []string{"a@x"})
			db := database.GetDB()
			node := &model.Node{Name: "host", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "offline"}
			if err := db.Create(node).Error; err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{
				db.Model(&model.Inbound{}).Where("tag = ?", "tag-hosted").Updates(map[string]any{
					"node_id": node.Id, "settings": `{"clients":[{"email":"a@x","subId":"sub-a@x","totalGB":1,"enable":false}]}`,
				}).Error,
				db.Model(&xray.ClientTraffic{}).Where("email = ?", "a@x").Updates(map[string]any{"total": 1, "enable": false}).Error,
				db.Model(&model.ClientRecord{}).Where("email = ?", "a@x").Updates(map[string]any{"total_gb": 1, "enable": false}).Error,
			} {
				if err != nil {
					t.Fatal(err)
				}
			}

			tb.answerCallback(&telego.CallbackQuery{
				ID: "q1", From: telego.User{ID: 1}, Data: data, Message: &telego.Message{Chat: telego.Chat{ID: 1}},
			}, true)

			var owed []model.NodePendingReset
			if err := db.Find(&owed).Error; err != nil {
				t.Fatal(err)
			}
			if len(owed) != 1 || owed[0].NodeId != node.Id || owed[0].Email != "a@x" {
				t.Fatalf("resets owed by nodes = %+v, want the client's on node %d", owed, node.Id)
			}
			var record model.ClientRecord
			var traffic xray.ClientTraffic
			if err := db.Where("email = ?", "a@x").Take(&record).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Where("email = ?", "a@x").Take(&traffic).Error; err != nil {
				t.Fatal(err)
			}
			if !record.Enable || !traffic.Enable || traffic.Up+traffic.Down != 0 {
				t.Fatalf("client enable=%t, counters enable=%t used=%d; want it back on at 0", record.Enable, traffic.Enable, traffic.Up+traffic.Down)
			}
		})
	}
}
