package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// Run only against an isolated scale database. The first of four scopes
// contains 46,000 edges; the four scopes share 7,101 unique clients.
func BenchmarkMasterSnapshotMembershipReads(b *testing.B) {
	setupScaleDB(b)
	db := database.GetDB()
	seedMembershipBenchmark(b, db)

	snap := &runtime.TrafficSnapshot{StructuralRevision: "remote-1"}
	node := &model.Node{Id: 1, Guid: "node-1"}
	links, err := fullMasterSnapshotMemberships(db, node.Id)
	if err != nil {
		b.Fatal(err)
	}
	versions, err := masterSnapshotClientVersions(db, node.Id)
	if err != nil {
		b.Fatal(err)
	}
	linkJSON, err := json.Marshal(links)
	if err != nil {
		b.Fatal(err)
	}
	clientJSON, err := json.Marshal(versions)
	if err != nil {
		b.Fatal(err)
	}

	b.Run("full-edges", func(b *testing.B) {
		for b.Loop() {
			if err := readNodeSnapshot(db, func(tx *gorm.DB) error {
				var inbounds []snapshotInboundVersion
				if err := tx.Table("inbounds").Select("id, snapshot_revision, up, down").
					Where("node_id = ?", node.Id).Order("id").Scan(&inbounds).Error; err != nil {
					return err
				}
				edges, err := fullMasterSnapshotMemberships(tx, node.Id)
				if err != nil {
					return err
				}
				digest := sha256.New()
				return json.NewEncoder(digest).Encode([]any{snap.StructuralRevision, node.Guid, inbounds, edges})
			}); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(links)+8), "rows/op")
		b.ReportMetric(float64(len(linkJSON)), "membership-json-B/op")
	})
	b.Run("tokens-and-distinct-clients", func(b *testing.B) {
		for b.Loop() {
			if err := readNodeSnapshot(db, func(tx *gorm.DB) error {
				_, _, _, err := masterSnapshotRevision(tx, node.Id, snap, node, node.Guid)
				return err
			}); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(len(versions)+8), "rows/op")
		b.ReportMetric(float64(len(clientJSON)+8*35), "membership-json-B/op")
	})
	b.Run("disjoint-outside-fleet", func(b *testing.B) {
		targetCount := seedDisjointMembershipBenchmark(b, db)
		check, err := masterSnapshotClientVersions(db, 1)
		if err != nil {
			b.Fatal(err)
		}
		if len(check) != targetCount {
			b.Fatalf("disjoint client count = %d, want %d", len(check), targetCount)
		}
		for _, row := range check {
			if row.Elsewhere {
				b.Fatalf("disjoint client %d unexpectedly marked elsewhere", row.ClientID)
			}
		}
		for b.Loop() {
			if err := readNodeSnapshot(db, func(tx *gorm.DB) error {
				got, err := masterSnapshotClientVersions(tx, 1)
				if err != nil {
					return err
				}
				if len(got) != targetCount {
					return fmt.Errorf("disjoint client count = %d, want %d", len(got), targetCount)
				}
				return nil
			}); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(targetCount), "rows/op")
	})
}

func seedMembershipBenchmark(t testing.TB, db *gorm.DB) []model.ClientInbound {
	t.Helper()
	resetScaleTables(t, db, "inbounds", "clients", "client_inbounds")
	const clientsCount = 7101
	clients := make([]model.ClientRecord, clientsCount)
	for i := range clients {
		clients[i] = model.ClientRecord{Email: fmt.Sprintf("member-%d@example.test", i), SubID: fmt.Sprintf("s-%d", i)}
	}
	if err := db.CreateInBatches(&clients, 150).Error; err != nil {
		t.Fatal(err)
	}
	var target []model.ClientInbound
	for index, edges := range []int{46000, 26000, 22000, 21041} {
		nodeID := index + 1
		inboundCount := []int{8, 8, 7, 7}[index]
		for i := range inboundCount {
			ib := model.Inbound{Tag: fmt.Sprintf("scope-%d-%d", nodeID, i), NodeID: &nodeID}
			if err := db.Create(&ib).Error; err != nil {
				t.Fatal(err)
			}
			count := edges / inboundCount
			if i < edges%inboundCount {
				count++
			}
			links := make([]model.ClientInbound, count)
			for j := range links {
				client := clients[(i*1100+j+nodeID*137)%clientsCount]
				links[j] = model.ClientInbound{ClientId: client.Id, InboundId: ib.Id, CreatedAt: 1}
			}
			if nodeID == 1 {
				target = append(target, links...)
			}
			if err := db.CreateInBatches(&links, 200).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	return target
}

func seedDisjointMembershipBenchmark(t testing.TB, db *gorm.DB) int {
	t.Helper()
	resetScaleTables(t, db, "inbounds", "clients", "client_inbounds")
	const targetClients, outsideClients = 10000, 10000
	const targetInbounds, outsideInbounds = 10, 1500
	clients := make([]model.ClientRecord, targetClients+outsideClients)
	for i := range clients {
		clients[i] = model.ClientRecord{Email: fmt.Sprintf("disjoint-%d@example.test", i), SubID: fmt.Sprintf("d-%d", i)}
	}
	if err := db.CreateInBatches(&clients, 200).Error; err != nil {
		t.Fatal(err)
	}
	inbounds := make([]model.Inbound, 0, targetInbounds+outsideInbounds)
	nodeOne := 1
	for i := range targetInbounds {
		inbounds = append(inbounds, model.Inbound{Tag: fmt.Sprintf("disjoint-n1-%d", i), NodeID: &nodeOne})
	}
	for i := range outsideInbounds {
		var owner *int
		if i >= 300 {
			n := 2 + (i % 50)
			owner = &n
		}
		inbounds = append(inbounds, model.Inbound{Tag: fmt.Sprintf("disjoint-out-%d", i), NodeID: owner})
	}
	if err := db.CreateInBatches(&inbounds, 200).Error; err != nil {
		t.Fatal(err)
	}
	links := make([]model.ClientInbound, 0, targetClients+outsideClients)
	for i := range targetClients {
		links = append(links, model.ClientInbound{ClientId: clients[i].Id, InboundId: inbounds[i%targetInbounds].Id, CreatedAt: 1})
	}
	for i := range outsideClients {
		links = append(links, model.ClientInbound{ClientId: clients[targetClients+i].Id, InboundId: inbounds[targetInbounds+(i%outsideInbounds)].Id, CreatedAt: 1})
	}
	if err := db.CreateInBatches(&links, 200).Error; err != nil {
		t.Fatal(err)
	}
	return targetClients
}
