package pgmaintenance

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func hostLockPath(host string, port int, database string) string {
	if !IsSocketHost(host) {
		host = strings.ToLower(host)
	}
	key := sha256.Sum256([]byte(host + "\x00" + strconv.Itoa(port) + "\x00" + database))
	return filepath.Join(StateDir(), fmt.Sprintf("operations-%x.lock", key))
}

// Only enrollment creates the file. The inode survives uninstall and recovery.
func provisionHostLock(e Enrollment) error {
	path := hostLockPath(e.Host, e.Port, e.Database)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return checkRegularTarget(path)
	}
	if err != nil {
		return err
	}
	return errors.Join(f.Chmod(0o644), f.Close())
}

// createHostLockExclusive creates and exclusively locks a brand-new host lock inode.
// It fails if the file already exists so a failed first enrollment never unlinks an existing inode.
func createHostLockExclusive(ctx context.Context, e Enrollment, uid, gid int) (*os.File, error) {
	path := hostLockPath(e.Host, e.Port, e.Database)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	if uid >= 0 && gid >= 0 {
		if chownErr := f.Chown(uid, gid); chownErr != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return nil, chownErr
		}
	}
	if err := errors.Join(f.Chmod(0o644), f.Close()); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	lock, err := acquireHostLock(ctx, path, true)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	return lock, nil
}

func acquireHostLock(ctx context.Context, path string, exclusive bool) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, ErrRecoveryRequired
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		_ = f.Close()
		return nil, ErrRecoveryRequired
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if acquired, err := tryHostFlock(f, exclusive); err != nil {
			_ = f.Close()
			return nil, err
		} else if acquired {
			return f, nil
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, errors.Join(ErrMaintenanceActive, ctx.Err())
		case <-ticker.C:
		}
	}
}

// AcquirePanelHostGuard participates only for the verified local target.
// Close without unlocking so inherited descriptors protect a surviving child.
func AcquirePanelHostGuard(ctx context.Context, dsn string) (*os.File, error) {
	e, _, err := resolvePanelTarget(ctx, dsn)
	if err != nil || e.Database == "" {
		return nil, err
	}
	f, err := acquireHostLock(ctx, hostLockPath(e.Host, e.Port, e.Database), false)
	if err != nil {
		return nil, err
	}
	// Re-read under the stable lock. A runner can complete while we wait.
	marker := InspectMarker(CompactionMarkerPath())
	if marker.State != MarkerAbsent && (marker.State == MarkerCorrupt || !validPanelTargetKey(marker.Info.Target) || marker.Info.Target == TargetKey(e)) {
		_ = f.Close()
		return nil, ErrMaintenanceActive
	}
	return f, nil
}

// resolvePanelTarget verifies identity even when the DSN spelling matches.
// Missing enrollment does not invalidate an unresolved operation marker.
func resolvePanelTarget(ctx context.Context, dsn string) (Enrollment, MarkerStatus, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || (!IsSocketHost(cfg.Host) && !isLocalPostgresHost(cfg.Host)) {
		return Enrollment{}, MarkerStatus{}, nil
	}
	e, enrollmentErr := ReadEnrollment(EnrollmentPath())
	marker := InspectMarker(CompactionMarkerPath())
	if enrollmentErr != nil && marker.State == MarkerAbsent {
		if _, err := os.Lstat(hostLockPath(cfg.Host, int(cfg.Port), cfg.Database)); errors.Is(err, os.ErrNotExist) {
			return Enrollment{}, MarkerStatus{}, nil
		}
		return Enrollment{}, marker, ErrRecoveryRequired
	}
	enrolledKey := ""
	if enrollmentErr == nil {
		enrolledKey = TargetKey(e)
		if marker.State == MarkerAbsent && (e.Database != cfg.Database || int(cfg.Port) != e.Port) {
			return Enrollment{}, MarkerStatus{}, nil
		}
	}

	unknownMarker := marker.State == MarkerCorrupt || (marker.State != MarkerAbsent && !validPanelTargetKey(marker.Info.Target))
	if unknownMarker && enrollmentErr != nil {
		return Enrollment{}, marker, ErrRecoveryRequired
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	matchesEnrollment, matchesMarker, err := verifyPanelIdentity(ctx, cfg, enrolledKey, marker.Info.Target)
	if err != nil {
		return Enrollment{}, marker, fmt.Errorf("verify local PostgreSQL maintenance target: %w", errors.Join(ErrRecoveryRequired, ErrMaintenanceActive, ctx.Err()))
	}
	if matchesMarker && !matchesEnrollment {
		return Enrollment{}, marker, ErrRecoveryRequired
	}
	if !matchesEnrollment {
		return Enrollment{}, MarkerStatus{}, nil
	}
	if !matchesMarker && !unknownMarker {
		marker = MarkerStatus{}
	}
	return e, marker, nil
}

func validPanelTargetKey(key string) bool {
	system, database, ok := strings.Cut(key, ":")
	systemID, systemErr := strconv.ParseUint(system, 10, 64)
	databaseOID, oidErr := strconv.ParseUint(database, 10, 32)
	return ok && systemErr == nil && oidErr == nil && systemID != 0 && databaseOID != 0
}

func verifyPanelIdentity(ctx context.Context, cfg *pgx.ConnConfig, enrolledKey, markerKey string) (bool, bool, error) {
	cfg.RuntimeParams["search_path"] = "pg_catalog, pg_temp"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "3D000" {
			return false, false, nil // The named database does not exist.
		}
		return false, false, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	var oid uint32
	if err := conn.QueryRow(ctx, "SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database()").Scan(&oid); err != nil {
		return false, false, err
	}
	suffix := ":" + strconv.FormatUint(uint64(oid), 10)
	if !strings.HasSuffix(enrolledKey, suffix) && !strings.HasSuffix(markerKey, suffix) {
		return false, false, nil
	}
	var systemID string
	if err := conn.QueryRow(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&systemID); err != nil {
		return false, false, err
	}
	key := systemID + suffix
	return key == enrolledKey, key == markerKey, nil
}

// ActivePanelCompaction extends startup's wait only for a verified live run.
func ActivePanelCompaction(dsn string) bool {
	if InspectMarker(CompactionMarkerPath()).State != MarkerActive {
		return false
	}
	e, marker, err := resolvePanelTarget(context.Background(), dsn)
	return err == nil && e.Database != "" && marker.State == MarkerActive
}
