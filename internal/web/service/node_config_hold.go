package service

import (
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// nodeConfigHold is what a full reconcile pass could not settle. The node stays pending for it,
// while everything outside it is as current as after a clean pass.
type nodeConfigHold struct {
	dirtyAt    int64
	generation uint64
	// inbounds are the panel's inbounds the node has not taken.
	inbounds map[int]struct{}
}

func (h *nodeConfigHold) covers(row model.Node) bool {
	return h != nil && h.dirtyAt == row.ConfigDirtyAt && h.generation == database.ConnectionGeneration()
}

// nodeConfigHeldError carries the hold of a pass that reached every inbound and failed on some.
type nodeConfigHeldError struct {
	hold  *nodeConfigHold
	cause error
}

func (e *nodeConfigHeldError) Error() string { return e.cause.Error() }
func (e *nodeConfigHeldError) Unwrap() error { return e.cause }

// NodeConfigHeld reports a pass that settled everything but the inbounds named in err.
func NodeConfigHeld(err error) bool {
	var held *nodeConfigHeldError
	return errors.As(err, &held)
}

// heldInbounds lists the inbounds whose node copy must not overwrite the panel's.
func (a *NodeSnapshotAuthority) heldInbounds(row model.Node) map[int]struct{} {
	if a == nil || a.phase == nil || !row.ConfigDirty || !a.phase.hold.covers(row) {
		return nil
	}
	return a.phase.hold.inbounds
}
