package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

// MasterGuidProvider returns the local panel's stable panelGuid for tagging
// master-to-node push requests without forcing runtime to import service.
type MasterGuidProvider func() string

var (
	masterGuidMu       sync.RWMutex
	masterGuidProvider MasterGuidProvider
)

// SetMasterGuidProvider installs the provider used to attach X-3x-Master-Guid
// to outbound master-to-node requests. Passing nil clears it.
func SetMasterGuidProvider(p MasterGuidProvider) {
	masterGuidMu.Lock()
	defer masterGuidMu.Unlock()
	masterGuidProvider = p
}

func currentMasterGuid() string {
	masterGuidMu.RLock()
	p := masterGuidProvider
	masterGuidMu.RUnlock()
	if p != nil {
		if guid := strings.TrimSpace(p()); guid != "" {
			return guid
		}
	}
	db := database.GetDB()
	if db == nil {
		return ""
	}
	var setting model.Setting
	if err := db.Select("value").Where("key = ?", "panelGuid").Take(&setting).Error; err != nil {
		return ""
	}
	return strings.TrimSpace(setting.Value)
}

// ErrReplicaRetireUnsupported reports that the peer does not advertise
// conditional replica retirement and must not receive an unbound delete fallback.
var ErrReplicaRetireUnsupported = errors.New("receiver does not support conditional replica retirement; upgrade the node before cleanup")

// ReplicaRetireConflict reports a typed non-destructive retention conflict from the receiver.
type ReplicaRetireConflict string

const (
	ReplicaConflictOriginalUnknown  ReplicaRetireConflict = "original_identity_unavailable"
	ReplicaConflictMasterRequired   ReplicaRetireConflict = "master_guid_required"
	ReplicaConflictNotOwned         ReplicaRetireConflict = "replica_not_owned"
	ReplicaConflictOwnerMismatch    ReplicaRetireConflict = "replica_owner_mismatch"
	ReplicaConflictIdentityMismatch ReplicaRetireConflict = "replica_identity_mismatch"
	ReplicaConflictHasMemberships   ReplicaRetireConflict = "replica_has_memberships"
	ReplicaConflictChildConflict    ReplicaRetireConflict = "child_replica_conflict"
)

func (c ReplicaRetireConflict) Error() string {
	switch c {
	case ReplicaConflictOriginalUnknown:
		return "original client identity unavailable; replica retained"
	case ReplicaConflictMasterRequired:
		return "master identity missing or mismatched; replica retained"
	case ReplicaConflictNotOwned:
		return "receiver client is not proven master-owned; replica retained"
	case ReplicaConflictOwnerMismatch:
		return "receiver client is owned by another master; replica retained"
	case ReplicaConflictIdentityMismatch:
		return "receiver client identity differs from original replica; replica retained"
	case ReplicaConflictHasMemberships:
		return "receiver client still has active inbound memberships; replica retained"
	case ReplicaConflictChildConflict:
		return "downstream child node reported a replica conflict; retained for review"
	default:
		return "receiver retained client due to conditional retirement conflict"
	}
}

func knownReplicaRetireConflict(raw string) (ReplicaRetireConflict, bool) {
	switch c := ReplicaRetireConflict(raw); c {
	case ReplicaConflictOriginalUnknown,
		ReplicaConflictMasterRequired,
		ReplicaConflictNotOwned,
		ReplicaConflictOwnerMismatch,
		ReplicaConflictIdentityMismatch,
		ReplicaConflictHasMemberships,
		ReplicaConflictChildConflict:
		return c, true
	default:
		return "", false
	}
}

type RetireReplicaRequest struct {
	Email      string `json:"email"`
	Identity   string `json:"identity"`
	MasterGuid string `json:"masterGuid"`
}

// SupportsConditionalReplicaRetire checks whether the remote peer supports
// conditional replica retirement without falling back to unbound deletion.
func (r *Remote) SupportsConditionalReplicaRetire(ctx context.Context, recheckLegacy bool) (bool, error) {
	supported, err := r.nodeSupports(ctx, wirecodec.CapConditionalReplicaRetire)
	if err != nil || supported || !recheckLegacy {
		return supported, err
	}
	if _, err := r.loadInboundCatalog(ctx, nil); err != nil {
		return false, err
	}
	return r.nodeSupports(ctx, wirecodec.CapConditionalReplicaRetire)
}

// RetireManagedReplica asks a capable peer to conditionally retire an unattached
// master-owned replica matching the frozen original identity and master GUID.
func (r *Remote) RetireManagedReplica(ctx context.Context, req RetireReplicaRequest) (ClientApplyResult, error) {
	if req.Email == "" {
		return ClientApplyResult{}, nil
	}
	var body any = req
	if r.nodeSupportsProtobuf() {
		body = &nodepb.RetireReplicaRequest{
			Email:      req.Email,
			Identity:   req.Identity,
			MasterGuid: req.MasterGuid,
		}
	}
	env, err := r.do(ctx, http.MethodPost, "panel/api/clients/retireReplica", body)
	r.forgetPushedClient(req.Email)
	if err != nil {
		var httpErr *remoteHTTPError
		if errors.As(err, &httpErr) && (httpErr.code == http.StatusNotFound || httpErr.code == http.StatusMethodNotAllowed) {
			r.mu.Lock()
			r.nodeCaps = nil
			r.supportsProtobuf = false
			r.mu.Unlock()
			return ClientApplyResult{}, ErrReplicaRetireUnsupported
		}
		if env != nil && !slices.Contains(env.caps, wirecodec.CapConditionalReplicaRetire) {
			return ClientApplyResult{}, ErrReplicaRetireUnsupported
		}
		if env != nil {
			var outcome, conflictStr string
			if env.pb != nil {
				if pbRes := env.pb.GetRetireReplica(); pbRes != nil {
					outcome, conflictStr = pbRes.RetireOutcome, pbRes.RetireConflict
				}
			} else if len(env.Obj) != 0 {
				var result struct {
					Outcome  string `json:"retireOutcome"`
					Conflict string `json:"retireConflict"`
				}
				if json.Unmarshal(env.Obj, &result) == nil {
					outcome, conflictStr = result.Outcome, result.Conflict
				}
			}
			if outcome == "conflict" {
				if conflict, ok := knownReplicaRetireConflict(conflictStr); ok {
					return ClientApplyResult{}, conflict
				}
			}
		}
		return ClientApplyResult{}, err
	}
	if !slices.Contains(env.caps, wirecodec.CapConditionalReplicaRetire) {
		return ClientApplyResult{}, ErrReplicaRetireUnsupported
	}
	var result struct {
		NodePending bool                `json:"nodePending"`
		Outcome     string              `json:"retireOutcome"`
		Reason      DeletePendingReason `json:"retirePendingReason"`
		Conflict    string              `json:"retireConflict"`
	}
	if env.pb != nil {
		if pbRes := env.pb.GetRetireReplica(); pbRes != nil {
			result.NodePending = pbRes.NodePending
			result.Outcome = pbRes.RetireOutcome
			result.Reason = DeletePendingReason(pbRes.RetirePendingReason)
			result.Conflict = pbRes.RetireConflict
		}
	} else if len(env.Obj) != 0 {
		if err := json.Unmarshal(env.Obj, &result); err != nil {
			return ClientApplyResult{}, fmt.Errorf("decode replica retirement result: %w", err)
		}
	}
	switch result.Outcome {
	case "pending":
		return ClientApplyResult{DownstreamPending: true, DeletePendingReason: result.Reason}, nil
	case "conflict":
		if conflict, ok := knownReplicaRetireConflict(result.Conflict); ok {
			return ClientApplyResult{}, conflict
		}
		return ClientApplyResult{}, errors.New("invalid node replica retirement conflict")
	case "applied", "verified_absent":
		if !result.NodePending {
			return ClientApplyResult{}, nil
		}
	}
	return ClientApplyResult{}, errors.New("invalid node replica retirement outcome")
}
