package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Run with -benchtime=1x to measure the writer at both the large-peer and fleet
// sizes. The fixture and provisioning time are excluded from the measurement.
func BenchmarkFencedScheduledAccounting(b *testing.B) {
	db := initNodeSnapshotDB(b, filepath.Join(b.TempDir(), "scheduled-fleet.db"))
	type peer struct {
		node  model.Node
		snap  runtime.TrafficSnapshot
		fence NodeConfigFence
	}
	var peers []*peer
	for i, count := range []int{65500, 65500, 39000} {
		p := &peer{
			node: model.Node{
				Name: fmt.Sprintf("bench-%d", i), Guid: fmt.Sprintf("peer-%d", i), Enable: true,
				Status: "online", ConfigDirty: true, ConfigDirtyAt: 1, InboundsAdoptedAt: 1,
			},
			snap: runtime.TrafficSnapshot{StructuralRevision: "bench"},
		}
		if err := db.Create(&p.node).Error; err != nil {
			b.Fatal(err)
		}
		inbound := &model.Inbound{
			UserId: 1, NodeID: &p.node.Id, Tag: fmt.Sprintf("peer-in-%d", i),
			Port: 18500 + i, Protocol: model.VLESS, Enable: true,
		}
		clients := make([]model.Client, count)
		records := make([]model.ClientRecord, count)
		for j := range clients {
			email := fmt.Sprintf("peer-%d-client-%06d", i, j)
			id := fmt.Sprintf("11111111-1111-4111-8111-%012x", i*100000+j)
			clients[j] = model.Client{Email: email, ID: id, Enable: true}
			records[j] = model.ClientRecord{Email: email, UUID: id, Enable: true}
		}
		settings, err := json.Marshal(map[string][]model.Client{"clients": clients})
		if err != nil {
			b.Fatal(err)
		}
		inbound.Settings = string(settings)
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(inbound).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(records, 150).Error; err != nil {
				return err
			}
			links := make([]model.ClientInbound, count)
			stats := make([]xray.ClientTraffic, count)
			baselines := make([]model.NodeClientTraffic, count)
			for j, record := range records {
				links[j] = model.ClientInbound{InboundId: inbound.Id, ClientId: record.Id}
				stats[j] = xray.ClientTraffic{InboundId: inbound.Id, Email: record.Email, Enable: true}
				baselines[j] = model.NodeClientTraffic{NodeId: p.node.Id, Email: record.Email}
			}
			if err := tx.CreateInBatches(links, 250).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(baselines, 150).Error; err != nil {
				return err
			}
			if err := tx.CreateInBatches(stats, 150).Error; err != nil {
				return err
			}
			inbound.ClientStats = stats
			return nil
		})
		if err != nil {
			b.Fatal(err)
		}
		p.snap.Inbounds = []*model.Inbound{inbound}
		peers = append(peers, p)
	}

	svc := &InboundService{}
	for _, group := range []struct {
		name  string
		peers []*peer
	}{{"peer-65500", peers[:1]}, {"fleet-170000", peers}} {
		b.Run(group.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, p := range group.peers {
					for i := range p.snap.Inbounds[0].ClientStats {
						p.snap.Inbounds[0].ClientStats[i].Up++
					}
					stamp, err := p.fence.Capture(b.Context(), &p.node)
					if err != nil {
						b.Fatal(err)
					}
					move, err := ReadNodeMovePollStamp(b.Context(), p.node.Id)
					if err != nil {
						b.Fatal(err)
					}
					ctx, diag := snapshotdiag.New(b.Context())
					if _, err := svc.MergeScheduledNodeTraffic(ctx, &p.node, &p.snap, svc.BeginNodeOnlinePoll(p.node.Id),
						time.Now(), move, stamp, false, nil); err != nil {
						b.Fatal(err)
					}
					if diag.AccountingDeferred != 0 || diag.AccountingVerified != len(p.snap.Inbounds[0].ClientStats) {
						b.Fatalf("coverage: verified=%d deferred=%d", diag.AccountingVerified, diag.AccountingDeferred)
					}
				}
			}
		})
	}
}
