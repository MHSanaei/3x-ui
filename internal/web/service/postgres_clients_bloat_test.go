package service

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
)

func TestPostgresClientsBloatThresholds(t *testing.T) {
	d := newPostgresClientsBloatDetector()
	cases := []struct {
		name        string
		relation    int64
		freePercent float64
		freeBytes   int64
		wantOutcome string
		wantReason  string
	}{
		{
			name:        "below relation size",
			relation:    postgresClientsBloatMinRelation - 1,
			freePercent: 96.39,
			freeBytes:   120 << 20,
			wantOutcome: PostgresClientsBloatHealthy,
			wantReason:  "below_relation_size_threshold",
		},
		{
			name:        "below free percent",
			relation:    postgresClientsBloatMinRelation,
			freePercent: 69.99,
			freeBytes:   89 << 20,
			wantOutcome: PostgresClientsBloatHealthy,
			wantReason:  "below_free_percent_threshold",
		},
		{
			name:        "below free bytes",
			relation:    postgresClientsBloatMinRelation,
			freePercent: 75.0,
			freeBytes:   postgresClientsBloatMinFreeBytes - 1,
			wantOutcome: PostgresClientsBloatHealthy,
			wantReason:  "below_free_bytes_threshold",
		},
		{
			name:        "exact threshold boundary",
			relation:    postgresClientsBloatMinRelation,
			freePercent: postgresClientsBloatMinFreePercent,
			freeBytes:   postgresClientsBloatMinFreeBytes,
			wantOutcome: PostgresClientsBloatDetected,
			wantReason:  "bloat_threshold_exceeded",
		},
		{
			name:        "measured production 141 MiB 96.39 percent case",
			relation:    141 << 20,
			freePercent: 96.39,
			freeBytes:   135 << 20,
			wantOutcome: PostgresClientsBloatDetected,
			wantReason:  "bloat_threshold_exceeded",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			outcome, reason := d.classifyApprox(tc.relation, postgresClientsBloatApprox{
				tableBytes:  tc.relation,
				freeBytes:   tc.freeBytes,
				freePercent: tc.freePercent,
			})
			if outcome != tc.wantOutcome || reason != tc.wantReason {
				t.Fatalf("classifyApprox() = (%q, %q), want (%q, %q)", outcome, reason, tc.wantOutcome, tc.wantReason)
			}
		})
	}
}

func TestPostgresClientsBloatDiagnosticFormatting(t *testing.T) {
	unverified := PostgresClientsBloatResult{
		Outcome:           PostgresClientsBloatUnverified,
		Reason:            "pgstattuple_permission_denied",
		Duration:          12 * time.Millisecond,
		RelationBytes:     141 << 20,
		HeapBytes:         140 << 20,
		IndexesBytes:      1 << 20,
		LiveTuples:        7859,
		DeadTuples:        0,
		UpdatedTuples:     0,
		DeletedTuples:     0,
		HotUpdatedTuples:  0,
		StatsResetPresent: true,
		ApproxVerified:    false,
	}.Diagnostic()

	for _, want := range []string{
		"table=public.clients",
		"outcome=unverified",
		"reason=pgstattuple_permission_denied",
		"duration_ms=12",
		"relation_bytes=147849216",
		"stats_reset=true",
		"action=verify_with_pgstattuple_approx",
	} {
		if !strings.Contains(unverified, want) {
			t.Fatalf("unverified diagnostic %q missing %q", unverified, want)
		}
	}
	for _, forbidden := range []string{"approx_free_percent", "approx_free_bytes", "approx_table_bytes", "password", "postgres://"} {
		if strings.Contains(unverified, forbidden) {
			t.Fatalf("unverified diagnostic %q unexpectedly contains %q", unverified, forbidden)
		}
	}

	detected := PostgresClientsBloatResult{
		Outcome:            PostgresClientsBloatDetected,
		Reason:             "bloat_threshold_exceeded",
		Duration:           25 * time.Millisecond,
		RelationBytes:      141 << 20,
		HeapBytes:          140 << 20,
		IndexesBytes:       1 << 20,
		ApproxVerified:     true,
		ApproxTableBytes:   140 << 20,
		ApproxFreeBytes:    135 << 20,
		ApproxFreePercent:  96.39,
		ApproxTuplePercent: 3.37,
	}.Diagnostic()

	for _, want := range []string{
		"outcome=bloat_detected",
		"reason=bloat_threshold_exceeded",
		"approx_free_bytes=141557760",
		"approx_free_percent=96.39",
		"approx_tuple_percent=3.37",
		"action=operator_maintenance_recommended",
	} {
		if !strings.Contains(detected, want) {
			t.Fatalf("detected diagnostic %q missing %q", detected, want)
		}
	}
}

func TestPostgresClientsBloatSQLiteNoOp(t *testing.T) {
	t.Setenv("XUI_DB_TYPE", database.DialectSQLite)
	t.Setenv("XUI_DB_DSN", "")
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "sqlite-bloat-noop.db"))
	db := database.GetDB()
	if db.Name() != database.DialectSQLite {
		t.Fatalf("db dialect = %q, want %q", db.Name(), database.DialectSQLite)
	}

	trace := &snapshotReadLog{Interface: logger.Discard}
	oldLogger := db.Logger
	db.Logger = trace
	t.Cleanup(func() { db.Logger = oldLogger })

	res := CheckPostgresClientsBloat(t.Context())
	if res.Outcome != PostgresClientsBloatSkipped || res.Reason != "postgres_required" {
		t.Fatalf("CheckPostgresClientsBloat on SQLite = %+v, want skipped/postgres_required", res)
	}
	if len(trace.statements) != 0 {
		t.Fatalf("SQLite no-op executed %d SQL statements: %v", len(trace.statements), trace.statements)
	}

	direct := newPostgresClientsBloatDetector()
	direct.db = db.Session(&gorm.Session{Logger: trace})
	res2 := direct.run(t.Context())
	if res2.Outcome != PostgresClientsBloatSkipped || res2.Reason != "postgres_required" {
		t.Fatalf("direct detector on SQLite = %+v, want skipped/postgres_required", res2)
	}
	if len(trace.statements) != 0 {
		t.Fatalf("direct SQLite no-op executed %d SQL statements: %v", len(trace.statements), trace.statements)
	}
}
