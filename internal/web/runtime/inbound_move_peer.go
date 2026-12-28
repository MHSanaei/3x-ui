package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	InboundMovePeerPath    = "/panel/api/inboundMovePeer"
	InboundMovePeerVersion = 2
)

var (
	ErrInboundMovePeerConflict    = errors.New("inbound move peer reply did not match the requested binding")
	ErrInboundMovePeerTLS         = errors.New("inbound moves require a verified HTTPS node connection")
	ErrInboundMovePeerUnsupported = errors.New("inbound move peer does not expose the required protocol")
	ErrInboundMovePeerNoReceipt   = errors.New("inbound move participant receipt is missing")
)

type InboundMovePeerIdentity struct {
	Version     int    `json:"version"`
	GUID        string `json:"guid"`
	Incarnation string `json:"incarnation"`
}

// InboundMovePeerRequest identifies a previously enrolled peer and a single
// receipt. Authentication data always comes from the transport.
type InboundMovePeerRequest struct {
	Peer                   InboundMovePeerIdentity  `json:"peer"`
	CoordinatorGUID        string                   `json:"coordinatorGuid"`
	CoordinatorIncarnation string                   `json:"coordinatorIncarnation"`
	OperationID            string                   `json:"operationId"`
	Epoch                  int64                    `json:"epoch"`
	InboundID              int                      `json:"inboundId"`
	Role                   string                   `json:"role"`
	Resource               string                   `json:"resource"`
	SnapshotDigest         string                   `json:"snapshotDigest"`
	KeepDisabled           bool                     `json:"keepDisabled"`
	Step                   string                   `json:"step,omitempty"`
	RequestDigest          string                   `json:"requestDigest,omitempty"`
	Stage                  json.RawMessage          `json:"stage,omitempty"`
	ExpectedLocalID        int                      `json:"expectedLocalId,omitempty"`
	RecoverRuntime         bool                     `json:"recoverRuntime,omitempty"`
	AllowUnreservedAbort   bool                     `json:"allowUnreservedAbort,omitempty"`
	Rebind                 *inboundmove.RebindProof `json:"rebind,omitempty"`
}

type InboundMovePeerStatus struct {
	Peer           InboundMovePeerIdentity `json:"peer"`
	OperationID    string                  `json:"operationId"`
	Epoch          int64                   `json:"epoch"`
	InboundID      int                     `json:"inboundId"`
	Role           string                  `json:"role"`
	Resource       string                  `json:"resource"`
	SnapshotDigest string                  `json:"snapshotDigest"`
	KeepDisabled   bool                    `json:"keepDisabled"`
	Step           string                  `json:"step,omitempty"`
	RequestDigest  string                  `json:"requestDigest,omitempty"`
	EvidenceDigest string                  `json:"evidenceDigest,omitempty"`
	Active         bool                    `json:"active"`
	LocalInboundID int                     `json:"localInboundId,omitempty"`
}

type InboundMovePeerRecoveryRequest struct {
	Peer            InboundMovePeerIdentity `json:"peer"`
	CoordinatorGUID string                  `json:"coordinatorGuid"`
	InboundID       int                     `json:"inboundId"`
}

type InboundMovePeerRecoveryStatus struct {
	Peer     InboundMovePeerIdentity          `json:"peer"`
	Evidence inboundmove.PeerRecoveryEvidence `json:"evidence"`
}

func (r *Remote) ReadInboundMoveRecovery(ctx context.Context, req InboundMovePeerRecoveryRequest) (InboundMovePeerRecoveryStatus, error) {
	var status InboundMovePeerRecoveryStatus
	if err := r.requireMovePeerTLS(); err != nil {
		return status, err
	}
	if req.Peer.Version != InboundMovePeerVersion || req.Peer.GUID == "" || req.Peer.GUID != r.node.Guid {
		return status, ErrInboundMovePeerConflict
	}
	var body any = req
	if r.nodeSupportsProtobuf() {
		body = MovePeerRecoveryRequestToProto(req)
	}
	env, err := r.doRequest(ctx, http.MethodPost, InboundMovePeerPath+"/recoveryStatus", body, true)
	if err != nil {
		return status, err
	}
	if env.pb != nil {
		pbStatus := env.pb.GetMovePeerRecovery()
		if pbStatus == nil {
			return InboundMovePeerRecoveryStatus{}, ErrInboundMovePeerConflict
		}
		status = MovePeerRecoveryStatusFromProto(pbStatus)
	} else if err := json.Unmarshal(env.Obj, &status); err != nil {
		return InboundMovePeerRecoveryStatus{}, ErrInboundMovePeerConflict
	}
	if status.Peer != req.Peer ||
		status.Evidence.CoordinatorGUID != req.CoordinatorGUID || status.Evidence.InboundID != req.InboundID {
		return InboundMovePeerRecoveryStatus{}, ErrInboundMovePeerConflict
	}
	return status, nil
}

func (r *Remote) IdentifyInboundMovePeer(ctx context.Context) (InboundMovePeerIdentity, error) {
	var peer InboundMovePeerIdentity
	if err := r.requireMovePeerTLS(); err != nil {
		return peer, err
	}
	env, err := r.doRequest(ctx, http.MethodGet, InboundMovePeerPath+"/identity", nil, true)
	if err != nil {
		var status *remoteHTTPError
		if errors.As(err, &status) && (status.code == http.StatusNotFound || status.code == http.StatusMethodNotAllowed) {
			return peer, ErrInboundMovePeerUnsupported
		}
		return peer, err
	}
	if env.pb != nil {
		pbPeer := env.pb.GetMovePeerIdentity()
		if pbPeer == nil {
			return InboundMovePeerIdentity{}, ErrInboundMovePeerConflict
		}
		peer = MovePeerIdentityFromProto(pbPeer)
	} else if err := json.Unmarshal(env.Obj, &peer); err != nil {
		return InboundMovePeerIdentity{}, ErrInboundMovePeerConflict
	}
	if peer.Version != InboundMovePeerVersion || peer.GUID == "" || peer.GUID != r.node.Guid || len(peer.Incarnation) != 64 {
		return InboundMovePeerIdentity{}, ErrInboundMovePeerConflict
	}
	return peer, nil
}

func (r *Remote) ReserveInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) (InboundMovePeerStatus, error) {
	status, err := r.inboundMovePeerStatus(ctx, "/reserve", req)
	if err == nil && !status.Active {
		return InboundMovePeerStatus{}, ErrInboundMovePeerConflict
	}
	return status, err
}

func (r *Remote) LookupInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) (InboundMovePeerStatus, error) {
	status, err := r.inboundMovePeerStatus(ctx, "/status", req)
	var statusErr *remoteHTTPError
	if errors.As(err, &statusErr) && statusErr.code == http.StatusNotFound {
		return status, ErrInboundMovePeerNoReceipt
	}
	return status, err
}

func (r *Remote) ApplyInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) (InboundMovePeerStatus, error) {
	return r.inboundMovePeerStatus(ctx, "/apply", req)
}

// ReleaseInboundMovePeer has the participant let go of a move that was given up. A node from before the step
// existed refuses it as an invalid request.
func (r *Remote) ReleaseInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) error {
	status, err := r.inboundMovePeerStatus(ctx, "/apply", req)
	var refused *remoteHTTPError
	if errors.As(err, &refused) && refused.code == http.StatusBadRequest {
		return ErrInboundMovePeerUnsupported
	}
	if err == nil && (status.Active || status.EvidenceDigest != req.RequestDigest) {
		return ErrInboundMovePeerConflict
	}
	return err
}

// InboundMovePeerRefused reports that the participant will not do what it was asked however often it is asked:
// its build, its credential or the connection to it has to change first.
func InboundMovePeerRefused(err error) bool {
	for _, refusal := range []error{ErrInboundMovePeerUnsupported, ErrInboundMovePeerConflict, ErrInboundMovePeerTLS} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	var status *remoteHTTPError
	if errors.As(err, &status) && slices.Contains([]int{http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooManyRequests}, status.code) {
		return false
	}
	return AnsweredByNode(err)
}

func (r *Remote) CheckInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) error {
	_, err := r.inboundMovePeerStatus(ctx, "/preflight", req)
	return err
}

func (r *Remote) EnrollInboundMovePeer(ctx context.Context, req InboundMovePeerRequest) error {
	_, err := r.inboundMovePeerStatus(ctx, "/enroll", req)
	return err
}

func (r *Remote) ResolveInboundMoveSource(ctx context.Context, inbound *model.Inbound) (RemoteInboundOption, error) {
	options, err := r.ListInboundOptions(ctx)
	if err != nil {
		return RemoteInboundOption{}, err
	}
	id, _ := r.InboundID(inbound)
	at := slices.IndexFunc(options, func(option RemoteInboundOption) bool {
		return option.Id == id && (option.Tag == inbound.Tag || option.Tag == stripNodeInboundTagPrefix(r.node.Id, inbound.Tag))
	})
	if at < 0 || options[at].Protocol != inbound.Protocol || options[at].Port != inbound.Port || options[at].Listen != inbound.Listen {
		return RemoteInboundOption{}, ErrInboundMovePeerConflict
	}
	return options[at], nil
}

func (r *Remote) inboundMovePeerStatus(ctx context.Context, suffix string, req InboundMovePeerRequest) (InboundMovePeerStatus, error) {
	var status InboundMovePeerStatus
	if err := r.requireMovePeerTLS(); err != nil {
		return status, err
	}
	if req.Peer.Version != InboundMovePeerVersion || req.Peer.GUID == "" || req.Peer.GUID != r.node.Guid {
		return status, ErrInboundMovePeerConflict
	}
	var body any = req
	if r.nodeSupportsProtobuf() {
		body = MovePeerRequestToProto(req)
	}
	env, err := r.doRequest(ctx, http.MethodPost, InboundMovePeerPath+suffix, body, true)
	if err != nil {
		var statusErr *remoteHTTPError
		if errors.As(err, &statusErr) && statusErr.code == http.StatusPreconditionFailed {
			return status, inboundmove.ErrSourceStateChanged
		}
		return status, err
	}
	if env.pb != nil {
		pbStatus := env.pb.GetMovePeerStatus()
		if pbStatus == nil {
			return InboundMovePeerStatus{}, ErrInboundMovePeerConflict
		}
		status = MovePeerStatusFromProto(pbStatus)
	} else if err := json.Unmarshal(env.Obj, &status); err != nil {
		return InboundMovePeerStatus{}, ErrInboundMovePeerConflict
	}
	if status.Peer != req.Peer || status.OperationID != req.OperationID || status.Epoch != req.Epoch || status.InboundID != req.InboundID ||
		status.Role != req.Role || status.Resource != req.Resource || status.SnapshotDigest != req.SnapshotDigest ||
		status.KeepDisabled != req.KeepDisabled ||
		status.Step != req.Step || status.RequestDigest != req.RequestDigest {
		return InboundMovePeerStatus{}, ErrInboundMovePeerConflict
	}
	return status, nil
}

func (r *Remote) requireMovePeerTLS() error {
	if strings.EqualFold(r.node.Scheme, "http") {
		return ErrInboundMovePeerTLS
	}
	switch r.node.TlsVerifyMode {
	case "", "verify", "pin", "mtls":
		return nil
	default:
		return ErrInboundMovePeerTLS
	}
}
