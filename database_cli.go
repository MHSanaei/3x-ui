package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func openPanelDatabase(finish func(*gorm.DB) error) (*database.MaintenanceLease, error) {
	if config.GetDBKind() == database.DialectPostgres {
		ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
		defer cancel()
		hostLock, err := pgmaintenance.AcquirePanelHostGuard(ctx, config.GetDBDSN())
		if err != nil {
			return nil, err
		}
		if hostLock != nil {
			defer hostLock.Close()
		}
	}
	lease, err := database.AcquireStartupMaintenance(context.Background())
	if err != nil {
		return nil, err
	}
	if err := lease.InitDB(config.GetDBPath(), finish); err != nil {
		return nil, errors.Join(err, database.CloseDB(), lease.Close())
	}
	return lease, nil
}

var (
	startupMaintenanceWait  = 35 * time.Minute
	startupMaintenanceRetry = 5 * time.Second
)

func openPanelDatabaseForStartup(finish func(*gorm.DB) error) (*database.MaintenanceLease, error) {
	deadline := time.Now().Add(startupMaintenanceWait)
	for {
		lease, err := openPanelDatabase(finish)
		if err == nil || config.GetDBKind() != database.DialectPostgres ||
			(!errors.Is(err, database.ErrMaintenanceBusy) && !errors.Is(err, pgmaintenance.ErrMaintenanceActive)) ||
			!pgmaintenance.ActivePanelCompaction(config.GetDBDSN()) || time.Now().After(deadline) {
			return lease, err
		}
		log.Printf("database startup waiting for PostgreSQL maintenance lease: %v", err)
		time.Sleep(startupMaintenanceRetry)
	}
}

func recoverPendingPostgresRestore(db *gorm.DB) error {
	if db.Name() != database.DialectPostgres {
		return nil
	}
	pending, err := database.PendingPostgresRestoreForSchema(db)
	if err != nil || !pending {
		return err
	}
	if err := (&service.InboundService{}).MigrateDBOn(db); err != nil {
		return fmt.Errorf("retry pending PostgreSQL restore migration: %w", err)
	}
	if err := service.DisablePostgresAutoMaintenanceOn(db); err != nil {
		return fmt.Errorf("disable automatic maintenance after pending restore: %w", err)
	}
	return database.ClearPostgresRestorePending(db)
}

func closePanelDatabase(lease *database.MaintenanceLease) {
	if err := errors.Join(database.CloseDB(), lease.Close()); err != nil {
		log.Printf("close database: %v", err)
	}
}

// Routine CLI commands can use an already initialized database while a panel is running.
func withCLIWorkingDatabase(work func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	var hostLock *os.File
	var lease *database.MaintenanceLease
	var err error
	if config.GetDBKind() == database.DialectPostgres {
		hostLock, err = pgmaintenance.AcquirePanelHostGuard(ctx, config.GetDBDSN())
	}
	if err == nil {
		lease, err = database.TryConfiguredMaintenance(ctx, true)
	}
	cancel()
	if err == nil {
		err = lease.InitDB(config.GetDBPath(), recoverPendingPostgresRestore)
		if hostLock != nil {
			err = errors.Join(err, hostLock.Close())
			hostLock = nil
		}
	} else if errors.Is(err, database.ErrMaintenanceBusy) ||
		(errors.Is(err, pgmaintenance.ErrMaintenanceActive) && pgmaintenance.ActivePanelCompaction(config.GetDBDSN())) {
		if hostLock != nil {
			_ = hostLock.Close()
			hostLock = nil
		}
		wait, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
		defer cancel()
		lease, err = database.AcquireConfiguredMaintenance(wait, false)
		if err == nil {
			log.Printf("database maintenance: pid=%d database is in use by another process (normally the running panel); using shared access", os.Getpid())
			err = database.OpenInitializedDB(config.GetDBPath())
		}
	}
	if err != nil {
		if hostLock != nil {
			err = errors.Join(err, hostLock.Close())
		}
		if lease != nil {
			err = errors.Join(err, database.CloseDB(), lease.Close())
		}
		return err
	}
	defer closePanelDatabase(lease)
	return lease.RunCLIWork(work)
}

func watchPanelDatabaseLease(ctx context.Context, lease *database.MaintenanceLease) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	outage := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ping, cancel := context.WithTimeout(ctx, database.MaintenanceWait)
			err := lease.CheckRuntimeConnection(ping)
			cancel()
			if err != nil && ctx.Err() == nil {
				if !outage {
					log.Printf("PostgreSQL maintenance lease lost; database work paused: %v", err)
					outage = true
				}
				retry, cancelRetry := context.WithTimeout(ctx, database.MaintenanceWait)
				err = lease.RecoverRuntimeConnection(retry)
				cancelRetry()
			}
			if err == nil && outage {
				log.Print("PostgreSQL maintenance lease recovered")
				outage = false
			}
		}
	}
}

func withSQLiteMaintenance(path string, exclusive bool, work func() error) error {
	ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	defer cancel()
	lease, err := database.AcquireSQLiteMaintenance(ctx, path, exclusive)
	if err != nil {
		return err
	}
	defer lease.Close()
	return work()
}

func migrateDatabaseFile(src, dsn string) error {
	// MigrateData reads each source table independently; keep the source
	// unchanged until the destination finishes importing the whole database.
	return withSQLiteMaintenance(src, true, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
		defer cancel()
		hostLock, err := pgmaintenance.AcquirePanelHostGuard(ctx, dsn)
		if err != nil {
			return fmt.Errorf("lock migration host: %w", err)
		}
		if hostLock != nil {
			defer hostLock.Close()
		}
		lease, err := database.AcquirePostgresMaintenance(ctx, dsn, true)
		if err != nil {
			return fmt.Errorf("lock migration target: %w", err)
		}
		defer lease.Close()
		if hostLock != nil {
			if err := pgmaintenance.CheckNoActiveMarkers(); err != nil {
				return fmt.Errorf("PostgreSQL maintenance is active or requires recovery: %w", err)
			}
		}
		return lease.MigrateData(src, dsn)
	})
}
