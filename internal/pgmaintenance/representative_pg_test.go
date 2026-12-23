package pgmaintenance

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func seedRepresentativeFixture(t *testing.T, conn *pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`CREATE TABLE public.settings (id bigserial PRIMARY KEY, key text NOT NULL, value text NOT NULL)`,
		`CREATE TABLE public.clients (
			id bigserial PRIMARY KEY,
			email text NOT NULL UNIQUE,
			sub_id text NOT NULL,
			uuid text NOT NULL,
			comment text NOT NULL,
			enable boolean NOT NULL DEFAULT true
		)`,
		`CREATE INDEX clients_sub_id_idx ON public.clients(sub_id)`,
		`INSERT INTO public.clients(email, sub_id, uuid, comment, enable)
		 SELECT 'client-' || i || '@example.test', 'sub-' || i,
		        '00000000-0000-4000-8000-' || lpad(i::text, 12, '0'),
		        (SELECT string_agg(md5(i::text || ':' || g::text), '')
		         FROM generate_series(1, 19) AS g),
		        true
		 FROM generate_series(1, 157180) AS i`,
		`DELETE FROM public.clients WHERE id <= (SELECT max(id) * 95 / 100 FROM public.clients)`,
		`VACUUM (ANALYZE) public.clients`,
	} {
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatalf("seed representative fixture: %v", err)
		}
	}
}

func percentileDuration(values []time.Duration, fraction float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	index := int(float64(len(sorted)-1) * fraction)
	return sorted[index]
}

func TestMaintenanceRepresentativeWorkload(t *testing.T) {
	if _, err := exec.LookPath("pg_repack"); err != nil {
		if _, statErr := os.Stat("/usr/bin/pg_repack"); statErr != nil {
			t.Skip("requires pg_repack executable")
		}
	}
	db := newMaintenanceTestDB(t)
	seedRepresentativeFixture(t, db.conn)
	ctx := context.Background()
	var relationBefore int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_total_relation_size('public.clients')`).Scan(&relationBefore); err != nil {
		t.Fatal(err)
	}
	if relationBefore < 128<<20 {
		t.Fatalf("representative fixture relation = %d, want at least 128 MiB", relationBefore)
	}
	var liveRows int64
	if err := db.conn.QueryRow(ctx, `SELECT count(*) FROM public.clients`).Scan(&liveRows); err != nil {
		t.Fatal(err)
	}
	if liveRows != 7859 {
		t.Fatalf("representative fixture live rows = %d, want 7859", liveRows)
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner, _ := prepareMaintenanceRunner(t, db, fixedNow)
	var probeID int64
	if err := db.conn.QueryRow(ctx, `SELECT max(id) FROM public.clients`).Scan(&probeID); err != nil {
		t.Fatal(err)
	}
	var checksumBefore string
	if err := db.conn.QueryRow(ctx, `SELECT md5(string_agg(id::text || ':' || email || ':' || sub_id || ':' || comment, ',' ORDER BY id))
		FROM public.clients WHERE id <> $1`, probeID).Scan(&checksumBefore); err != nil {
		t.Fatal(err)
	}
	var walStart string
	if err := db.conn.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&walStart); err != nil {
		t.Fatal(err)
	}

	writer, err := pgx.Connect(ctx, db.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(ctx)
	var baselineUpdates, baselineReads []time.Duration
	for i := 0; i < 20; i++ {
		start := time.Now()
		if _, err := writer.Exec(ctx, `UPDATE public.clients SET comment = $1 WHERE id = $2`, fmt.Sprintf("bench-warmup-%d", i), probeID); err != nil {
			t.Fatal(err)
		}
		baselineUpdates = append(baselineUpdates, time.Since(start))
		start = time.Now()
		var email string
		if err := writer.QueryRow(ctx, `SELECT email FROM public.clients WHERE id = $1`, probeID).Scan(&email); err != nil {
			t.Fatal(err)
		}
		baselineReads = append(baselineReads, time.Since(start))
	}

	stopWriter := make(chan struct{})
	writerDone := make(chan error, 1)
	var duringUpdates, duringReads []time.Duration
	go func() {
		seq := 0
		for {
			select {
			case <-stopWriter:
				writerDone <- nil
				return
			default:
			}
			seq++
			start := time.Now()
			if _, err := writer.Exec(ctx, `UPDATE public.clients SET comment = $1 WHERE id = $2`, fmt.Sprintf("bench-update-%d", seq), probeID); err != nil {
				writerDone <- err
				return
			}
			duringUpdates = append(duringUpdates, time.Since(start))
			start = time.Now()
			var email string
			if err := writer.QueryRow(ctx, `SELECT email FROM public.clients WHERE id = $1`, probeID).Scan(&email); err != nil {
				writerDone <- err
				return
			}
			duringReads = append(duringReads, time.Since(start))
			time.Sleep(time.Millisecond)
		}
	}()
	started := time.Now()
	state, runErr := runner.Run(ctx)
	duration := time.Since(started)
	close(stopWriter)
	writeErr := <-writerDone
	if runErr != nil || writeErr != nil {
		t.Fatalf("representative maintenance error: run=%v writer=%v state=%+v", runErr, writeErr, state)
	}
	if state.Outcome != OutcomeCompletedVerified || state.RelationBytesAfter >= state.RelationBytesBefore {
		t.Fatalf("representative maintenance outcome=%s reason=%s before=%d after=%d",
			state.Outcome, state.Reason, state.RelationBytesBefore, state.RelationBytesAfter)
	}
	if state.RelationBytesAfter > state.RelationBytesBefore/2 {
		t.Fatalf("representative maintenance reclaimed too little: before=%d after=%d",
			state.RelationBytesBefore, state.RelationBytesAfter)
	}
	var checksumAfter string
	if err := db.conn.QueryRow(ctx, `SELECT md5(string_agg(id::text || ':' || email || ':' || sub_id || ':' || comment, ',' ORDER BY id))
		FROM public.clients WHERE id <> $1`, probeID).Scan(&checksumAfter); err != nil {
		t.Fatal(err)
	}
	if checksumAfter != checksumBefore {
		t.Fatal("representative maintenance changed non-probe client rows")
	}
	var finalComment string
	if err := db.conn.QueryRow(ctx, `SELECT comment FROM public.clients WHERE id = $1`, probeID).Scan(&finalComment); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(finalComment, "bench-update-") {
		t.Fatalf("probe final comment = %q, want last concurrent update", finalComment)
	}
	var walDelta int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, walStart).Scan(&walDelta); err != nil {
		t.Fatal(err)
	}
	if len(duringUpdates) == 0 || len(duringReads) == 0 {
		t.Fatal("concurrent workload did not overlap compaction")
	}
	t.Logf("maintenance-benchmark rows=%d relation_before=%d relation_after=%d free_percent_before=%.2f free_percent_after=%.2f duration_ms=%d wal_delta_bytes=%d updates=%d reads=%d update_p95_baseline=%s update_p95_during=%s read_p95_baseline=%s read_p95_during=%s",
		liveRows, state.RelationBytesBefore, state.RelationBytesAfter,
		state.ApproxFreePercentBefore, state.ApproxFreePercentAfter,
		duration.Milliseconds(), walDelta,
		len(duringUpdates), len(duringReads),
		percentileDuration(baselineUpdates, 0.95), percentileDuration(duringUpdates, 0.95),
		percentileDuration(baselineReads, 0.95), percentileDuration(duringReads, 0.95))
	// Follow compaction with four update batches that touch every retained row once.
	var regrowthLSN string
	if err := db.conn.QueryRow(ctx, "SELECT pg_current_wal_lsn()::text").Scan(&regrowthLSN); err != nil {
		t.Fatal(err)
	}
	stats := func() (updates, hot int64) {
		t.Helper()
		if _, err := db.conn.Exec(ctx, "SELECT pg_stat_force_next_flush(), pg_stat_clear_snapshot()"); err != nil {
			t.Fatal(err)
		}
		if err := db.conn.QueryRow(ctx, `SELECT n_tup_upd, n_tup_hot_upd FROM pg_stat_user_tables
			WHERE relid = 'public.clients'::regclass`).Scan(&updates, &hot); err != nil {
			t.Fatal(err)
		}
		return
	}
	updatedBefore, hotBefore := stats()
	for bucket := range 4 {
		if _, err := db.conn.Exec(ctx, "UPDATE public.clients SET comment = $1 || comment WHERE id % 4 = $2", "regrowth:", bucket); err != nil {
			t.Fatal(err)
		}
	}
	updated, hot := stats()
	var grownBytes, grownWAL int64
	if err := db.conn.QueryRow(ctx, `SELECT pg_total_relation_size('public.clients'),
		pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)::bigint`, regrowthLSN).Scan(&grownBytes, &grownWAL); err != nil {
		t.Fatal(err)
	}
	if updated-updatedBefore != liveRows || hot-hotBefore < 0 || hot-hotBefore > liveRows {
		t.Fatalf("regrowth update counters: updates=%d HOT=%d expected rows=%d", updated-updatedBefore, hot-hotBefore, liveRows)
	}
	t.Logf("maintenance-regrowth rows=%d relation_before=%d relation_after=%d wal_delta_bytes=%d updates=%d hot=%d",
		liveRows, state.RelationBytesAfter, grownBytes, grownWAL, updated-updatedBefore, hot-hotBefore)

}
