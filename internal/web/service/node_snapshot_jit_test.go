package service

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type postgresJITState struct {
	PID       int
	JIT       string
	AboveCost float64
}

func readPostgresJITState(t testing.TB, db *gorm.DB) postgresJITState {
	t.Helper()
	var state postgresJITState
	if err := db.Raw(`SELECT pg_backend_pid() AS pid,
		current_setting('jit') AS jit,
		current_setting('jit_above_cost')::double precision AS above_cost`).Scan(&state).Error; err != nil {
		t.Fatalf("read postgres JIT settings: %v", err)
	}
	return state
}

func TestPostgresSnapshotJITThresholdGuardrails(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "pg-jit-guardrails.db"))
	if db.Name() != database.DialectPostgres {
		t.Skip("requires PostgreSQL")
	}

	nodeID := 1
	seedNodeRow(t, db, &model.Node{Id: nodeID, Name: "jit-node", Guid: "jit-guid", Address: "127.0.0.1", Port: 2096, ApiToken: "token", Enable: true})
	ib := model.Inbound{UserId: 1, NodeID: &nodeID, OriginNodeGuid: "jit-guid", Tag: "jit-in", Enable: true, Port: 18443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	client := model.ClientRecord{Email: "jit-client@example.test", UUID: "jit-uuid", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	var node model.Node
	if err := db.First(&node, nodeID).Error; err != nil {
		t.Fatal(err)
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Id: ib.Id}}, StructuralRevision: "jit-rev"}

	withPinnedSession := func(t *testing.T, jitVal, costVal string, fn func(conn *gorm.DB, initial postgresJITState)) {
		t.Helper()
		if err := db.Connection(func(conn *gorm.DB) error {
			if err := conn.Exec("SET jit = " + jitVal).Error; err != nil {
				t.Fatalf("SET jit = %s: %v", jitVal, err)
			}
			if err := conn.Exec("SET jit_above_cost = " + costVal).Error; err != nil {
				t.Fatalf("SET jit_above_cost = %s: %v", costVal, err)
			}
			defer func() {
				_ = conn.Exec("RESET jit").Error
				_ = conn.Exec("RESET jit_above_cost").Error
			}()
			fn(conn, readPostgresJITState(t, conn))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("raises below threshold and restores on commit", func(t *testing.T) {
		for _, tc := range []struct {
			cost string
			want float64
		}{
			{"0", 0},
			{"100000", 100000},
			{"999999", 999999},
		} {
			withPinnedSession(t, "on", tc.cost, func(conn *gorm.DB, before postgresJITState) {
				if before.JIT != "on" || before.AboveCost != tc.want {
					t.Fatalf("initial state = %+v, want on/%v", before, tc.want)
				}
				var inside postgresJITState
				if err := conn.Transaction(func(tx *gorm.DB) error {
					if err := raisePostgresSnapshotJITThreshold(tx); err != nil {
						return err
					}
					inside = readPostgresJITState(t, tx)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if inside.PID != before.PID || inside.JIT != "on" || inside.AboveCost != 1000000 {
					t.Fatalf("inside tx state = %+v, want pid=%d on/1000000", inside, before.PID)
				}
				after := readPostgresJITState(t, conn)
				if after.PID != before.PID || after.JIT != "on" || after.AboveCost != tc.want {
					t.Fatalf("post-commit state = %+v, want pid=%d on/%v", after, before.PID, tc.want)
				}
			})
		}
	})

	t.Run("raises below threshold and restores on rollback", func(t *testing.T) {
		withPinnedSession(t, "on", "50000", func(conn *gorm.DB, before postgresJITState) {
			sentinel := errors.New("force rollback")
			var inside postgresJITState
			err := conn.Transaction(func(tx *gorm.DB) error {
				if err := raisePostgresSnapshotJITThreshold(tx); err != nil {
					return err
				}
				inside = readPostgresJITState(t, tx)
				return sentinel
			})
			if !errors.Is(err, sentinel) {
				t.Fatalf("rollback error = %v, want %v", err, sentinel)
			}
			if inside.PID != before.PID || inside.JIT != "on" || inside.AboveCost != 1000000 {
				t.Fatalf("inside tx state = %+v, want pid=%d on/1000000", inside, before.PID)
			}
			after := readPostgresJITState(t, conn)
			if after.PID != before.PID || after.JIT != "on" || after.AboveCost != 50000 {
				t.Fatalf("post-rollback state = %+v, want pid=%d on/50000", after, before.PID)
			}
		})
	})

	t.Run("preserves jit off", func(t *testing.T) {
		withPinnedSession(t, "off", "100000", func(conn *gorm.DB, before postgresJITState) {
			var inside postgresJITState
			if err := conn.Transaction(func(tx *gorm.DB) error {
				if err := raisePostgresSnapshotJITThreshold(tx); err != nil {
					return err
				}
				inside = readPostgresJITState(t, tx)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if inside.JIT != "off" || inside.AboveCost != 100000 {
				t.Fatalf("inside tx state = %+v, want off/100000", inside)
			}
			after := readPostgresJITState(t, conn)
			if after.PID != before.PID || after.JIT != "off" || after.AboveCost != 100000 {
				t.Fatalf("post-commit state = %+v, want pid=%d off/100000", after, before.PID)
			}
		})
	})

	t.Run("preserves configured threshold at or above one million", func(t *testing.T) {
		for _, tc := range []struct {
			cost string
			want float64
		}{
			{"1000000", 1000000},
			{"2500000", 2500000},
		} {
			withPinnedSession(t, "on", tc.cost, func(conn *gorm.DB, before postgresJITState) {
				var inside postgresJITState
				if err := conn.Transaction(func(tx *gorm.DB) error {
					if err := raisePostgresSnapshotJITThreshold(tx); err != nil {
						return err
					}
					inside = readPostgresJITState(t, tx)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if inside.JIT != "on" || inside.AboveCost != tc.want {
					t.Fatalf("inside tx state = %+v, want on/%v", inside, tc.want)
				}
				after := readPostgresJITState(t, conn)
				if after.PID != before.PID || after.JIT != "on" || after.AboveCost != tc.want {
					t.Fatalf("post-commit state = %+v, want pid=%d on/%v", after, before.PID, tc.want)
				}
			})
		}
	})

	t.Run("preserves negative disabled threshold", func(t *testing.T) {
		withPinnedSession(t, "on", "-1", func(conn *gorm.DB, before postgresJITState) {
			var inside postgresJITState
			if err := conn.Transaction(func(tx *gorm.DB) error {
				if err := raisePostgresSnapshotJITThreshold(tx); err != nil {
					return err
				}
				inside = readPostgresJITState(t, tx)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if inside.JIT != "on" || inside.AboveCost != -1 {
				t.Fatalf("inside tx state = %+v, want on/-1", inside)
			}
			after := readPostgresJITState(t, conn)
			if after.PID != before.PID || after.JIT != "on" || after.AboveCost != -1 {
				t.Fatalf("post-commit state = %+v, want pid=%d on/-1", after, before.PID)
			}
		})
	})

	t.Run("works in repeatable read rw and read only transactions", func(t *testing.T) {
		withPinnedSession(t, "on", "100000", func(conn *gorm.DB, before postgresJITState) {
			tx, _, err := beginNodeAccountingTx(t.Context(), conn, nil, false)
			if err != nil {
				t.Fatalf("beginNodeAccountingTx: %v", err)
			}
			rwRev, _, rwTrusted, err := masterSnapshotRevision(tx, nodeID, snap, &node, "self")
			if err != nil || rwRev == "" || !rwTrusted {
				_ = tx.Rollback().Error
				t.Fatalf("rw masterSnapshotRevision rev=%q trusted=%v err=%v", rwRev, rwTrusted, err)
			}
			var rwMeta struct {
				Isolation string
				ReadOnly  string
			}
			if err := tx.Raw(`SELECT current_setting('transaction_isolation') AS isolation,
				current_setting('transaction_read_only') AS read_only`).Scan(&rwMeta).Error; err != nil {
				_ = tx.Rollback().Error
				t.Fatal(err)
			}
			rwInside := readPostgresJITState(t, tx)
			if err := tx.Commit().Error; err != nil {
				t.Fatal(err)
			}
			if rwMeta.Isolation != "repeatable read" || rwMeta.ReadOnly != "off" {
				t.Fatalf("rw tx meta = %+v, want repeatable read / off", rwMeta)
			}
			if rwInside.PID != before.PID || rwInside.JIT != "on" || rwInside.AboveCost != 1000000 {
				t.Fatalf("rw inside state = %+v, want pid=%d on/1000000", rwInside, before.PID)
			}
			if afterRW := readPostgresJITState(t, conn); afterRW.PID != before.PID || afterRW.AboveCost != 100000 {
				t.Fatalf("after rw commit state = %+v, want pid=%d 100000", afterRW, before.PID)
			}

			var roRev string
			var roTrusted bool
			var roInside postgresJITState
			var roMeta struct {
				Isolation string
				ReadOnly  string
			}
			if err := readNodeSnapshot(conn, func(roTx *gorm.DB) error {
				var err error
				roRev, _, roTrusted, err = masterSnapshotRevision(roTx, nodeID, snap, &node, "self")
				if err != nil {
					return err
				}
				if err := roTx.Raw(`SELECT current_setting('transaction_isolation') AS isolation,
					current_setting('transaction_read_only') AS read_only`).Scan(&roMeta).Error; err != nil {
					return err
				}
				roInside = readPostgresJITState(t, roTx)
				return nil
			}); err != nil {
				t.Fatalf("readNodeSnapshot: %v", err)
			}
			if roRev != rwRev || !roTrusted {
				t.Fatalf("ro revision mismatch: ro=%q trusted=%v rw=%q", roRev, roTrusted, rwRev)
			}
			if roMeta.Isolation != "repeatable read" || roMeta.ReadOnly != "on" {
				t.Fatalf("ro tx meta = %+v, want repeatable read / on", roMeta)
			}
			if roInside.PID != before.PID || roInside.JIT != "on" || roInside.AboveCost != 1000000 {
				t.Fatalf("ro inside state = %+v, want pid=%d on/1000000", roInside, before.PID)
			}
			if afterRO := readPostgresJITState(t, conn); afterRO.PID != before.PID || afterRO.AboveCost != 100000 {
				t.Fatalf("after ro commit state = %+v, want pid=%d 100000", afterRO, before.PID)
			}
		})
	})
}

func TestMasterSnapshotRevisionProductionPathsJITAndPoolIsolation(t *testing.T) {
	db, svc, snap, _ := cachedAliasFixture(t)

	var beforePG postgresJITState
	if db.Name() == database.DialectPostgres {
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		// Keep a single pooled backend to verify session GUC non-leakage across commits.
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
		if err := db.Exec("SET jit = on").Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("SET jit_above_cost = 12345").Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = db.Exec("RESET jit").Error
			_ = db.Exec("RESET jit_above_cost").Error
		})
		beforePG = readPostgresJITState(t, db)
		if beforePG.JIT != "on" || beforePG.AboveCost != 12345 {
			t.Fatalf("initial pooled state = %+v, want on/12345", beforePG)
		}
	}

	trace := &snapshotReadLog{Interface: logger.Discard}
	oldLogger := db.Logger
	db.Logger = trace
	t.Cleanup(func() { db.Logger = oldLogger })

	snap.Inbounds[0].Up = 100
	snap.Inbounds[0].Down = 200
	snap.Inbounds[0].ClientStats[0].Up = 100
	snap.Inbounds[0].ClientStats[0].Down = 200
	if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
		t.Fatal(err)
	}
	if svc.snapshotMerges[1] == nil {
		t.Fatal("warm snapshot cache was not preserved after post-merge revalidation")
	}

	var raises, probes int
	lastWasRaise := false
	for _, stmt := range trace.statements {
		lower := strings.ToLower(stmt)
		isRaise := strings.Contains(lower, "set_config") && strings.Contains(lower, "jit_above_cost")
		isProbe := strings.Contains(lower, "as elsewhere")
		if isRaise {
			raises++
			lastWasRaise = true
			continue
		}
		if isProbe {
			probes++
			if db.Name() == database.DialectPostgres && !lastWasRaise {
				t.Fatalf("masterSnapshotClientVersions ran without preceding JIT threshold raise")
			}
			lastWasRaise = false
		}
	}

	if db.Name() == database.DialectPostgres {
		if raises != 2 || probes != 2 {
			t.Fatalf("expected 2 threshold raises and 2 membership probes (accounting + revalidation), got raises=%d probes=%d", raises, probes)
		}
		// Run past pgx's 5-call generic-plan threshold on the same pooled connection.
		for step := int64(2); step <= 9; step++ {
			snap.Inbounds[0].Up = step * 100
			snap.Inbounds[0].Down = step * 200
			snap.Inbounds[0].ClientStats[0].Up = step * 100
			snap.Inbounds[0].ClientStats[0].Down = step * 200
			if _, err := svc.SetRemoteTraffic(1, snap, false, false); err != nil {
				t.Fatalf("warm step %d: %v", step, err)
			}
		}
		afterPG := readPostgresJITState(t, db)
		if afterPG.PID != beforePG.PID || afterPG.JIT != "on" || afterPG.AboveCost != 12345 {
			t.Fatalf("pooled connection leaked JIT state: got %+v, want pid=%d on/12345", afterPG, beforePG.PID)
		}
		assertUpDown(t, readTraffic(t, db, "alias-client"), 900, 1800, "warm postgres accounting parity")
	} else {
		if raises != 0 {
			t.Fatalf("SQLite executed %d PostgreSQL JIT statements", raises)
		}
		if probes != 2 {
			t.Fatalf("expected 2 SQLite membership probes, got %d", probes)
		}
		assertUpDown(t, readTraffic(t, db, "alias-client"), 100, 200, "warm sqlite accounting parity")
	}
}

func TestMasterSnapshotRevisionSQLiteSkipsPostgresJITSQL(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", database.DialectSQLite)
	t.Setenv("XUI_DB_DSN", "")
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "sqlite-jit-skip.db"))
	db := database.GetDB()
	if db.Name() != database.DialectSQLite {
		t.Fatalf("db dialect = %q, want %q", db.Name(), database.DialectSQLite)
	}

	nodeID := 1
	seedNodeRow(t, db, &model.Node{Id: nodeID, Name: "sqlite-node", Guid: "sqlite-guid", Address: "127.0.0.1", Port: 2096, ApiToken: "token", Enable: true})
	ib := model.Inbound{UserId: 1, NodeID: &nodeID, OriginNodeGuid: "sqlite-guid", Tag: "sq-in", Enable: true, Port: 28443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}
	client := model.ClientRecord{Email: "sqlite-client@example.test", UUID: "sq-uuid", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: ib.Id, ClientId: client.Id}).Error; err != nil {
		t.Fatal(err)
	}
	var node model.Node
	if err := db.First(&node, nodeID).Error; err != nil {
		t.Fatal(err)
	}
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{Id: ib.Id}}, StructuralRevision: "sq-rev"}

	trace := &snapshotReadLog{Interface: logger.Discard}
	measured := db.Session(&gorm.Session{Logger: trace})
	if err := raisePostgresSnapshotJITThreshold(measured); err != nil {
		t.Fatalf("direct sqlite helper: %v", err)
	}
	if len(trace.statements) != 0 {
		t.Fatalf("direct sqlite helper issued %d statements: %v", len(trace.statements), trace.statements)
	}

	var rev string
	var trusted bool
	if err := readNodeSnapshot(measured, func(tx *gorm.DB) error {
		var err error
		rev, _, trusted, err = masterSnapshotRevision(tx, nodeID, snap, &node, "self")
		return err
	}); err != nil {
		t.Fatalf("sqlite readNodeSnapshot: %v", err)
	}
	if rev == "" || !trusted {
		t.Fatalf("sqlite masterSnapshotRevision rev=%q trusted=%v, want non-empty/true", rev, trusted)
	}
	// Also verify SQLite rw transaction execution emits no PostgreSQL GUC SQL.
	if err := measured.Transaction(func(tx *gorm.DB) error {
		rwRev, _, rwTrusted, err := masterSnapshotRevision(tx, nodeID, snap, &node, "self")
		if err != nil {
			return err
		}
		if rwRev != rev || !rwTrusted {
			t.Fatalf("sqlite rw revision mismatch: got %q/%v want %q/true", rwRev, rwTrusted, rev)
		}
		return nil
	}, &sql.TxOptions{}); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range trace.statements {
		lower := strings.ToLower(stmt)
		if strings.Contains(lower, "set_config") || strings.Contains(lower, "current_setting") || strings.Contains(lower, "jit_above_cost") {
			t.Fatalf("SQLite executed PostgreSQL-specific JIT SQL: %s", stmt)
		}
	}
}
