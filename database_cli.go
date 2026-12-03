package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func openPanelDatabase() (*database.MaintenanceLease, error) {
	lease, err := database.AcquireStartupMaintenance(context.Background())
	if err != nil {
		return nil, err
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		return nil, errors.Join(err, database.CloseDB(), lease.Close())
	}
	return lease, nil
}

func recoverPendingPostgresRestore() error {
	if config.GetDBKind() != database.DialectPostgres {
		return nil
	}
	pending, err := database.PostgresRestorePending()
	if err != nil || !pending {
		return err
	}
	if err := (&service.InboundService{}).MigrateDB(); err != nil {
		return fmt.Errorf("retry pending PostgreSQL restore migration: %w", err)
	}
	return database.ClearPostgresRestorePending()
}

func closePanelDatabase(lease *database.MaintenanceLease) {
	if err := errors.Join(database.CloseDB(), lease.Close()); err != nil {
		log.Printf("close database: %v", err)
	}
}

// Routine CLI commands can use an already initialized database while a panel is running.
func openCLIWorkingDatabase() (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	lease, err := database.TryConfiguredMaintenance(ctx, true)
	cancel()
	if err == nil {
		err = database.InitDB(config.GetDBPath())
		if err == nil {
			err = recoverPendingPostgresRestore()
		}
	} else if errors.Is(err, database.ErrMaintenanceBusy) {
		wait, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
		defer cancel()
		lease, err = database.AcquireConfiguredMaintenance(wait, false)
		if err == nil {
			if config.GetDBKind() == database.DialectPostgres {
				var pending bool
				pending, err = database.PostgresRestorePending()
				if pending {
					err = errors.New("PostgreSQL restore migration is pending")
				}
			}
			if err == nil {
				err = database.OpenInitializedDB(config.GetDBPath())
			}
		}
	}
	if err != nil {
		if lease != nil {
			err = errors.Join(err, database.CloseDB(), lease.Close())
		}
		return nil, err
	}
	return func() { closePanelDatabase(lease) }, nil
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
		lease, err := database.AcquirePostgresMaintenance(ctx, dsn, true)
		if err != nil {
			return fmt.Errorf("lock migration target: %w", err)
		}
		defer lease.Close()
		return database.MigrateData(src, dsn)
	})
}
