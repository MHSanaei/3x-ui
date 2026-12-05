package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeMembershipRevisionDirectWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "membership.db")
	db := initNodeSnapshotDB(t, path)
	node := 1
	first := model.Inbound{Tag: "membership-first", NodeID: &node}
	second := model.Inbound{Tag: "membership-second"}
	client := model.ClientRecord{Email: "membership@example.test"}
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	require(db.Create(&first).Error)
	require(db.Create(&second).Error)
	require(db.Create(&client).Error)

	token := func(db *gorm.DB, id int) string {
		t.Helper()
		var value string
		require(db.Table("inbound_membership_revisions").Select("revision").
			Where("inbound_id = ?", id).Scan(&value).Error)
		if len(value) != 32 {
			t.Fatalf("inbound %d has no valid membership token: %q", id, value)
		}
		return value
	}
	exec := func(statement string, args ...any) { require(db.Exec(statement, args...).Error) }
	initial := token(db, first.Id)
	unrelated := token(db, second.Id)
	exec("INSERT INTO client_inbounds (client_id, inbound_id, flow_override, created_at) VALUES (?, ?, '', 10)", client.Id, first.Id)
	inserted := token(db, first.Id)
	if inserted == initial || token(db, second.Id) != unrelated {
		t.Fatal("insert did not invalidate exactly the linked inbound")
	}
	exec("INSERT INTO client_inbounds (client_id, inbound_id, flow_override, created_at) VALUES (?, ?, '', 10) ON CONFLICT (client_id, inbound_id) DO UPDATE SET flow_override = excluded.flow_override, created_at = excluded.created_at", client.Id, first.Id)
	if token(db, first.Id) != inserted {
		t.Fatal("no-op upsert invalidated the inbound")
	}
	exec("UPDATE client_inbounds SET flow_override = 'xtls-rprx-vision' WHERE client_id = ?", client.Id)
	flowChanged := token(db, first.Id)
	if flowChanged == inserted {
		t.Fatal("flow override did not invalidate the inbound")
	}
	exec("UPDATE client_inbounds SET created_at = 20 WHERE client_id = ?", client.Id)
	edited := token(db, first.Id)
	if edited == flowChanged {
		t.Fatal("created_at did not invalidate the inbound")
	}
	sentinel := errors.New("rollback")
	err := db.Transaction(func(tx *gorm.DB) error {
		require(tx.Exec("UPDATE client_inbounds SET inbound_id = ? WHERE client_id = ?", second.Id, client.Id).Error)
		if token(tx, first.Id) == edited || token(tx, second.Id) == unrelated {
			t.Fatal("move failed to invalidate both sides")
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) || token(db, first.Id) != edited || token(db, second.Id) != unrelated {
		t.Fatalf("rollback did not restore the revision tokens: %v", err)
	}
	exec("UPDATE client_inbounds SET inbound_id = ? WHERE client_id = ?", second.Id, client.Id)
	moved := token(db, second.Id)
	if token(db, first.Id) == edited || moved == unrelated {
		t.Fatal("committed move failed to invalidate both sides")
	}
	exec("DELETE FROM client_inbounds WHERE client_id = ?", client.Id)
	deleted := token(db, second.Id)
	if deleted == moved {
		t.Fatal("deletion did not invalidate the inbound")
	}
	if db.Name() == database.DialectPostgres {
		exec("TRUNCATE client_inbounds")
		if token(db, second.Id) == deleted {
			t.Fatal("truncate did not invalidate membership")
		}
	}
	beforeReopen := token(db, second.Id)
	require(database.InitDB(path))
	db = database.GetDB()
	if token(db, second.Id) == beforeReopen {
		t.Fatal("reopening and reinstalling triggers retained a previous token")
	}
}

func TestNodeMembershipRevisionFallsBackAndTracksOutsideOwnership(t *testing.T) {
	db, svc, snap, id := cachedAliasFixture(t)

	var client model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&client).Error; err != nil {
		t.Fatal(err)
	}
	log := &snapshotReadLog{Interface: logger.Discard}
	oldLog := db.Logger
	db.Logger = log
	t.Cleanup(func() { db.Logger = oldLog })
	for _, tc := range []struct{ name, invalidate string }{
		{"missing", "DELETE FROM inbound_membership_revisions WHERE inbound_id = ?"},
		{"malformed hex", "UPDATE inbound_membership_revisions SET revision = '0123456789abcdef0123456789abcdez' WHERE inbound_id = ?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if svc.snapshotMerges[1] == nil {
				t.Fatal("expected a warmed structural cache")
			}
			if err := db.Exec(tc.invalidate, id).Error; err != nil {
				t.Fatal(err)
			}
			log.statements = nil
			if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatal(err)
			}
			if svc.snapshotMerges[1] != nil {
				t.Fatal("invalid token installed a structural cache")
			}
			foundFallback := false
			for _, query := range log.statements {
				foundFallback = foundFallback || strings.Contains(query, "ci.*, c.snapshot_revision")
			}
			if !foundFallback {
				t.Fatal("invalid token did not load the full membership revision")
			}
			if err := db.Exec(`INSERT INTO inbound_membership_revisions (inbound_id, revision) VALUES (?, ?)
				ON CONFLICT (inbound_id) DO UPDATE SET revision = excluded.revision`, id, "0123456789abcdef0123456789abcdef").Error; err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatal(err)
			}
			if svc.snapshotMerges[1] == nil {
				t.Fatal("valid revision did not recover the structural cache")
			}
		})
	}
	local := model.Inbound{Tag: "local-matches"}
	if err := db.Create(&local).Error; err != nil {
		t.Fatal(err)
	}
	exclusive := svc.snapshotMerges[1].revision
	if err := db.Exec("INSERT INTO client_inbounds (client_id, inbound_id) VALUES (?, ?)", client.Id, local.Id).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if cached := svc.snapshotMerges[1]; cached != nil && cached.revision == exclusive {
		t.Fatal("an outside attachment reused exclusive-ownership cache")
	}
}

type membershipConflictLog struct {
	logger.Interface
	beforeMerge func()
}

func (l membershipConflictLog) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	if query, _ := sql(); strings.Contains(query, "AS elsewhere") {
		l.beforeMerge()
	}
}

func TestNodeMembershipRevisionConcurrentEditRollsBackDelta(t *testing.T) {
	for _, edit := range []string{"remark and flow", "detach and rebind", "shared membership"} {
		t.Run(edit, func(t *testing.T) {
			db, svc, snap, id := cachedAliasFixture(t)
			if db.Name() != database.DialectPostgres {
				t.Skip("exercises competing PostgreSQL sessions")
			}
			if err := db.Model(&model.Node{}).Where("id = ?", 1).Update("status", "online").Error; err != nil {
				t.Fatal(err)
			}
			node, err := (&NodeService{}).GetById(1)
			if err != nil {
				t.Fatal(err)
			}
			stamp, err := ReadNodeMovePollStamp(t.Context(), 1)
			if err != nil {
				t.Fatal(err)
			}
			var client model.ClientRecord
			if err := db.Where("email = ?", "alias-client").First(&client).Error; err != nil {
				t.Fatal(err)
			}
			sibling := model.Inbound{Tag: "independent-attachment"}
			if err := db.Create(&sibling).Error; err != nil {
				t.Fatal(err)
			}
			other := db.Session(&gorm.Session{Logger: logger.Discard})
			var concurrentErr error
			inject := sync.OnceFunc(func() {
				concurrentErr = other.Transaction(func(tx *gorm.DB) error {
					// A row update forces a genuine repeatable-read conflict in the warm merge.
					if err := tx.Exec("UPDATE inbounds SET remark = 'independent edit' WHERE id = ?", id).Error; err != nil {
						return err
					}
					switch edit {
					case "detach and rebind":
						return tx.Exec("UPDATE client_inbounds SET inbound_id = ? WHERE inbound_id = ? AND client_id = ?", sibling.Id, id, client.Id).Error
					case "shared membership":
						return tx.Create(&model.ClientInbound{ClientId: client.Id, InboundId: sibling.Id}).Error
					default:
						return tx.Exec("UPDATE client_inbounds SET flow_override = 'xtls-rprx-vision' WHERE inbound_id = ?", id).Error
					}
				})
			})
			oldLog := db.Logger
			db.Logger = membershipConflictLog{Interface: logger.Discard, beforeMerge: inject}
			inbound := snap.Inbounds[0]
			inbound.Up, inbound.ClientStats[0].Up = 40, 40
			_, err = svc.MergeOnlineNodeTraffic(t.Context(), node, snap, false, false, svc.BeginNodeOnlinePoll(1), time.Now(), stamp)
			db.Logger = oldLog
			var conflict *pgconn.PgError
			if concurrentErr != nil || !errors.Is(err, ErrStaleNodeAccountingSnapshot) || !errors.As(err, &conflict) || conflict.Code != "40001" {
				t.Fatalf("expected rolled-back serialization failure and stale replay: merge=%v edit=%v", err, concurrentErr)
			}
			assertUpDown(t, readTraffic(t, db, client.Email), 0, 0, "failed warm merge")
			var baseline model.NodeClientTraffic
			if err := db.Where("node_id = ? AND email = ?", 1, client.Email).First(&baseline).Error; err != nil || baseline.Up != 0 || baseline.Down != 0 {
				t.Fatalf("baseline did not roll back: %+v, %v", baseline, err)
			}
			if svc.snapshotMerges[1] != nil {
				t.Fatal("rejected replay retained cached authority")
			}
			checkEdits := func(wantUp int64) {
				t.Helper()
				var stored model.Inbound
				if err := db.First(&stored, id).Error; err != nil || stored.Remark != "independent edit" || stored.Up != wantUp {
					t.Fatalf("lost independent edit or inbound counters: %+v, %v", stored, err)
				}
				var links []model.ClientInbound
				if err := db.Where("client_id = ?", client.Id).Order("inbound_id").Find(&links).Error; err != nil {
					t.Fatal(err)
				}
				switch edit {
				case "remark and flow":
					if len(links) != 1 || links[0].InboundId != id || links[0].FlowOverride != "xtls-rprx-vision" {
						t.Fatalf("lost independent flow: %+v", links)
					}
				case "detach and rebind":
					if len(links) != 1 || links[0].InboundId != sibling.Id {
						t.Fatalf("revived detached link: %+v", links)
					}
				default:
					if len(links) != 2 || links[0].InboundId != id || links[1].InboundId != sibling.Id {
						t.Fatalf("lost shared membership: %+v", links)
					}
				}
			}
			checkEdits(0)
			if edit == "detach and rebind" {
				return
			}
			// The next observation reflects the independent configuration edits.
			fresh := cloneNodeAccountingInput(snap)
			fresh.StructuralRevision = "after-independent-edit"
			fresh.Inbounds[0].Remark = "independent edit"
			if edit == "remark and flow" {
				next := &model.Client{Email: client.Email, Flow: "xtls-rprx-vision", Enable: true, TotalGB: 1000}
				fresh.Inbounds[0].Settings = clientsSettings(t, []model.Client{*next})
			}
			for range 2 {
				if _, err := svc.SetRemoteTraffic(1, fresh, false, false); err != nil {
					t.Fatal(err)
				}
			}
			checkEdits(40)
			assertUpDown(t, readTraffic(t, db, client.Email), 40, 0, "fresh replay charged exactly once")
		})
	}
}

func TestNodeMembershipRevisionConcurrentOutsideAttachmentInvalidatesCache(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local sibling", true: "remote sibling"}[remote], func(t *testing.T) {
			testNodeConcurrentOutsideAttachment(t, remote)
		})
	}
}

func testNodeConcurrentOutsideAttachment(t *testing.T, remote bool) {
	db, svc, snap, _ := cachedAliasFixture(t)
	if db.Name() != database.DialectPostgres {
		t.Skip("exercises a PostgreSQL predicate change from another session")
	}
	outside := model.Inbound{Tag: "outside-concurrent"}
	if remote {
		nodeID := 2
		seedNodeRow(t, db, &model.Node{Id: nodeID, Guid: "sibling-node", Enable: true})
		outside.NodeID = &nodeID
	}
	exclusive := svc.snapshotMerges[1].revision
	if err := db.Create(&outside).Error; err != nil {
		t.Fatal(err)
	}
	var client model.ClientRecord
	if err := db.Where("email = ?", "alias-client").First(&client).Error; err != nil {
		t.Fatal(err)
	}
	link := model.ClientInbound{ClientId: client.Id, InboundId: outside.Id}
	other := db.Session(&gorm.Session{Logger: logger.Discard})
	var injected bool
	var editErr error
	inject := sync.OnceFunc(func() {
		injected = true
		editErr = other.Create(&link).Error
	})
	oldLog := db.Logger
	db.Logger = membershipConflictLog{Interface: logger.Discard, beforeMerge: inject}
	snap.Inbounds[0].Up, snap.Inbounds[0].ClientStats[0].Up = 40, 40
	_, err := svc.SetRemoteTraffic(1, snap, false, false)
	db.Logger = oldLog
	if !injected || editErr != nil || err != nil {
		t.Fatalf("outside edit and merge must both commit: injected=%v edit=%v merge=%v", injected, editErr, err)
	}
	if svc.snapshotMerges[1] != nil {
		t.Fatal("post-commit validation readmitted a stale exclusive-ownership cache")
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 40, 0, "delta committed across outside edit")

	for _, up := range []int64{40, 60} {
		snap.Inbounds[0].Up, snap.Inbounds[0].ClientStats[0].Up = up, up
		if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
			t.Fatal(err)
		}
		if cached := svc.snapshotMerges[1]; cached != nil && cached.revision == exclusive {
			t.Fatal("outside attachment retained exclusive ownership on a later poll")
		}
		assertUpDown(t, readTraffic(t, db, "alias-client"), up, 0, "replayed and next deltas")
	}
	var count int64
	if err := db.Model(&model.ClientInbound{}).Where("client_id = ? AND inbound_id = ?", link.ClientId, link.InboundId).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("outside attachment count = %d, want 1", count)
	}
}
