package service

import (
	"context"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/pgmaintenance"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// withPostgresBackupProtection holds shared maintenance and backup locks around
// one participating PostgreSQL backup execution.
func (s *ServerService) withPostgresBackupProtection(work func() error) error {
	if config.GetDBKind() != database.DialectPostgres {
		return work()
	}
	endWork, admitted := BeginDatabaseWork()
	if !admitted {
		return ErrDatabaseRestoring
	}
	defer endWork()
	if err := pgmaintenance.CheckNoActiveMarkers(); err != nil {
		return common.NewErrorf("PostgreSQL maintenance is active or requires recovery: %v", err)
	}
	lockCtx, cancel := context.WithTimeout(context.Background(), database.MaintenanceWait)
	coordination, err := database.AcquirePostgresCoordination(lockCtx, config.GetDBDSN(), false)
	cancel()
	if err != nil {
		return common.NewErrorf("PostgreSQL backup coordination failed: %v", err)
	}
	defer coordination.Close()
	return work()
}
