package service

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

const nodeAccountingAttempts = 3

var ErrStaleNodeAccountingSnapshot = errors.New("node accounting authority changed during retry")

type nodeAccountingReplay struct {
	retrying          bool
	checked           bool
	master, lifecycle string
	dirty             bool
	dirtyAt           int64
	owedResets        map[string]model.NodePendingReset
	renewedEmails     []string
}

type nodeAccountingConflict struct{ cause error }

func (e *nodeAccountingConflict) Error() string { return e.cause.Error() }
func (e *nodeAccountingConflict) Unwrap() error { return e.cause }

func isNodeSerializationFailure(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40001"
}

func nodeAccountingCommitError(dialect string, err error) error {
	// Retry only an explicit server rejection; a transport error can hide a commit.
	//nolint:errorlint // A wrapped error does not establish the COMMIT outcome.
	if pgErr, ok := err.(*pgconn.PgError); ok && dialect == database.DialectPostgres && pgErr.Code == "40001" {
		return &nodeAccountingConflict{cause: err}
	}
	return err
}

func cloneNodeAccountingInput(snap *runtime.TrafficSnapshot) *runtime.TrafficSnapshot {
	if snap == nil {
		return nil
	}
	// The merge remaps inbound slots and settings in place. The nested payloads are read only.
	next := *snap
	next.Inbounds = make([]*model.Inbound, len(snap.Inbounds))
	for i, inbound := range snap.Inbounds {
		if inbound != nil {
			other := *inbound
			next.Inbounds[i] = &other
		}
	}
	return &next
}

func publishNodeAccountingInput(snap, merged *runtime.TrafficSnapshot) {
	// Keep existing inbound references while publishing committed filtering and settings.
	for i, inbound := range merged.Inbounds {
		if inbound == nil {
			snap.Inbounds[i] = nil
		} else {
			*snap.Inbounds[i] = *inbound
		}
	}
	merged.Inbounds = snap.Inbounds
	*snap = *merged
}
