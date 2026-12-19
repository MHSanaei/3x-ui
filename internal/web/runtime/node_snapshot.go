package runtime

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type snapshotClientIdentity struct {
	InboundID int
	Email     string
}

type NodeSnapshotAttachment struct {
	InboundID int    `json:"inboundId" example:"1"`
	Email     string `json:"email" example:"user1"`
}

type NodeSnapshotStructure struct {
	Inbounds    []*model.Inbound         `json:"inbounds"`
	Attachments []NodeSnapshotAttachment `json:"attachments"`
}

type NodeInboundTraffic struct {
	ID   int   `json:"id" example:"1"`
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
}

type NodeClientTraffic struct {
	ID           int    `json:"id" example:"14825"`
	InboundID    int    `json:"inboundId" example:"1"`
	Email        string `json:"email" example:"user1"`
	Enable       bool   `json:"enable" example:"true"`
	Up           int64  `json:"up" example:"1048576"`
	Down         int64  `json:"down" example:"2097152"`
	Total        int64  `json:"total" example:"10737418240"`
	ExpiryTime   int64  `json:"expiryTime" example:"1735689600000"`
	Reset        int    `json:"reset"`
	ResetDay     int    `json:"resetDay"`
	ResetWeekday int    `json:"resetWeekday"`
	ResetMax     int    `json:"resetMax"`
	ResetCount   int    `json:"resetCount"`
	LastOnline   int64  `json:"lastOnline" example:"1735680000000"`
}

func (c NodeClientTraffic) traffic() xray.ClientTraffic {
	return xray.ClientTraffic{Id: c.ID, InboundId: c.InboundID, Email: c.Email, Enable: c.Enable, Up: c.Up, Down: c.Down, Total: c.Total, ExpiryTime: c.ExpiryTime, Reset: c.Reset, ResetDay: c.ResetDay, ResetWeekday: c.ResetWeekday, ResetMax: c.ResetMax, ResetCount: c.ResetCount, LastOnline: c.LastOnline}
}

// NodeTrafficSnapshotV1 carries complete counters every tick; only unchanged structure is omitted.
type NodeTrafficSnapshotV1 struct {
	Version           int                    `json:"version" example:"1"`
	Revision          string                 `json:"revision" example:"0000000000000000000000000000000000000000000000000000000000000001"`
	StructureRevision string                 `json:"structureRevision,omitempty"`
	Structure         *NodeSnapshotStructure `json:"structure,omitempty"`
	InboundTraffic    []NodeInboundTraffic   `json:"inboundTraffic"`
	Clients           []NodeClientTraffic    `json:"clients"`
	OnlineEmails      []string               `json:"onlineEmails"`
	OnlineTree        map[string][]string    `json:"onlineTree"`
	ActiveInboundTree map[string][]string    `json:"activeInboundTree"`
	LastOnlineMap     map[string]int64       `json:"lastOnlineMap"`
}

const maxSnapshotFetchTimeout = 30 * time.Second

var (
	errSnapshotCapabilityChanged = errors.New("node snapshot capability changed")
	errSnapshotIdentityChanged   = errors.New("node snapshot identity changed")
)

type snapshotEpochs struct {
	capability, identity uint64
}

// SnapshotFetchBudget is the deadline for the next snapshot fetch.
func (r *Remote) SnapshotFetchBudget(normal time.Duration) time.Duration {
	r.snapshotBudgetBase.Store(int64(normal))
	// A peer's first compact response is its whole snapshot, of unknown size: a
	// short window only discards the transfer and repeats it on a longer one.
	if !r.snapshotBudgetLearned.Load() && r.advertisesCompactSnapshot() {
		return maxSnapshotFetchTimeout
	}
	return snapshotFetchWindow(normal, r.snapshotBudgetSteps.Load())
}

// snapshotFetchWindow bounds deadline growth before shifting the duration.
func snapshotFetchWindow(normal time.Duration, steps uint32) time.Duration {
	steps = min(steps, 5)
	if normal > maxSnapshotFetchTimeout>>steps {
		return maxSnapshotFetchTimeout
	}
	return max(normal, 0) << steps
}

func (r *Remote) advertisesCompactSnapshot() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot)
}

// forgetSnapshotBudget makes the next compact fetch size the window again.
func (r *Remote) forgetSnapshotBudget() {
	r.snapshotBudgetSteps.Store(0)
	r.snapshotBudgetLearned.Store(false)
}

// SnapshotFetchFailure describes an outcome without including an address or a
// response body, which may contain private configuration.
func SnapshotFetchFailure(err error) string {
	var status *remoteHTTPError
	var interrupted *remoteInterruptedError
	var request *remoteRequestError
	var certificate *tls.CertificateVerificationError
	switch {
	case errors.Is(err, errSnapshotIdentityChanged):
		return "identity"
	case errors.Is(err, errSnapshotCapabilityChanged):
		return "capability"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &interrupted):
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			return "deadline"
		}
		return "interrupted"
	case errors.As(err, &certificate):
		return "auth"
	case errors.As(err, &request):
		return "transport"
	case errors.As(err, &status):
		switch status.code {
		case http.StatusUnauthorized, http.StatusForbidden:
			return "auth"
		case http.StatusNotFound, http.StatusMethodNotAllowed:
			return "unsupported"
		default:
			return "http"
		}
	default:
		return "protocol"
	}
}

func (r *Remote) FetchTrafficSnapshot(ctx context.Context) (*TrafficSnapshot, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > maxSnapshotFetchTimeout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxSnapshotFetchTimeout)
		defer cancel()
	}
	a := snapshotdiag.From(ctx)
	var gateStarted time.Time
	if a != nil {
		a.Stage = "gate"
		gateStarted = time.Now()
	}
	select {
	case r.snapshotGate <- struct{}{}:
	case <-ctx.Done():
		if a != nil {
			a.Gate = snapshotdiag.Measure(time.Since(gateStarted))
		}
		return nil, ctx.Err()
	}
	if a != nil {
		a.Gate = snapshotdiag.Measure(time.Since(gateStarted))
	}
	defer func() { <-r.snapshotGate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.RLock()
	supported := slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot)
	epochs := r.snapshotEpochs
	r.mu.RUnlock()
	if epochs != r.snapshotSeenEpochs {
		r.snapshotSeenEpochs = epochs
		r.invalidateSnapshotCache()
		r.snapshotUnsupportedUntil = time.Time{}
	}
	if supported && time.Now().After(r.snapshotUnsupportedUntil) {
		if a != nil {
			a.Mode = "cold"
			if r.snapshotStructure != nil {
				a.Mode = "warm"
			}
		}
		started := time.Now()
		deadline, _ := ctx.Deadline()
		snap, full, err := r.fetchCompactSnapshot(ctx)
		r.mu.RLock()
		changed := r.snapshotEpochError(epochs, true)
		if changed != nil {
			r.invalidateSnapshotCache()
		}
		// V1 may return a full response even when a revision was sent.
		// Only full responses can demonstrate headroom for a smaller budget.
		if changed == nil && err == nil && full {
			r.observeSnapshotSuccess(time.Since(started), deadline.Sub(started))
		}
		var interrupted *remoteInterruptedError
		isInterrupted := errors.As(err, &interrupted)
		if changed == nil && isInterrupted && !errors.Is(err, context.Canceled) {
			r.snapshotFastSuccesses = 0
			if retryableSnapshotInterruption(err) {
				r.snapshotBudgetSteps.Store(min(r.snapshotBudgetSteps.Load()+1, 5))
			}
		}
		r.mu.RUnlock()

		if changed != nil {
			return nil, changed
		}
		if err == nil || isInterrupted {
			return snap, err
		}
		r.invalidateSnapshotCache()
		if !nodeEndpointUnsupported(err) {
			return nil, err
		}
		r.snapshotUnsupportedUntil = time.Now().Add(5 * time.Minute)
		// Legacy fetches are not sized from a transfer: they keep the normal window.
		r.snapshotBudgetSteps.Store(0)
		r.snapshotBudgetLearned.Store(true)
		if a != nil {
			a.Mode = "legacy_fallback"
		}
	}
	var legacyStarted time.Time
	if a != nil {
		if a.Mode == "" {
			a.Mode = "legacy"
		}
		a.Stage = "legacy"
		legacyStarted = time.Now()
	}
	snap, err := r.fetchLegacyTrafficSnapshot(ctx)
	if a != nil {
		a.Legacy = snapshotdiag.Measure(time.Since(legacyStarted))
	}
	r.mu.RLock()
	changed := r.snapshotEpochError(epochs, false)
	r.mu.RUnlock()
	if changed != nil {
		err = changed
	} else if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		r.invalidateSnapshotCache()
		return nil, err
	}
	return snap, nil
}

// Called with mu held. Legacy requests may discover compact support while
// serving a valid legacy response, but cannot cross an identity change.
func (r *Remote) snapshotEpochError(epochs snapshotEpochs, compact bool) error {
	if epochs.identity != r.snapshotEpochs.identity {
		return errSnapshotIdentityChanged
	}
	if compact && epochs.capability != r.snapshotEpochs.capability {
		return errSnapshotCapabilityChanged
	}
	return nil
}

func retryableSnapshotInterruption(err error) bool {
	return SnapshotFetchFailure(err) == "deadline" || errors.Is(err, io.ErrUnexpectedEOF)
}

// A half-window is a conservative lower step even when the current step was
// capped. Include slack for variation and for gate/admission time on the next poll.
func (r *Remote) observeSnapshotSuccess(elapsed, window time.Duration) {
	if !r.snapshotBudgetLearned.Swap(true) {
		// The first full transfer picks the smallest window that leaves it the
		// slack the decay below asks for; without a known base the steps stand.
		r.snapshotFastSuccesses = 0
		if base := time.Duration(r.snapshotBudgetBase.Load()); base > 0 {
			var sized uint32
			for sized < 5 && elapsed > snapshotFetchWindow(base, sized)*3/4 {
				sized++
			}
			r.snapshotBudgetSteps.Store(sized)
		}
		return
	}
	steps := r.snapshotBudgetSteps.Load()
	if steps == 0 || elapsed > (window/2)*3/4 {
		r.snapshotFastSuccesses = 0
		return
	}
	r.snapshotFastSuccesses++
	if r.snapshotFastSuccesses == 3 {
		r.snapshotFastSuccesses = 0
		r.snapshotBudgetSteps.Store(steps - 1)
	}
}

// invalidateSnapshotCache requires the snapshot gate.
func (r *Remote) invalidateSnapshotCache() {
	r.snapshotFastSuccesses = 0
	r.snapshotGeneration++
	r.snapshotRevision = ""
	r.snapshotStructureRevision = ""
	r.snapshotStructure = nil
	r.snapshotClients = nil
}

func (r *Remote) fetchCompactSnapshot(ctx context.Context) (*TrafficSnapshot, bool, error) {
	structureRevision := r.snapshotStructureRevision
	if structureRevision == "" {
		structureRevision = "0"
	}
	path := "panel/api/inbounds/trafficSnapshot?revision=" + url.QueryEscape(r.snapshotRevision) + "&omitLastOnline=1&structureRevision=" + structureRevision
	env, err := r.doWithTimeout(ctx, http.MethodGet, path, nil, maxSnapshotFetchTimeout)
	if err != nil {
		return nil, false, err
	}
	a := snapshotdiag.From(ctx)
	if a != nil {
		a.Stage = "decode"
	}
	if err := ctx.Err(); err != nil {
		return nil, false, &remoteInterruptedError{err}
	}
	started := time.Now()
	var wire NodeTrafficSnapshotV1
	if env.pb != nil {
		pbSnap := env.pb.GetTrafficSnapshot()
		if pbSnap == nil {
			err = fmt.Errorf("missing traffic snapshot payload")
		} else {
			wire = TrafficSnapshotFromProto(pbSnap)
		}
	} else {
		wire, err = decodeNodeTrafficSnapshot(env.Obj)
	}
	if a != nil {
		a.Decode = snapshotdiag.Measure(time.Since(started))
	}
	if err != nil {
		return nil, false, fmt.Errorf("decode traffic snapshot: %w", err)
	}
	if wire.Version != 1 || wire.Revision == "" || wire.Clients == nil || wire.InboundTraffic == nil {
		return nil, false, fmt.Errorf("incomplete or unsupported traffic snapshot")
	}
	if wire.StructureRevision != "" {
		var token [sha256.Size]byte
		if len(wire.StructureRevision) != hex.EncodedLen(len(token)) {
			return nil, false, fmt.Errorf("invalid snapshot structure revision")
		}
		if _, err := hex.Decode(token[:], []byte(wire.StructureRevision)); err != nil {
			return nil, false, fmt.Errorf("invalid snapshot structure revision")
		}
	}
	full := wire.Structure != nil
	if a != nil {
		a.Response = "counters"
		if full {
			a.Response = "full"
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, full, &remoteInterruptedError{err}
	}
	if a != nil {
		a.Stage = "expand"
	}
	started = time.Now()
	defer func() {
		if a != nil {
			a.Expand = snapshotdiag.Measure(time.Since(started))
		}
	}()
	structure := wire.Structure
	if structure == nil {
		matchesBase := wire.Revision == r.snapshotRevision
		if wire.StructureRevision != "" {
			matchesBase = wire.StructureRevision == r.snapshotStructureRevision
		}
		if !matchesBase || r.snapshotStructure == nil {
			return nil, full, fmt.Errorf("traffic snapshot has no matching structure")
		}
		if len(wire.Clients) != len(r.snapshotClients) {
			return nil, full, fmt.Errorf("traffic snapshot omitted client counters")
		}
		for _, row := range wire.Clients {
			if identity, ok := r.snapshotClients[row.ID]; !ok || identity.InboundID != row.InboundID || identity.Email != row.Email {
				return nil, full, fmt.Errorf("traffic snapshot changed client roster without structure")
			}
		}
		structure = r.snapshotStructure
	}
	snap, err := wire.expand(ctx, structure)
	if err != nil {
		return nil, full, err
	}
	snap.StructuralRevision = fmt.Sprintf("%p/%d/%s", r, r.snapshotGeneration, wire.Revision)
	identities := r.snapshotClients
	if wire.Structure != nil {
		identities = make(map[int]snapshotClientIdentity, len(wire.Clients))
		for _, row := range wire.Clients {
			if _, duplicate := identities[row.ID]; row.ID <= 0 || duplicate {
				return nil, full, fmt.Errorf("invalid snapshot client identity")
			}
			identities[row.ID] = snapshotClientIdentity{InboundID: row.InboundID, Email: row.Email}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.snapshotEpochError(r.snapshotSeenEpochs, true); err != nil {
		return nil, full, err
	}
	if err := ctx.Err(); err != nil {
		return nil, full, &remoteInterruptedError{err}
	}
	r.recordCapsLocked(env.caps, env.configLimit)
	if err := r.snapshotEpochError(r.snapshotSeenEpochs, true); err != nil {
		return nil, full, err
	}
	r.snapshotRevision = wire.Revision
	r.snapshotStructureRevision = wire.StructureRevision
	r.snapshotStructure = structure
	r.snapshotClients = identities
	return snap, full, nil
}

func (w *NodeTrafficSnapshotV1) expand(ctx context.Context, structure *NodeSnapshotStructure) (*TrafficSnapshot, error) {
	if structure.Inbounds == nil || structure.Attachments == nil {
		return nil, fmt.Errorf("incomplete traffic snapshot structure")
	}
	snap := &TrafficSnapshot{Inbounds: make([]*model.Inbound, 0, len(structure.Inbounds)), OnlineEmails: w.OnlineEmails, OnlineTree: w.OnlineTree, ActiveInboundTree: w.ActiveInboundTree, LastOnlineMap: w.LastOnlineMap}
	byID := make(map[int]*model.Inbound, len(structure.Inbounds))
	seen := make(map[int]map[string]bool, len(structure.Inbounds))
	for _, ib := range structure.Inbounds {
		if ib == nil || byID[ib.Id] != nil {
			return nil, fmt.Errorf("invalid or duplicate snapshot inbound")
		}
		copy := *ib
		if ib.NodeID != nil {
			nodeID := *ib.NodeID
			copy.NodeID = &nodeID
		}
		if ib.FallbackParent != nil {
			parent := *ib.FallbackParent
			copy.FallbackParent = &parent
		}
		copy.ClientStats = make([]xray.ClientTraffic, 0)
		byID[copy.Id] = &copy
		seen[copy.Id] = map[string]bool{}
		snap.Inbounds = append(snap.Inbounds, &copy)
	}
	totals := make(map[int]bool, len(w.InboundTraffic))
	for _, counter := range w.InboundTraffic {
		ib := byID[counter.ID]
		if ib == nil || totals[counter.ID] {
			return nil, fmt.Errorf("invalid snapshot inbound counters")
		}
		totals[counter.ID] = true
		ib.Up = counter.Up
		ib.Down = counter.Down
	}
	if len(totals) != len(byID) {
		return nil, fmt.Errorf("missing snapshot inbound counters")
	}
	stats := make(map[string]xray.ClientTraffic, len(w.Clients))
	clientIDs := make(map[int]bool, len(w.Clients))
	for i, counter := range w.Clients {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, &remoteInterruptedError{err}
			}
		}
		row := counter.traffic()
		if row.Id > 0 && clientIDs[row.Id] {
			return nil, fmt.Errorf("duplicate snapshot client identity")
		}
		clientIDs[row.Id] = true
		if _, duplicate := stats[row.Email]; row.Email != "" && duplicate {
			return nil, fmt.Errorf("duplicate snapshot client counters")
		}
		stats[row.Email] = row
		if home := byID[row.InboundId]; home != nil {
			home.ClientStats = append(home.ClientStats, row)
			seen[home.Id][strings.ToLower(row.Email)] = true
		}
	}
	for i, attachment := range structure.Attachments {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, &remoteInterruptedError{err}
			}
		}
		if attachment.Email == "" {
			continue
		}
		ib := byID[attachment.InboundID]
		if ib == nil {
			return nil, fmt.Errorf("snapshot attachment references an unknown inbound")
		}
		key := strings.ToLower(attachment.Email)
		if row, ok := stats[attachment.Email]; ok && !seen[ib.Id][key] {
			ib.ClientStats = append(ib.ClientStats, row)
			seen[ib.Id][key] = true
		}
	}
	return snap, nil
}
