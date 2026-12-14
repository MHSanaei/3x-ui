package service

import (
	"reflect"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// ClientWriteOrigin identifies who initiated a client write so provenance
// transitions never infer local claims from missing flags or background jobs.
type ClientWriteOrigin uint8

const (
	// ClientWriteOriginInternal covers maintenance jobs (delayed-start, auto-renew,
	// depletion, resets, migrations, move staging) and never claims managed replicas.
	ClientWriteOriginInternal ClientWriteOrigin = iota
	// ClientWriteOriginMasterPush marks an authenticated master-to-node push.
	ClientWriteOriginMasterPush
	// ClientWriteOriginLocalOperator marks an explicit local operator action.
	ClientWriteOriginLocalOperator
	// ClientWriteOriginLocalImport marks an explicit local portable import.
	ClientWriteOriginLocalImport
)

func (s *ClientService) effectiveWriteOrigin() ClientWriteOrigin {
	if s.FromNodeSync {
		return ClientWriteOriginMasterPush
	}
	return s.WriteOrigin
}

func stampNewClientProvenance(rec *model.ClientRecord, origin ClientWriteOrigin, masterGuid string, fromNodeSnapshot bool) {
	if rec == nil || fromNodeSnapshot {
		return
	}
	switch origin {
	case ClientWriteOriginMasterPush:
		if guid := strings.TrimSpace(masterGuid); guid != "" {
			rec.ReplicaOwnerGuid = guid
			rec.ReplicaProvenance = model.ClientReplicaProvenanceMaster
		}
	case ClientWriteOriginLocalImport:
		rec.ReplicaOwnerGuid = ""
		rec.ReplicaProvenance = model.ClientReplicaProvenanceImport
	default:
		rec.ReplicaOwnerGuid = ""
		rec.ReplicaProvenance = model.ClientReplicaProvenanceLocal
	}
}

// transitionExistingClientProvenance updates durable ownership on an existing
// client row using explicit origin and target scope; untouched full-sync rows keep ownership.
func transitionExistingClientProvenance(
	row *model.ClientRecord,
	before model.ClientRecord,
	origin ClientWriteOrigin,
	masterGuid string,
	fromNodeSnapshot bool,
	targeted bool,
	newlyAttached bool,
) {
	if row == nil || fromNodeSnapshot || row.ReplicaOwnerGuid == "" {
		return
	}
	switch origin {
	case ClientWriteOriginMasterPush:
		if guid := strings.TrimSpace(masterGuid); guid != "" && row.ReplicaOwnerGuid != guid {
			row.ReplicaOwnerGuid = ""
			row.ReplicaProvenance = model.ClientReplicaProvenanceShared
		}
	case ClientWriteOriginLocalOperator:
		if targeted || newlyAttached || !clientRecordFieldsEqual(row, &before) {
			row.ReplicaOwnerGuid = ""
			row.ReplicaProvenance = model.ClientReplicaProvenanceLocalClaimed
		}
	}
}

func clientRecordFieldsEqual(a, b *model.ClientRecord) bool {
	ca, cb := *a, *b
	ca.UpdatedAt, cb.UpdatedAt = 0, 0
	ca.SnapshotRevision, cb.SnapshotRevision = "", ""
	ca.ReplicaOwnerGuid, cb.ReplicaOwnerGuid = "", ""
	ca.ReplicaProvenance, cb.ReplicaProvenance = "", ""
	return reflect.DeepEqual(ca, cb)
}
