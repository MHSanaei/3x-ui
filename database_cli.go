package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
)

func openPanelDatabase() (*database.MaintenanceLease, error) {
	ctx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	defer cancel()
	lease, err := database.AcquireConfiguredMaintenance(ctx, true)
	if err != nil {
		return nil, err
	}
	if err := database.InitDB(config.GetDBPath()); err != nil {
		return nil, errors.Join(err, database.CloseDB(), lease.Close())
	}
	return lease, nil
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
	} else if errors.Is(err, database.ErrMaintenanceBusy) {
		wait, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
		defer cancel()
		lease, err = database.AcquireConfiguredMaintenance(wait, false)
		if err == nil {
			err = database.OpenInitializedDB(config.GetDBPath())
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
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ping, cancel := context.WithTimeout(ctx, database.MaintenanceWait)
			err := lease.CheckRuntimeConnection(ping)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Fatalf("database maintenance lease lost: %v", err)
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
