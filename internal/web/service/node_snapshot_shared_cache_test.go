package service

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func sharedSnapshotFixture(t *testing.T) (*gorm.DB, *InboundService, *runtime.TrafficSnapshot, int, int) {
	t.Helper()
	db, _, snap, centralID := cachedAliasFixture(t)
	outsideID := attachSnapshotClientOutsideNode(t, db)
	return db, &InboundService{}, snap, centralID, outsideID
}

func attachSnapshotClientOutsideNode(t *testing.T, db *gorm.DB) int {
	t.Helper()
	outside := model.Inbound{UserId: 1, Tag: "outside-node", Enable: true, Port: 9443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(&outside).Error; err != nil {
		t.Fatal(err)
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: outside.Id}).Error; err != nil {
		t.Fatal(err)
	}
	return outside.Id
}

func convergeSharedSnapshot(t *testing.T, svc *InboundService, snap *runtime.TrafficSnapshot) {
	t.Helper()
	for range 4 {
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if svc.snapshotMerges[1] == nil {
		t.Fatal("unchanged shared client never became cacheable")
	}
}

func catalogWasRead(log *snapshotReadLog) bool {
	for _, query := range log.statements {
		query = strings.ToLower(query)
		for _, table := range []string{"clients", "inbounds"} {
			if strings.Contains(query, "select * from `"+table+"`") || strings.Contains(query, "select * from \""+table+"\"") {
				return true
			}
		}
	}
	return false
}

func TestNodeSnapshotSharedCachePreservesTraffic(t *testing.T) {
	db, svc, snap, _, _ := sharedSnapshotFixture(t)
	convergeSharedSnapshot(t, svc, snap)
	log := &snapshotReadLog{Interface: logger.Discard}
	old := db.Logger
	db.Logger = log
	t.Cleanup(func() { db.Logger = old })
	for _, up := range []int64{100, 150, 150, 5, 15} {
		snap.Inbounds[0].Up, snap.Inbounds[0].Down = up, up*2
		snap.Inbounds[0].ClientStats[0].Up, snap.Inbounds[0].ClientStats[0].Down = up, up*2
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 160, 320, "cached shared client including counter reset")
	if catalogWasRead(log) {
		t.Fatal("unchanged shared snapshot rebuilt the client catalog")
	}
}

func TestNodeSnapshotCacheInvalidatesOnOutsideMembershipChange(t *testing.T) {
	for _, change := range []string{"attach", "detach", "remote attach", "remote detach", "rollback"} {
		t.Run(change, func(t *testing.T) {
			var db *gorm.DB
			var svc *InboundService
			var snap *runtime.TrafficSnapshot
			var outsideID int
			if strings.Contains(change, "attach") || change == "rollback" {
				db, svc, snap, _ = cachedAliasFixture(t)
			} else {
				db, svc, snap, _, outsideID = sharedSnapshotFixture(t)
				if strings.HasPrefix(change, "remote") {
					seedNodeRow(t, db, &model.Node{Id: 2, Guid: "sibling-node", Enable: true})
					if err := db.Model(&model.Inbound{}).Where("id = ?", outsideID).Update("node_id", 2).Error; err != nil {
						t.Fatal(err)
					}
				}
				convergeSharedSnapshot(t, svc, snap)
			}
			if strings.Contains(change, "attach") || change == "rollback" {
				outsideID = attachSnapshotClientOutsideNode(t, db)
				if change == "rollback" {
					if err := db.Where("inbound_id = ?", outsideID).Delete(&model.ClientInbound{}).Error; err != nil {
						t.Fatal(err)
					}
					var rec model.ClientRecord
					if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
						t.Fatal(err)
					}
					sentinel := errors.New("rollback outside attachment")
					err := db.Transaction(func(tx *gorm.DB) error {
						if err := tx.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: outsideID}).Error; err != nil {
							return err
						}
						return sentinel
					})
					if !errors.Is(err, sentinel) {
						t.Fatal(err)
					}
				}
			} else if err := db.Where("inbound_id = ?", outsideID).Delete(&model.ClientInbound{}).Error; err != nil {
				t.Fatal(err)
			}
			if change == "remote attach" {
				seedNodeRow(t, db, &model.Node{Id: 2, Guid: "sibling-node", Enable: true})
				if err := db.Model(&model.Inbound{}).Where("id = ?", outsideID).Update("node_id", 2).Error; err != nil {
					t.Fatal(err)
				}
			}
			log := &snapshotReadLog{Interface: logger.Discard}
			old := db.Logger
			db.Logger = log
			t.Cleanup(func() { db.Logger = old })
			if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatal(err)
			}
			if change == "rollback" {
				if catalogWasRead(log) {
					t.Fatal("rolled-back attachment invalidated unchanged ownership")
				}
			} else if !catalogWasRead(log) {
				t.Fatal("outside membership changed without rechecking node ownership")
			}
		})
	}
}

func sharedHomedSnapshotFixture(t *testing.T, remote bool) (*gorm.DB, *InboundService, *runtime.TrafficSnapshot, int) {
	t.Helper()
	db, svc, snap, _, home := sharedSnapshotFixture(t)
	if remote {
		seedNodeRow(t, db, &model.Node{Id: 2, Guid: "sibling-node", Enable: true})
		if err := db.Model(&model.Inbound{}).Where("id = ?", home).Update("node_id", 2).Error; err != nil {
			t.Fatal(err)
		}
	}
	client := model.Client{Email: "alias-client", ID: "11111111-1111-4111-8111-111111111111", SubID: "master-sub", Enable: true, TotalGB: 1000}
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", client.Email).Updates(map[string]any{"uuid": client.ID, "sub_id": client.SubID, "limit_hwid": 3}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", client.Email).Update("inbound_id", home).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientHwid{SubID: client.SubID, HwidHash: "blocked-device", Blocked: true}).Error; err != nil {
		t.Fatal(err)
	}
	snap.Inbounds[0].Settings = clientsSettings(t, []model.Client{client})
	convergeSharedSnapshot(t, svc, snap)
	return db, svc, snap, home
}

func assertSharedSnapshotIdentity(t *testing.T, db *gorm.DB) {
	t.Helper()
	var rec model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.UUID != "11111111-1111-4111-8111-111111111111" || rec.SubID != "master-sub" || rec.LimitHwid != 3 || rec.TotalGB != 1000 {
		t.Fatalf("shared identity or master quota changed: %+v", rec)
	}
	var ban model.ClientHwid
	if err := db.Where("sub_id = ? AND hwid_hash = ?", "master-sub", "blocked-device").First(&ban).Error; err != nil || !ban.Blocked {
		t.Fatalf("shared HWID ban lost: %+v %v", ban, err)
	}
}

func TestNodeSnapshotSharedCacheRevalidatesLifecycleWrites(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local home", true: "remote home"}[remote], func(t *testing.T) {
			db, svc, snap, home := sharedHomedSnapshotFixture(t, remote)
			// An untrusted node may reuse its revision while returning different credentials.
			snap.Inbounds[0].Settings = `{"clients":[{"email":"alias-client","id":"33333333-3333-4333-8333-333333333333","subId":"node-sub","limitHwid":0,"totalGB":1000,"enable":true}]}`
			snap.Inbounds[0].ClientStats[0].Up = 1200
			snap.Inbounds[0].ClientStats[0].Enable = false
			log := &snapshotReadLog{Interface: logger.Discard}
			old := db.Logger
			db.Logger = log
			_, err := svc.SetRemoteTraffic(1, snap, false, false)
			db.Logger = old
			if err != nil {
				t.Fatal(err)
			}
			for _, query := range log.statements {
				// Switching the client off reads its inbounds by id; only an uncached merge reads the node's.
				if strings.Contains(query, "SELECT * FROM `inbounds` WHERE node_id") || strings.Contains(query, "SELECT * FROM \"inbounds\" WHERE node_id") {
					t.Fatal("fixture did not exercise lifecycle writes from a selected cache")
				}
			}
			assertSharedSnapshotIdentity(t, db)
			if got := readTraffic(t, db, "alias-client"); got.Enable || got.Up != 1200 || got.InboundId != home {
				t.Fatalf("shared quota transition lost accounting or its home: %+v", got)
			}
		})
	}
}

func TestNodeSnapshotSharedCacheLifecycle(t *testing.T) {
	deadline := time.Now().Add(24 * time.Hour).UnixMilli()
	for _, remote := range []bool{false, true} {
		for _, transition := range []string{"quota", "expiry disable", "activation", "renewal", "stale disable"} {
			t.Run(map[bool]string{false: "local", true: "remote"}[remote]+"/"+transition, func(t *testing.T) {
				db, svc, snap, home := sharedHomedSnapshotFixture(t, remote)
				cs := &snap.Inbounds[0].ClientStats[0]
				initialExpiry := deadline
				switch transition {
				case "activation":
					initialExpiry = -86400000
				case "expiry disable":
					initialExpiry = deadline - 2*86400000
				}
				if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", cs.Email).Updates(map[string]any{"expiry_time": initialExpiry, "reset": 30}).Error; err != nil {
					t.Fatal(err)
				}
				cs.ExpiryTime, cs.Reset = initialExpiry, 30
				cs.Up = 100
				var initial model.ClientRecord
				if err := db.Where("email = ?", cs.Email).First(&initial).Error; err != nil {
					t.Fatal(err)
				}
				configured := initial.ToClient()
				configured.ExpiryTime = initialExpiry
				snap.Inbounds[0].Settings = clientsSettings(t, []model.Client{*configured})
				snap.StructuralRevision = "initial-shared-lifecycle"
				convergeSharedSnapshot(t, svc, snap)
				wantUp, wantEnabled, wantExpiry := int64(100), true, initialExpiry
				switch transition {
				case "quota":
					cs.Up, cs.Enable = 1200, false
					wantUp, wantEnabled = 1200, false
				case "expiry disable":
					cs.Enable, wantEnabled = false, false
				case "activation":
					cs.Up, cs.ExpiryTime = 125, deadline
					wantUp, wantExpiry = 125, deadline
				case "renewal":
					cs.Up, cs.ResetCount, cs.ExpiryTime = 5, 1, deadline+86400000
					var rec model.ClientRecord
					if err := db.Where("email = ?", cs.Email).First(&rec).Error; err != nil {
						t.Fatal(err)
					}
					c := rec.ToClient()
					c.ExpiryTime = cs.ExpiryTime
					snap.Inbounds[0].Settings = clientsSettings(t, []model.Client{*c})
					snap.StructuralRevision = "renewed-shared-catalog"
					wantUp, wantExpiry = 5, cs.ExpiryTime
				case "stale disable":
					cs.Enable, cs.ExpiryTime = false, deadline-86400000
				}
				for range 3 {
					if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
						t.Fatal(err)
					}
				}
				got := readTraffic(t, db, cs.Email)
				if got.Up != wantUp || got.Down != 0 || got.Enable != wantEnabled || got.ExpiryTime != wantExpiry || got.InboundId != home {
					t.Fatalf("%s lifecycle/accounting = %+v, want up=%d enabled=%v expiry=%d home=%d", transition, got, wantUp, wantEnabled, wantExpiry, home)
				}
				assertSharedSnapshotIdentity(t, db)
			})
		}
	}
}

func TestNodeSnapshotSharedCacheTracksOutsideLifecycle(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local home", true: "remote home"}[remote], func(t *testing.T) {
			db, svc, snap, home := sharedHomedSnapshotFixture(t, remote)
			deadline := time.Now().Add(24 * time.Hour).UnixMilli()
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", "alias-client").Updates(map[string]any{"enable": false, "expiry_time": deadline}).Error; err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
					t.Fatal(err)
				}
			}
			var rec model.ClientRecord
			if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
				t.Fatal(err)
			}
			if rec.Enable || rec.ExpiryTime != deadline {
				t.Fatalf("cached merge missed the outside traffic lifecycle: enabled=%v expiry=%d, want false/%d", rec.Enable, rec.ExpiryTime, deadline)
			}
			if got := readTraffic(t, db, "alias-client"); got.Enable || got.ExpiryTime != deadline || got.Up != 0 || got.Down != 0 || got.InboundId != home {
				t.Fatalf("outside traffic lifecycle or accounting changed: %+v", got)
			}
			assertSharedSnapshotIdentity(t, db)
		})
	}
}

func TestNodeSnapshotSharedCacheOwedResetAndFrozenPolls(t *testing.T) {
	for _, frozen := range []string{"reset owed", "dirty", "just pushed"} {
		t.Run(frozen, func(t *testing.T) {
			db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
			cs := &snap.Inbounds[0].ClientStats[0]
			cs.Up = 100
			convergeSharedSnapshot(t, svc, snap)
			if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", cs.Email).Update("up", 0).Error; err != nil {
				t.Fatal(err)
			}
			if frozen == "reset owed" {
				if err := db.Create(&model.NodePendingReset{NodeId: 1, Email: cs.Email, QueuedAt: 1}).Error; err != nil {
					t.Fatal(err)
				}
			}
			cs.Up, cs.Enable, cs.Total = 150, false, 10
			for range 2 {
				if _, err := svc.SetRemoteTraffic(1, snap, frozen == "dirty", frozen == "just pushed"); err != nil {
					t.Fatal(err)
				}
			}
			if got := readTraffic(t, db, cs.Email); !got.Enable || got.Total != 1000 || got.Up != 50 || got.InboundId != home {
				t.Fatalf("%s changed lifecycle or replayed usage: %+v", frozen, got)
			}
			assertSharedSnapshotIdentity(t, db)
			if frozen != "reset owed" && svc.snapshotMerges[1] != nil {
				t.Fatal("frozen catalog became cacheable")
			}
			if err := db.Where("node_id = ? AND email = ?", 1, cs.Email).Delete(&model.NodePendingReset{}).Error; err != nil {
				t.Fatal(err)
			}
			cs.Enable, cs.Total = true, 1000
			for _, up := range []int64{5, 15, 15} {
				cs.Up = up
				if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
					t.Fatal(err)
				}
			}
			if got := readTraffic(t, db, cs.Email); !got.Enable || got.Up != 60 || got.Down != 0 || got.Total != 1000 || got.InboundId != home {
				t.Fatalf("unfrozen/reset acknowledgement double-counted or lost usage: %+v", got)
			}
		})
	}
}

func TestNodeSnapshotSharedCacheConcurrentSiblingEdit(t *testing.T) {
	db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
	if db.Name() != database.DialectPostgres {
		t.Skip("requires competing PostgreSQL sessions")
	}
	other := db.Session(&gorm.Session{Logger: logger.Discard})
	const editedID = "22222222-2222-4222-8222-222222222222"
	var editErr error
	var injected bool
	inject := sync.OnceFunc(func() {
		injected = true
		editErr = other.Model(&model.ClientRecord{}).Where("email = ?", "alias-client").Updates(map[string]any{"uuid": editedID, "comment": "sibling edit"}).Error
	})
	oldLog := db.Logger
	db.Logger = membershipConflictLog{Interface: logger.Discard, beforeMerge: inject}
	snap.Inbounds[0].ClientStats[0].Up, snap.Inbounds[0].ClientStats[0].Enable = 1200, false
	_, err := svc.SetRemoteTraffic(1, snap, false, false)
	db.Logger = oldLog
	if !injected || editErr != nil || !errors.Is(err, ErrStaleNodeAccountingSnapshot) {
		t.Fatalf("expected independent sibling edit to commit and stale retry to roll back: injected=%v edit=%v merge=%v", injected, editErr, err)
	}
	if svc.snapshotMerges[1] != nil {
		t.Fatal("stale retry retained a stale sibling identity")
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 0, 0, "stale retry rolled back usage")
	var baseline model.NodeClientTraffic
	if err := db.Where("node_id = ? AND email = ?", 1, "alias-client").First(&baseline).Error; err != nil || baseline.Up != 0 || baseline.Down != 0 {
		t.Fatalf("stale retry advanced the baseline: %+v, %v", baseline, err)
	}
	fresh := cloneNodeAccountingInput(snap)
	fresh.StructuralRevision = "after-sibling-edit"
	for range 2 {
		if _, err := svc.SetRemoteTraffic(1, fresh, false, false); err != nil {
			t.Fatal(err)
		}
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.UUID != editedID || rec.Comment != "sibling edit" || rec.SubID != "master-sub" || rec.LimitHwid != 3 {
		t.Fatalf("retry lost the concurrent shared identity edit: %+v", rec)
	}
	if got := readTraffic(t, db, "alias-client"); got.Enable || got.Up != 1200 || got.InboundId != home {
		t.Fatalf("retry lost or replayed shared usage: %+v", got)
	}
}

func TestNodeSnapshotSharedCacheFailedPollRollsBack(t *testing.T) {
	db, svc, snap, home := sharedHomedSnapshotFixture(t, true)
	sentinel := errors.New("fail shared baseline write")
	const callback = "test:shared-cache-baseline"
	if err := db.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "node_client_traffics" {
			tx.AddError(sentinel)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Create().Remove(callback) })
	snap.Inbounds[0].ClientStats[0].Up, snap.Inbounds[0].ClientStats[0].Enable = 1200, false
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); !errors.Is(err, sentinel) {
		t.Fatalf("expected injected transaction failure, got %v", err)
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 0, 0, "rolled-back shared delta")
	assertSharedSnapshotIdentity(t, db)
	if err := db.Callback().Create().Remove(callback); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
	}
	if got := readTraffic(t, db, "alias-client"); got.Enable || got.Up != 1200 || got.InboundId != home {
		t.Fatalf("replayed failed shared poll: %+v", got)
	}
	assertSharedSnapshotIdentity(t, db)
}

func TestNodeSnapshotSharedCacheReopenAndMembershipFallback(t *testing.T) {
	for _, invalidate := range []string{"missing", "malformed", "reopen"} {
		t.Run(invalidate, func(t *testing.T) {
			db, svc, snap, _ := sharedHomedSnapshotFixture(t, true)
			var ib model.Inbound
			if err := db.Where("node_id = ?", 1).First(&ib).Error; err != nil {
				t.Fatal(err)
			}
			if invalidate == "reopen" {
				path := ""
				if db.Name() != database.DialectPostgres {
					var files []struct{ Name, File string }
					if err := db.Raw("PRAGMA database_list").Scan(&files).Error; err != nil {
						t.Fatal(err)
					}
					for _, file := range files {
						if file.Name == "main" {
							path = file.File
						}
					}
					if path == "" {
						t.Fatal("missing SQLite fixture path")
					}
				}
				if err := database.InitDB(path); err != nil {
					t.Fatal(err)
				}
				db = database.GetDB()
			} else if invalidate == "missing" {
				if err := db.Exec("DELETE FROM inbound_membership_revisions WHERE inbound_id = ?", ib.Id).Error; err != nil {
					t.Fatal(err)
				}
			} else if err := db.Exec("UPDATE inbound_membership_revisions SET revision = 'malformed' WHERE inbound_id = ?", ib.Id).Error; err != nil {
				t.Fatal(err)
			}
			snap.Inbounds[0].ClientStats[0].Up = 40
			if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatal(err)
			}
			assertUpDown(t, readTraffic(t, db, "alias-client"), 40, 0, "shared fallback delta")
			assertSharedSnapshotIdentity(t, db)
			if invalidate != "reopen" && svc.snapshotMerges[1] != nil {
				t.Fatal("untrusted membership token admitted a shared cache")
			}
		})
	}
}

func TestNodeSnapshotSharedCachePreservesMasterCredentialsAndHwid(t *testing.T) {
	db, svc, snap, _, _ := sharedSnapshotFixture(t)
	masterID := "11111111-1111-4111-8111-111111111111"
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "alias-client").Updates(map[string]any{"uuid": masterID, "sub_id": "master-sub", "limit_hwid": 3}).Error; err != nil {
		t.Fatal(err)
	}
	ban := model.ClientHwid{SubID: "master-sub", HwidHash: "blocked-device", Blocked: true}
	if err := db.Create(&ban).Error; err != nil {
		t.Fatal(err)
	}
	convergeSharedSnapshot(t, svc, snap)
	// The master edit invalidates the cache even if the node's revision did not change.
	newID := "22222222-2222-4222-8222-222222222222"
	if err := db.Model(&model.ClientRecord{}).Where("email = ?", "alias-client").Updates(map[string]any{"uuid": newID, "limit_hwid": 4}).Error; err != nil {
		t.Fatal(err)
	}
	log := &snapshotReadLog{Interface: logger.Discard}
	old := db.Logger
	db.Logger = log
	t.Cleanup(func() { db.Logger = old })
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if !catalogWasRead(log) {
		t.Fatal("master edit reused stale shared-client cache")
	}
	// A changed node catalog still passes the ownership filter before adoption.
	snap.StructuralRevision = "node-attempts-shared-edit"
	snap.Inbounds[0].Settings = `{"clients":[{"email":"alias-client","id":"33333333-3333-4333-8333-333333333333","subId":"node-sub","limitHwid":0,"enable":true,"totalGB":1000}]}`
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	var rec model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if rec.UUID != newID || rec.SubID != "master-sub" || rec.LimitHwid != 4 {
		t.Fatalf("node changed master-owned fields: uuid=%q subId=%q limitHwid=%d", rec.UUID, rec.SubID, rec.LimitHwid)
	}
	if err := db.First(&ban, ban.Id).Error; err != nil || !ban.Blocked {
		t.Fatalf("lost HWID ban: %v", err)
	}
}

func TestNodeSnapshotSharedCacheRechecksRefusedClaims(t *testing.T) {
	db, svc, snap, _, outsideID := sharedSnapshotFixture(t)
	foreign := model.ClientRecord{Email: "foreign-client", UUID: "44444444-4444-4444-8444-444444444444", SubID: "foreign-sub", Enable: true}
	if err := db.Create(&foreign).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: foreign.Id, InboundId: outsideID}).Error; err != nil {
		t.Fatal(err)
	}
	for range 4 {
		// Each fetch reconstructs the untrusted catalog, before the ownership filter.
		ib := *snap.Inbounds[0]
		ib.Settings = `{"clients":[{"email":"alias-client","enable":true,"totalGB":1000},{"email":"foreign-client","id":"55555555-5555-4555-8555-555555555555","subId":"node-sub","enable":true}]}`
		incoming := *snap
		incoming.Inbounds = []*model.Inbound{&ib}
		if _, err := svc.SetRemoteTraffic(1, &incoming, false, false); err != nil {
			t.Fatal(err)
		}
		if svc.snapshotMerges[1] != nil {
			t.Fatal("refused foreign claim was cached")
		}
	}
	var actual model.ClientRecord
	if err := db.First(&actual, foreign.Id).Error; err != nil {
		t.Fatal(err)
	}
	if actual.UUID != foreign.UUID || actual.SubID != foreign.SubID {
		t.Fatal("node adopted a foreign client's credentials")
	}
}

func TestNodeSnapshotSharedCacheRechecksStoredSubID(t *testing.T) {
	db, svc, snap, central, outside := sharedSnapshotFixture(t)
	own := model.ClientRecord{Email: "own-client", SubID: "master-own-sub", Enable: true, TotalGB: 1000}
	foreign := model.ClientRecord{Email: "foreign-holder", SubID: "taken-sub", Enable: true}
	for _, entry := range []struct {
		record *model.ClientRecord
		home   int
	}{{&own, central}, {&foreign, outside}} {
		if err := db.Create(entry.record).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: entry.record.Id, InboundId: entry.home}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Create(&xray.ClientTraffic{InboundId: central, Email: own.Email, Enable: true, Total: 1000}).Error; err != nil {
		t.Fatal(err)
	}
	snap.StructuralRevision = "mixed-stored-subid-conflict"
	snap.Inbounds[0].ClientStats = append(snap.Inbounds[0].ClientStats, xray.ClientTraffic{Email: own.Email, Enable: true, Total: 1000})
	for range 3 {
		snap.Inbounds[0].Settings = `{"clients":[{"email":"alias-client","enable":true,"totalGB":1000},{"email":"own-client","subId":"taken-sub","enable":true,"totalGB":1000}]}`
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
		if svc.snapshotMerges[1] != nil {
			t.Fatal("stored-subId correction became cacheable alongside a shared client")
		}
		var got model.ClientRecord
		if err := db.First(&got, own.Id).Error; err != nil {
			t.Fatal(err)
		}
		if got.SubID != own.SubID {
			t.Fatalf("stored subId correction lost: got %q want %q", got.SubID, own.SubID)
		}
	}
}
