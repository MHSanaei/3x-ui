package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
)

// ErrScopedImportSnapshotUnsupported reports that a peer cannot provide a compact
// revisioned snapshot for scoped selected-inbound adoption (no legacy fallback).
var ErrScopedImportSnapshotUnsupported = errors.New("receiver does not support compact traffic snapshots")

type ScopedInboundImportProofRequest struct {
	Tag              string `json:"tag"`
	SnapshotRevision string `json:"snapshotRevision"`
}

type ScopedImportProofClient struct {
	Email     string `json:"email"`
	CreatedAt int64  `json:"createdAt"`
	SubID     string `json:"subId"`
}

type ScopedInboundImportProof struct {
	Eligible         bool                      `json:"eligible"`
	Reason           string                    `json:"reason,omitempty"`
	ReceiverGuid     string                    `json:"receiverGuid,omitempty"`
	InboundID        int                       `json:"inboundId"`
	Tag              string                    `json:"tag"`
	SnapshotRevision string                    `json:"snapshotRevision,omitempty"`
	ClientCount      int                       `json:"clientCount"`
	HostCount        int                       `json:"hostCount"`
	MembershipDigest string                    `json:"membershipDigest,omitempty"`
	Clients          []ScopedImportProofClient `json:"clients,omitempty"`
}

type ScopedInboundSnapshot struct {
	Snapshot    *TrafficSnapshot
	Attachments []NodeSnapshotAttachment
	Revision    string
	HostGroups  []*entity.HostGroup
}

type ScopedImportProofDigestClient struct {
	Email        string
	CreatedAt    int64
	SubID        string
	Enable       bool
	Up           int64
	Down         int64
	Total        int64
	ExpiryTime   int64
	Reset        int
	ResetDay     int
	ResetWeekday int
	ResetMax     int
	ResetCount   int
}

type ScopedImportProofDigestInput struct {
	ReceiverGuid          string
	InboundID             int
	Tag                   string
	Enable                bool
	Listen                string
	Port                  int
	Protocol              string
	Remark                string
	Up                    int64
	Down                  int64
	Total                 int64
	ExpiryTime            int64
	Settings              string
	StreamSettings        string
	Sniffing              string
	TrafficReset          string
	TrafficResetDay       int
	LastTrafficResetTime  int64
	PreserveClientTraffic bool
	ShareAddrStrategy     string
	ShareAddr             string
	SubSortIndex          int
	ExcludeFromSub        bool
	DisableFlow           bool
	HostCount             int
	HostDigest            string
	Clients               []ScopedImportProofDigestClient
}

// ComputeScopedImportHostProjectionDigest hashes the canonical adoptable host
// projection (excluding local row ID and central inbound ID) in stable order.
func ComputeScopedImportHostProjectionDigest(rows []*model.Host) string {
	if len(rows) == 0 {
		return ""
	}
	encoded := make([]string, 0, len(rows))
	for _, row := range rows {
		if row == nil {
			continue
		}
		norm := *row
		norm.Id = 0
		norm.InboundId = 0
		norm.CreatedAt = 0
		norm.UpdatedAt = 0
		if norm.Tags == nil {
			norm.Tags = []string{}
		}
		if norm.Snis == nil {
			norm.Snis = []string{}
		}
		if norm.Alpn == nil {
			norm.Alpn = []string{}
		}
		if norm.PinnedPeerCertSha256 == nil {
			norm.PinnedPeerCertSha256 = []string{}
		}
		if norm.ExcludeFromSubTypes == nil {
			norm.ExcludeFromSubTypes = []string{}
		}
		if norm.NodeGuids == nil {
			norm.NodeGuids = []string{}
		}
		b, _ := json.Marshal(norm)
		encoded = append(encoded, string(b))
	}
	slices.Sort(encoded)
	h := sha256.New()
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(encoded)))
	_, _ = h.Write(lenBuf[:])
	for _, item := range encoded {
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(item)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(item))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeScopedInboundProofDigest binds the receiver's authoritative proof to the
// exact inbound config, settings, counters, normalized client metadata, and host count.
func ComputeScopedInboundProofDigest(in ScopedImportProofDigestInput) string {
	h := sha256.New()
	writeStr := func(s string) {
		var lenBuf [8]byte
		binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeI64 := func(v int64) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], uint64(v))
		_, _ = h.Write(buf[:])
	}
	writeBool := func(b bool) {
		if b {
			writeI64(1)
		} else {
			writeI64(0)
		}
	}

	writeStr("scoped-inbound-import-proof-v1")
	writeStr(in.ReceiverGuid)
	writeI64(int64(in.InboundID))
	writeStr(in.Tag)
	writeBool(in.Enable)
	writeStr(in.Listen)
	writeI64(int64(in.Port))
	writeStr(in.Protocol)
	writeStr(in.Remark)
	writeI64(in.Up)
	writeI64(in.Down)
	writeI64(in.Total)
	writeI64(in.ExpiryTime)
	// Normalize JSON text fields identically to Inbound.MarshalJSON / protobuf wire form.
	writeStr(model.NormalizeInboundWireJSON(in.Settings))
	writeStr(model.NormalizeInboundWireJSON(in.StreamSettings))
	writeStr(model.NormalizeInboundWireJSON(in.Sniffing))
	writeStr(in.TrafficReset)
	writeI64(int64(in.TrafficResetDay))
	writeI64(in.LastTrafficResetTime)
	writeBool(in.PreserveClientTraffic)
	writeStr(in.ShareAddrStrategy)
	writeStr(in.ShareAddr)
	writeI64(int64(in.SubSortIndex))
	writeBool(in.ExcludeFromSub)
	writeBool(in.DisableFlow)
	writeI64(int64(in.HostCount))
	writeStr(in.HostDigest)

	sorted := slices.Clone(in.Clients)
	slices.SortFunc(sorted, func(a, b ScopedImportProofDigestClient) int {
		return strings.Compare(a.Email, b.Email)
	})
	writeI64(int64(len(sorted)))
	for _, c := range sorted {
		writeStr(c.Email)
		writeI64(c.CreatedAt)
		writeStr(c.SubID)
		writeBool(c.Enable)
		writeI64(c.Up)
		writeI64(c.Down)
		writeI64(c.Total)
		writeI64(c.ExpiryTime)
		writeI64(int64(c.Reset))
		writeI64(int64(c.ResetDay))
		writeI64(int64(c.ResetWeekday))
		writeI64(int64(c.ResetMax))
		writeI64(int64(c.ResetCount))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (r *Remote) SupportsScopedInboundImportProof(ctx context.Context) (bool, error) {
	return r.nodeSupports(ctx, wirecodec.CapScopedInboundImportProof)
}

// FetchTrafficSnapshotForScopedImport fetches a fresh compact snapshot and preserves
// raw normalized Attachments before expansion. It never falls back to legacy lists.
func (r *Remote) FetchTrafficSnapshotForScopedImport(ctx context.Context) (*ScopedInboundSnapshot, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > maxSnapshotFetchTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxSnapshotFetchTimeout)
		defer cancel()
	}
	select {
	case r.snapshotGate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-r.snapshotGate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	r.mu.RLock()
	supported := slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot)
	splitSupported := slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshotStructureParts)
	epochs := r.snapshotEpochs
	r.mu.RUnlock()
	if !supported {
		return nil, ErrScopedImportSnapshotUnsupported
	}
	if epochs != r.snapshotSeenEpochs {
		r.snapshotSeenEpochs = epochs
		r.invalidateSnapshotCache()
		r.snapshotUnsupportedUntil = time.Time{}
		r.snapshotUseStructureParts = false
		r.snapshotSizeCooldown = snapshotSizeCooldownState{}
	}
	now := r.now()
	if !r.snapshotSizeCooldown.nextRetry.IsZero() && now.Before(r.snapshotSizeCooldown.nextRetry) {
		return nil, ErrSnapshotSizeCoolingDown
	}
	if !now.After(r.snapshotUnsupportedUntil) {
		return nil, ErrScopedImportSnapshotUnsupported
	}

	wasSplit := r.snapshotUseStructureParts && splitSupported
	snap, _, _, err := r.fetchCompactSnapshot(ctx, epochs, wasSplit)
	if err != nil {
		return nil, err
	}
	if snap == nil || snap.StructuralRevision == "" {
		return nil, ErrScopedImportSnapshotUnsupported
	}

	r.mu.RLock()
	if err := r.snapshotEpochError(epochs, true); err != nil {
		r.mu.RUnlock()
		return nil, err
	}
	structure := r.snapshotStructure
	revision := r.snapshotRevision
	r.mu.RUnlock()
	if structure == nil || structure.Attachments == nil || revision == "" {
		return nil, fmt.Errorf("incomplete compact snapshot structure")
	}

	hostGroups, err := r.FetchHostGroups(ctx)
	if err != nil {
		return nil, err
	}
	return &ScopedInboundSnapshot{
		Snapshot:    snap,
		Attachments: slices.Clone(structure.Attachments),
		Revision:    revision,
		HostGroups:  hostGroups,
	}, nil
}

// FetchScopedInboundImportProof asks the receiver to verify exact inbound locality,
// complete membership parity, provenance, and exclusivity in one read snapshot.
func (r *Remote) FetchScopedInboundImportProof(ctx context.Context, inboundID int, tag, snapshotRevision string) (*ScopedInboundImportProof, error) {
	if inboundID <= 0 || tag == "" || snapshotRevision == "" {
		return nil, fmt.Errorf("invalid scoped import proof request")
	}
	req := ScopedInboundImportProofRequest{
		Tag:              tag,
		SnapshotRevision: snapshotRevision,
	}
	env, err := r.do(ctx, http.MethodPost, "panel/api/inbounds/"+strconv.Itoa(inboundID)+"/scopedImportProof", req)
	if err != nil {
		return nil, err
	}
	var proof ScopedInboundImportProof
	if err := json.Unmarshal(env.Obj, &proof); err != nil {
		return nil, fmt.Errorf("decode scoped import proof: %w", err)
	}
	return &proof, nil
}
