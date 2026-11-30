package service

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func selectsClientCommentsSeparately(tx *gorm.DB) bool {
	return tx.Statement.Table == "clients" && slices.ContainsFunc(tx.Statement.Selects, func(selection string) bool {
		return strings.Contains(strings.ToLower(selection), "comment")
	})
}

func BenchmarkNodeSnapshotComments(b *testing.B) {
	for _, scenario := range []string{"unchanged", "changed"} {
		b.Run(scenario, func(b *testing.B) {
			const clientCount, attachmentCount, inboundCount = 7101, 115041, 30
			b.Setenv("XUI_DB_TYPE", "sqlite")
			dbtest.InitDB(b, filepath.Join(b.TempDir(), "x-ui.db"))
			db := database.GetDB()

			node := model.Node{Name: "bench", Address: "127.0.0.1", Port: 2096, ApiToken: "bench", Enable: true}
			if err := db.Create(&node).Error; err != nil {
				b.Fatal(err)
			}
			clients := makeScaleClients(clientCount)
			records := make([]*model.ClientRecord, len(clients))
			for i := range clients {
				records[i] = clients[i].ToRecord()
				records[i].Comment = "master comment"
			}
			if err := db.CreateInBatches(records, 200).Error; err != nil {
				b.Fatal(err)
			}

			snapshot := runtime.TrafficSnapshot{}
			offset := 0
			for i := range inboundCount {
				count := attachmentCount / inboundCount
				if i < attachmentCount%inboundCount {
					count++
				}
				members := make([]model.Client, count)
				links := make([]model.ClientInbound, count)
				for j := range count {
					index := (offset + j) % clientCount
					members[j], links[j].ClientId = clients[index], records[index].Id
				}
				offset += count
				reported := model.Inbound{
					Tag: fmt.Sprintf("bench-%d", i), Enable: true, Port: 20000 + i, Protocol: model.VLESS,
					Settings: clientsSettings(b, members),
				}
				inbound := reported
				inbound.NodeID, inbound.UserId = &node.Id, 1
				if err := db.Create(&inbound).Error; err != nil {
					b.Fatal(err)
				}
				for j := range links {
					links[j].InboundId = inbound.Id
				}
				if err := db.CreateInBatches(links, 200).Error; err != nil {
					b.Fatal(err)
				}
				snapshot.Inbounds = append(snapshot.Inbounds, &reported)
			}

			var commentSelects, commentRows int64
			if err := db.Callback().Query().After("gorm:query").Register("bench:comment_selects", func(tx *gorm.DB) {
				if selectsClientCommentsSeparately(tx) {
					commentSelects++
					commentRows += tx.RowsAffected
				}
			}); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if scenario == "changed" {
					snapshot.Inbounds[0].Remark = fmt.Sprintf("edited on node %d", i)
				}
				// An empty merge cache makes both cases exercise the full structural pass.
				if _, err := (&InboundService{}).setRemoteTrafficLocked(node.Id, &snapshot, false, false); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(commentSelects)/float64(b.N), "comment-selects/op")
			b.ReportMetric(float64(commentRows)/float64(b.N), "comment-rows/op")
		})
	}
}
