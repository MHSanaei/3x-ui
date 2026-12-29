package service

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// seedSlimProductionFixture creates normalized records, shared memberships and
// sibling-owned traffic, not merely embedded settings arrays.
func seedSlimProductionFixture(b *testing.B, db *gorm.DB) (int, string, string) {
	b.Helper()
	const unique, memberships, inbounds = 7100, 115000, 30
	clients := makeScaleClients(unique)
	records := make([]*model.ClientRecord, unique)
	owners := make([]int, unique)
	expiry := time.Now().AddDate(1, 0, 0).UnixMilli()
	for i := range clients {
		clients[i].Comment = fmt.Sprintf("fixture-plan-%04d", i%1000)
		clients[i].TotalGB = 100 << 30
		clients[i].ExpiryTime = expiry
		clients[i].Enable = i%17 != 0
		records[i] = clients[i].ToRecord()
	}
	var firstID int
	var firstSettings, changedSettings string
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.CreateInBatches(records, 250).Error; err != nil {
			return err
		}
		var nodes []model.Node
		for i := range 4 {
			nodes = append(nodes, model.Node{Name: fmt.Sprintf("fixture-node-%d", i), Address: "node.example.test", Port: 2053, Scheme: "https", Enable: true, Guid: fmt.Sprintf("fixture-guid-%d", i)})
		}
		if err := tx.Create(&nodes).Error; err != nil {
			return err
		}
		offset := 0
		for i := range inbounds {
			count := memberships / inbounds
			if i < memberships%inbounds {
				count++
			}
			subset := make([]model.Client, count)
			links := make([]model.ClientInbound, count)
			for j := range count {
				index := (offset + j) % unique
				subset[j] = clients[index]
				links[j].ClientId = records[index].Id
			}
			row := model.Inbound{UserId: 1, Port: 41000 + i, Tag: fmt.Sprintf("slim-prod-%d", i), Protocol: model.VLESS, Enable: true, Settings: clientsSettings(b, subset)}
			if i >= 14 {
				row.NodeID = &nodes[(i-14)%len(nodes)].Id
				row.OriginNodeGuid = nodes[(i-14)%len(nodes)].Guid
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
			for j := range links {
				index := (offset + j) % unique
				links[j].InboundId = row.Id
				if owners[index] == 0 {
					owners[index] = row.Id
				}
			}
			if err := tx.CreateInBatches(links, 1000).Error; err != nil {
				return err
			}
			if i == 0 {
				firstID, firstSettings = row.Id, row.Settings
				changedSettings = strings.Replace(firstSettings, "fixture-plan-0000", "changed-plan-0000", 1)
			}
			offset += count
		}
		traffic := make([]xray.ClientTraffic, unique)
		globals := make([]model.ClientGlobalTraffic, 0, unique/10)
		for i, client := range clients {
			traffic[i] = xray.ClientTraffic{InboundId: owners[i], Email: client.Email, Enable: client.Enable, Up: int64(i) * 1024, Down: int64(i) * 2048, Total: client.TotalGB, ExpiryTime: client.ExpiryTime}
			if i%10 == 0 {
				globals = append(globals, model.ClientGlobalTraffic{MasterGuid: "fixture-master", Email: client.Email, Up: int64(i) * 4096, Down: int64(i) * 8192, UpdatedAt: time.Now().UnixMilli()})
			}
		}
		if err := tx.CreateInBatches(traffic, 500).Error; err != nil {
			return err
		}
		return tx.CreateInBatches(globals, 500).Error
	})
	if err != nil {
		b.Fatal(err)
	}
	for _, item := range []struct {
		table string
		want  int64
	}{{"inbounds", inbounds}, {"clients", unique}, {"client_inbounds", memberships}, {"client_traffics", unique}} {
		var count int64
		if err := db.Table(item.table).Count(&count).Error; err != nil || count != item.want {
			b.Fatalf("%s: count=%d want=%d err=%v", item.table, count, item.want, err)
		}
	}
	var rawBytes int64
	if err := db.Raw("SELECT SUM(LENGTH(settings)) FROM inbounds WHERE user_id = 1").Scan(&rawBytes).Error; err != nil {
		b.Fatal(err)
	}
	if firstSettings == changedSettings {
		b.Fatal("churn fixture did not change settings")
	}
	if err := db.Exec("ANALYZE").Error; err != nil {
		b.Fatal(err)
	}
	b.Logf("fixture: %d inbounds, %d clients, %d memberships, %d traffic rows, %d raw settings bytes", inbounds, unique, memberships, unique, rawBytes)
	return firstID, firstSettings, changedSettings
}

// BenchmarkSlimInboundListProduction measures the service and JSON encoding,
// including cold reads and a single concurrent structural write per churn sample.
func BenchmarkSlimInboundListProduction(b *testing.B) {
	cleanup, err := testpg.IsolatePackage("slim_production")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(cleanup)
	setupScaleDB(b)
	db := database.GetDB()
	id, original, changed := seedSlimProductionFixture(b, db)
	svc := new(InboundService)
	baseline := func() ([]*model.Inbound, error) {
		var rows []*model.Inbound
		if err := db.Where("user_id = ?", 1).Order("id ASC").Find(&rows).Error; err != nil {
			return nil, err
		}
		if err := attachClientStats(db, rows); err != nil {
			return nil, err
		}
		svc.annotateFallbackParents(db, rows)
		if err := nameInboundServers(db, svc.panelGuid(), rows...); err != nil {
			return nil, err
		}
		svc.backfillClientStats(db, rows)
		svc.overlayInboundsClientStats(db, rows)
		for _, row := range rows {
			row.Settings = slimSettingsClients(row.Settings)
		}
		return rows, nil
	}
	projected := func() ([]*model.Inbound, error) { return svc.GetInboundsSlim(1) }
	read := func(fn func() ([]*model.Inbound, error)) []byte {
		rows, err := fn()
		if err != nil {
			b.Fatal(err)
		}
		payload, err := json.Marshal(rows)
		if err != nil {
			b.Fatal(err)
		}
		return payload
	}
	if sha256.Sum256(read(baseline)) != sha256.Sum256(read(projected)) {
		b.Fatal("production fixture full/slim response mismatch")
	}
	var sqlStart time.Time
	var sqlElapsed time.Duration
	var settingsBytes, queries int64
	const before, after = "bench:slim-production-start", "bench:slim-production-end"
	callbacks := db.Callback().Query()
	if err := callbacks.Before("gorm:query").Register(before, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			sqlStart = time.Now()
		}
	}); err != nil {
		b.Fatal(err)
	}
	if err := callbacks.After("gorm:query").Register(after, func(tx *gorm.DB) {
		if tx.Statement.Table != "inbounds" {
			return
		}
		sqlElapsed += time.Since(sqlStart)
		queries++
		if rows, ok := tx.Statement.Dest.(*[]*model.Inbound); ok {
			for _, row := range *rows {
				settingsBytes += int64(len(row.Settings))
			}
		}
	}); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = callbacks.Remove(before); _ = callbacks.Remove(after) })
	clear := func() {
		c := &slimSettingsCache
		c.Lock()
		defer c.Unlock()
		for key, element := range c.entries {
			if key.db == db {
				c.bytes -= len(element.Value.(slimSettingsEntry).settings)
				c.recency.Remove(element)
				delete(c.entries, key)
			}
		}
	}
	for _, mode := range []string{"warm", "cold", "churn"} {
		for _, variant := range []struct {
			name string
			fn   func() ([]*model.Inbound, error)
		}{{"main", baseline}, {"pr", projected}} {
			b.Run(mode+"/"+variant.name, func(b *testing.B) {
				if err := db.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", original).Error; err != nil {
					b.Fatal(err)
				}
				clear()
				read(variant.fn)
				var samples []time.Duration
				var responseBytes int
				sqlElapsed, settingsBytes, queries = 0, 0, 0
				b.ReportAllocs()
				for b.Loop() {
					if mode == "cold" {
						b.StopTimer()
						clear()
						b.StartTimer()
					}
					var done chan error
					if mode == "churn" {
						next := changed
						if len(samples)%2 == 1 {
							next = original
						}
						done = make(chan error, 1)
						go func() {
							done <- db.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", next).Error
						}()
					}
					start := time.Now()
					rows, err := variant.fn()
					if err != nil {
						b.Fatal(err)
					}
					payload, err := json.Marshal(rows)
					if err != nil {
						b.Fatal(err)
					}
					responseBytes = len(payload)
					samples = append(samples, time.Since(start))
					if done != nil {
						if err := <-done; err != nil {
							b.Fatal(err)
						}
					}
				}
				slices.Sort(samples)
				b.ReportMetric(float64(samples[(len(samples)-1)/2].Microseconds())/1000, "p50-ms")
				b.ReportMetric(float64(samples[(len(samples)*95+99)/100-1].Microseconds())/1000, "p95-ms")
				b.ReportMetric(float64(sqlElapsed.Microseconds())/float64(b.N)/1000, "inbound-sql-ms/op")
				b.ReportMetric(float64(settingsBytes)/float64(b.N), "settings-SQL-B/op")
				b.ReportMetric(float64(queries)/float64(b.N), "inbound-queries/op")
				b.ReportMetric(float64(responseBytes), "response-B/op")
			})
		}
	}
}
