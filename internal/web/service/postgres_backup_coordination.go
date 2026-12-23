package service

import (
	"context"
	"os"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// withPostgresBackupProtection holds shared maintenance and backup locks and a
// durable operation marker around one participating PostgreSQL backup execution.
func (s *ServerService) withPostgresBackupProtection(work func(*pgmaintenance.Marker) error) error {
	if config.GetDBKind() != database.DialectPostgres {
		return work(nil)
	}
	endWork, admitted := BeginDatabaseWork()
	if !admitted {
		return ErrDatabaseRestoring
	}
	defer endWork()
	_, enrollErr := os.Stat(pgmaintenance.EnrollmentPath())
	enrolled := enrollErr == nil
	if enrolled {
		if err := pgmaintenance.CheckNoActiveMarkers(); err != nil {
			return common.NewErrorf("PostgreSQL maintenance is active or requires recovery: %v", err)
		}
	}
	lockCtx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	coordination, err := database.AcquirePostgresCoordination(lockCtx, config.GetDBDSN(), false)
	cancel()
	if err != nil {
		return common.NewErrorf("PostgreSQL backup coordination failed: %v", err)
	}
	defer coordination.Close()
	if !enrolled {
		return work(nil)
	}
	marker, err := pgmaintenance.BeginMarker(pgmaintenance.BackupMarkerPath(), "backup", uuid.NewString(), pgmaintenance.TargetTable)
	if err != nil {
		return common.NewErrorf("PostgreSQL backup marker failed: %v", err)
	}
	defer func() { _ = marker.Complete() }()
	return work(marker)
}
