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

// AcquirePanelHostGuard participates only for the configured local endpoint.
// Close the descriptor without an explicit unlock so inherited copies protect
// a child that outlives the panel.
func AcquirePanelHostGuard(ctx context.Context, dsn string) (*os.File, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || (!IsSocketHost(cfg.Host) && !isLocalPostgresHost(cfg.Host)) {
		return nil, nil
	}
	e, enrolled := ReadEnrollment(EnrollmentPath())
	if enrolled != nil {
		if _, err := os.Lstat(hostLockPath(cfg.Host, int(cfg.Port), cfg.Database)); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, ErrRecoveryRequired
	}
	if e.Database != cfg.Database || int(cfg.Port) != e.Port {
		return nil, nil
	}
	if !sameHost(cfg.Host, e.Host) {
		matching, err := matchesHostAlias(ctx, cfg, e)
		if err != nil || !matching {
			return nil, err
		}
	}
	f, err := acquireHostLock(ctx, hostLockPath(e.Host, e.Port, e.Database), false)
	if err != nil {
		return nil, err
	}
	if err := CheckNoActiveMarkers(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// ActivePanelCompaction restricts startup's longer wait to a matching live run.
// A different socket or loopback spelling can still address the same cluster.
func matchesHostAlias(ctx context.Context, cfg *pgx.ConnConfig, e Enrollment) (bool, error) {
	cfg.RuntimeParams["search_path"] = "pg_catalog, pg_temp"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	var oid uint32
	if err := conn.QueryRow(ctx, "SELECT oid FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database()").Scan(&oid); err != nil || oid != e.DatabaseOID {
		return false, err
	}
	var systemID string
	if err := conn.QueryRow(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&systemID); err != nil {
		return false, err
	}
	return systemID == e.SystemIdentifier, nil
}

func matchesPanelEndpoint(dsn string, e Enrollment) bool {
	cfg, err := pgx.ParseConfig(dsn)
	return err == nil && e.Database == cfg.Database && sameHost(cfg.Host, e.Host) && e.Port == int(cfg.Port)
}

func ActivePanelCompaction(dsn string) bool {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return false
	}
	e, err := ReadEnrollment(EnrollmentPath())
	if err != nil || e.Database != cfg.Database || !sameHost(cfg.Host, e.Host) || e.Port != int(cfg.Port) {
		return false
	}
	status := InspectMarker(CompactionMarkerPath())
	return status.State == MarkerActive && status.Info.Target == TargetKey(e)
}
