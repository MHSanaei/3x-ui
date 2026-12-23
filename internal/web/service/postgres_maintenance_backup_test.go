package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
)

func seedMaintenancePanelFixture(t *testing.T, sourceDSN string) int64 {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, sourceDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	for _, statement := range []string{
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,
		`CREATE EXTENSION IF NOT EXISTS pg_repack`,
		`INSERT INTO public.clients(email, sub_id, uuid, comment, enable)
		 SELECT 'client-' || i || '@example.test', 'sub-' || i,
		        '00000000-0000-4000-8000-' || lpad(i::text, 12, '0'),
		        (SELECT string_agg(md5(i::text || ':' || g::text), '')
		         FROM generate_series(1, 48) AS g),
		        true
		 FROM generate_series(1, 52000) AS i`,
		`DELETE FROM public.clients WHERE id <= (SELECT max(id) * 95 / 100 FROM public.clients)`,
		`VACUUM (ANALYZE) public.clients`,
	} {
		if _, err := admin.Exec(ctx, statement); err != nil {
			t.Fatalf("seed maintenance panel fixture: %v", err)
		}
	}
	var count int64
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM public.clients`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestPostgresBackupRefusesWhileCompactionCoordinationIsHeld(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL backup coordination tests")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	if _, err := exec.LookPath("pg_dump"); err != nil {
		t.Skip("pg_dump is not installed")
	}
	stateDir := t.TempDir()
	t.Setenv(pgmaintenance.StateDirEnv, stateDir)
	t.Setenv(pgmaintenance.BackupMarkerEnv, filepath.Join(stateDir, "backup.operation"))
	sourceDSN := pgThrowawayDatabase(t, adminDSN, "xui_backup_lock_source")
	openPgPanelDatabase(t, sourceDSN)
	sqliteImportTestCore(t)
	coord, err := database.AcquirePostgresCoordination(context.Background(), sourceDSN, true)
	if err != nil {
		t.Fatalf("hold compaction coordination: %v", err)
	}
	defer coord.Close()
	if _, err := (&ServerService{}).exportPostgresDB(); err == nil || !strings.Contains(err.Error(), "backup coordination failed") {
		t.Fatalf("backup while compaction coordination held error = %v, want coordination refusal", err)
	}
	if status := pgmaintenance.InspectMarker(pgmaintenance.BackupMarkerPath()); status.State != pgmaintenance.MarkerAbsent {
		t.Fatalf("refused backup left a marker: %+v", status)
	}
}

func TestPostgresAutoMaintenanceBackupRestoreAndCoordination(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("XUI_TEST_PG_DSN"))
	if adminDSN == "" {
		t.Skip("set XUI_TEST_PG_DSN to run real PostgreSQL maintenance backup/restore tests")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the isolated core executable fixture requires a POSIX environment")
	}
	repack, err := exec.LookPath("pg_repack")
	if err != nil {
		t.Skip("pg_repack is not installed")
	}
	stateDir := t.TempDir()
	t.Setenv(pgmaintenance.StateDirEnv, stateDir)
	t.Setenv(pgmaintenance.BackupMarkerEnv, filepath.Join(stateDir, "backup.operation"))
	t.Setenv(pgmaintenance.DSNEnv, "")
	t.Setenv(pgmaintenance.PGRepackEnv, repack)
	sourceDSN := pgThrowawayDatabase(t, adminDSN, "xui_maint_backup_source")
	openPgPanelDatabase(t, sourceDSN)
	t.Setenv(pgmaintenance.DSNEnv, sourceDSN)
	seedPanelSettings(t, map[string]string{
		"webPort":                       "2053",
		pgmaintenance.EnabledSettingKey: "true",
		pgmaintenance.TimeSettingKey:    "03:00",
	})
	expectedClients := seedMaintenancePanelFixture(t, sourceDSN)
	var revisionsBefore, triggerBefore string
	if err := database.GetDB().Raw(`SELECT md5(string_agg(id::text || ':' || snapshot_revision, ',' ORDER BY id))
		FROM public.clients`).Scan(&revisionsBefore).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Raw(`SELECT pg_get_triggerdef(oid) FROM pg_trigger
		WHERE tgrelid = 'public.clients'::regclass AND tgname = 'snapshot_revision_clients' AND NOT tgisinternal`).Scan(&triggerBefore).Error; err != nil {
		t.Fatal(err)
	}
	if revisionsBefore == "" || triggerBefore == "" {
		t.Fatalf("snapshot revision fixture incomplete: revisions=%q trigger=%q", revisionsBefore, triggerBefore)
	}
	runnerCfg, err := pgmaintenance.LoadRunnerConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, _, err := pgmaintenance.Enroll(ctx, runnerCfg); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	fixedNow := time.Date(2026, 12, 23, 3, 2, 0, 0, time.Local)
	runner := &pgmaintenance.Runner{Now: func() time.Time { return fixedNow }, LoadConfig: pgmaintenance.LoadRunnerConfig}

	// Backup starts first: its shared coordination and marker make the runner
	// skip cleanly without launching compaction.
	backupStarted := make(chan struct{})
	releaseBackup := make(chan struct{})
	backupDone := make(chan error, 1)
	go func() {
		backupDone <- (&ServerService{}).withPostgresBackupProtection(func(marker *pgmaintenance.Marker) error {
			if marker == nil {
				return errors.New("enrolled backup did not create a marker")
			}
			close(backupStarted)
			<-releaseBackup
			return nil
		})
	}()
	select {
	case <-backupStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("backup protection did not activate")
	}
	if status := pgmaintenance.InspectMarker(pgmaintenance.BackupMarkerPath()); status.State != pgmaintenance.MarkerActive {
		t.Fatalf("active backup marker = %+v", status)
	}
	backupFirstState, err := runner.Run(ctx)
	if err != nil || backupFirstState.Outcome != pgmaintenance.OutcomeCleanSkip || backupFirstState.Reason != "maintenance_operation_active" {
		t.Fatalf("runner while backup first = %+v, err=%v", backupFirstState, err)
	}
	close(releaseBackup)
	if err := <-backupDone; err != nil {
		t.Fatalf("backup protection work: %v", err)
	}
	if status := pgmaintenance.InspectMarker(pgmaintenance.BackupMarkerPath()); status.State != pgmaintenance.MarkerAbsent {
		t.Fatalf("completed backup marker = %+v", status)
	}

	compactionDir := t.TempDir()
	t.Setenv(pgmaintenance.StateDirEnv, compactionDir)
	t.Setenv(pgmaintenance.BackupMarkerEnv, filepath.Join(compactionDir, "backup.operation"))
	if _, _, err := pgmaintenance.Enroll(ctx, runnerCfg); err != nil {
		t.Fatalf("enroll fresh state: %v", err)
	}
	var probeID int64
	if err := database.GetDB().Raw(`SELECT max(id) FROM public.clients`).Scan(&probeID).Error; err != nil {
		t.Fatal(err)
	}
	writer, err := pgx.Connect(ctx, sourceDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close(context.Background())
	stopWriter := make(chan struct{})
	type writeResult struct {
		last int64
		err  error
	}
	writerDone := make(chan writeResult, 1)
	go func() {
		var last int64
		for {
			select {
			case <-stopWriter:
				writerDone <- writeResult{last: last}
				return
			default:
			}
			last++
			if _, err := writer.Exec(ctx, `UPDATE public.clients SET updated_at = $1 WHERE id = $2`, last, probeID); err != nil {
				writerDone <- writeResult{last: last, err: err}
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	state, err := runner.Run(ctx)
	close(stopWriter)
	writeRes := <-writerDone
	if err != nil || writeRes.err != nil {
		t.Fatalf("runner result = %+v, err=%v, concurrent write err=%v", state, err, writeRes.err)
	}
	if writeRes.last == 0 {
		t.Fatal("concurrent writer did not overlap compaction")
	}
	var finalUpdatedAt int64
	if err := database.GetDB().Raw(`SELECT updated_at FROM public.clients WHERE id = $1`, probeID).Scan(&finalUpdatedAt).Error; err != nil {
		t.Fatal(err)
	}
	if finalUpdatedAt != writeRes.last {
		t.Fatalf("probe updated_at = %d, want last concurrent write %d", finalUpdatedAt, writeRes.last)
	}
	var revisionsAfter, triggerAfter string
	if err := database.GetDB().Raw(`SELECT md5(string_agg(id::text || ':' || snapshot_revision, ',' ORDER BY id))
		FROM public.clients`).Scan(&revisionsAfter).Error; err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().Raw(`SELECT pg_get_triggerdef(oid) FROM pg_trigger
		WHERE tgrelid = 'public.clients'::regclass AND tgname = 'snapshot_revision_clients' AND NOT tgisinternal`).Scan(&triggerAfter).Error; err != nil {
		t.Fatal(err)
	}
	if revisionsAfter != revisionsBefore || triggerAfter != triggerBefore {
		t.Fatalf("snapshot revisions/trigger changed by compaction: revisions before=%s after=%s trigger before=%q after=%q",
			revisionsBefore, revisionsAfter, triggerBefore, triggerAfter)
	}

	// Coordinate markers: backup and restore must refuse while a compaction
	// marker is present, and restore/backup must refuse a stale backup marker.
	compactionMarker, err := pgmaintenance.BeginMarker(pgmaintenance.CompactionMarkerPath(), "compaction", "blocked-op", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (&ServerService{}).exportPostgresDB(); err == nil || !strings.Contains(err.Error(), "maintenance is active") {
		t.Fatalf("backup during compaction marker err = %v, want active refusal", err)
	}
	if _, _, err := beginDatabaseRestore(); !errors.Is(err, ErrDatabaseRestoring) {
		t.Fatalf("restore during compaction marker err = %v, want ErrDatabaseRestoring", err)
	}
	if err := compactionMarker.Complete(); err != nil {
		t.Fatal(err)
	}
	backupMarker, err := pgmaintenance.BeginMarker(pgmaintenance.BackupMarkerPath(), "backup", "blocked-stale", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := backupMarker.File().Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := beginDatabaseRestore(); !errors.Is(err, ErrDatabaseRestoring) {
		t.Fatalf("restore during stale backup marker err = %v, want ErrDatabaseRestoring", err)
	}
	if _, err := (&ServerService{}).exportPostgresDB(); err == nil {
		t.Fatal("backup succeeded despite its own unresolved marker")
	}
	if err := pgmaintenance.ClearStaleMarker(pgmaintenance.BackupMarkerPath()); err != nil {
		t.Fatal(err)
	}

	// Backup after verified successful compaction, then restore on a fresh host DB.
	dump, err := (&ServerService{}).exportPostgresDB()
	if err != nil {
		t.Fatalf("backup after compaction: %v", err)
	}
	if len(dump) == 0 {
		t.Fatal("backup after compaction is empty")
	}
	if status := pgmaintenance.InspectMarker(pgmaintenance.BackupMarkerPath()); status.State != pgmaintenance.MarkerAbsent {
		t.Fatalf("backup marker was left behind: %+v", status)
	}
	destinationDSN := pgThrowawayDatabase(t, adminDSN, "xui_maint_backup_destination")
	openPgPanelDatabase(t, destinationDSN)
	sqliteImportTestCore(t)
	uploadPath := filepath.Join(t.TempDir(), "compact.dump")
	if err := os.WriteFile(uploadPath, dump, 0o600); err != nil {
		t.Fatal(err)
	}
	upload, err := os.Open(uploadPath)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.Close()
	if err := (&ServerService{}).ImportDB(upload, false); err != nil {
		t.Fatalf("restore compacted backup: %v", err)
	}
	var restoredCount int64
	if err := database.GetDB().Table("clients").Count(&restoredCount).Error; err != nil {
		t.Fatal(err)
	}
	if restoredCount != expectedClients {
		t.Fatalf("restored clients = %d, want %d", restoredCount, expectedClients)
	}
	settings, err := (&SettingService{}).GetAllSetting()
	if err != nil {
		t.Fatal(err)
	}
	if settings.PostgresAutoMaintenanceEnabled == nil || *settings.PostgresAutoMaintenanceEnabled {
		t.Fatalf("restored setting remained enabled: %+v", settings.PostgresAutoMaintenanceEnabled)
	}
	var restoredBytes string
	if err := database.GetDB().Raw(`SELECT pg_total_relation_size('public.clients')::text`).Scan(&restoredBytes).Error; err != nil {
		t.Fatal(err)
	}
	if bytesValue, err := strconv.ParseInt(restoredBytes, 10, 64); err != nil || bytesValue >= state.RelationBytesBefore {
		t.Fatalf("restored clients relation bytes = %s, want below pre-compaction %d", restoredBytes, state.RelationBytesBefore)
	}
}
