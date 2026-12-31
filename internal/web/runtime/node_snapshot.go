package runtime

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

const (
	// SnapshotStructureModePartsV1 requests a refs-only manifest when structure changes.
	SnapshotStructureModePartsV1 = "parts-v1"
	// MaxSnapshotInboundRefs caps how many inbound parts one split manifest may declare.
	MaxSnapshotInboundRefs = 256
	// maxSnapshotAggregateBytes caps total decoded envelope bytes across one split acquisition.
	maxSnapshotAggregateBytes = 128 << 20
)

type NodeSnapshotInboundRef struct {
	ID    int    `json:"id" example:"1"`
	Token string `json:"token" example:"0000000000000000000000000000000000000000000000000000000000000001"`
}

type NodeSnapshotAttachment struct {
	InboundID int    `json:"inboundId" example:"1"`
	Email     string `json:"email" example:"user1"`
}

type NodeSnapshotStructure struct {
	Inbounds    []*model.Inbound         `json:"inbounds"`
	InboundRefs []NodeSnapshotInboundRef `json:"inboundRefs,omitempty"`
	Attachments []NodeSnapshotAttachment `json:"attachments"`
	// HostRules are what keepHostRulesApart took out of Inbounds.
	HostRules map[string][]int `json:"-"`
}

type NodeInboundTraffic struct {
	ID   int   `json:"id" example:"1"`
	Up   int64 `json:"up"`
	Down int64 `json:"down"`
	// CounterEpoch changes when the counters start again from zero.
	CounterEpoch int64 `json:"counterEpoch,omitempty" example:"1"`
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
	// CounterEpoch changes when the counters start again from zero.
	CounterEpoch int64 `json:"counterEpoch,omitempty" example:"1"`
	LastOnline   int64 `json:"lastOnline" example:"1735680000000"`
	// SwitchedAt stamps the last time the node's own admin switched the client, SwitchedOff which way.
	SwitchedAt  int64 `json:"switchedAt,omitempty" example:"1735680000000"`
	SwitchedOff bool  `json:"switchedOff,omitempty"`
}

func (c NodeClientTraffic) traffic() xray.ClientTraffic {
	return xray.ClientTraffic{Id: c.ID, InboundId: c.InboundID, Email: c.Email, Enable: c.Enable, Up: c.Up, Down: c.Down, Total: c.Total, ExpiryTime: c.ExpiryTime, Reset: c.Reset, ResetDay: c.ResetDay, ResetWeekday: c.ResetWeekday, ResetMax: c.ResetMax, ResetCount: c.ResetCount, CounterEpoch: c.CounterEpoch, LastOnline: c.LastOnline, SwitchedAt: c.SwitchedAt, SwitchedOff: c.SwitchedOff}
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
	ConfigSequence    int64                  `json:"configSequence,omitempty" example:"42"`
	// ConfigRun is the rest of the node's model.ConfigMark.
	ConfigRun string `json:"configRun,omitempty" example:"6f1c2c7e-5c0e-4d1a-9f5e-2f0f6f2b7a10/0b9a4a52-0c55-4f0a-8a0e-0f6c1c5c9d11/40"`
}

const (
	maxSnapshotFetchTimeout   = 30 * time.Second
	snapshotCooldownBase      = 15 * time.Second
	snapshotCooldownMax       = 60 * time.Second
	snapshotCooldownMaxJitter = 2 * time.Second
)

var (
	errSnapshotCapabilityChanged = errors.New("node snapshot capability changed")
	errSnapshotIdentityChanged   = errors.New("node snapshot identity changed")
	errSnapshotSplitSizeLimit    = errors.New("node snapshot exceeds split transfer limit")
	errSnapshotPartStale         = errors.New("node snapshot structure part is stale")
	// ErrSnapshotSizeCoolingDown reports that snapshot polling is backing off after a size cap hit.
	ErrSnapshotSizeCoolingDown = errors.New("node snapshot size limit cooling down")
	// ErrSnapshotSplitBusy reports that another peer holds the single split-assembly slot.
	ErrSnapshotSplitBusy = errors.New("node split snapshot assembly is busy")

	// Bounds concurrent multi-part cold assemblies across peers without blocking warm polls.
	splitSnapshotSlot = make(chan struct{}, 1)
)

type snapshotSizeCooldownState struct {
	attempts  int
	nextRetry time.Time
}

type snapshotEpochs struct {
	capability, identity uint64
}

func (r *Remote) now() time.Time {
	if r.snapshotNow != nil {
		return r.snapshotNow()
	}
	return time.Now()
}

func (r *Remote) cooldownJitter(maxJitter time.Duration) time.Duration {
	if maxJitter <= 0 {
		return 0
	}
	if r.snapshotCooldownJitter != nil {
		return r.snapshotCooldownJitter(maxJitter)
	}
	return rand.N(maxJitter)
}

func (r *Remote) armSnapshotSizeCooldown(now time.Time) time.Time {
	r.snapshotSizeCooldown.attempts = min(r.snapshotSizeCooldown.attempts+1, 30)
	shift := min(r.snapshotSizeCooldown.attempts-1, 4)
	delay := min(snapshotCooldownBase<<shift, snapshotCooldownMax) + r.cooldownJitter(snapshotCooldownMaxJitter)
	r.snapshotSizeCooldown.nextRetry = now.Add(delay)
	return r.snapshotSizeCooldown.nextRetry
}

func isSnapshotSizeLimitError(err error) bool {
	return errors.Is(err, errRemoteResponseTooLarge) || errors.Is(err, errSnapshotSplitSizeLimit)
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
	case errors.Is(err, ErrSnapshotSizeCoolingDown):
		return "cooldown"
	case errors.Is(err, ErrSnapshotSplitBusy):
		return "busy"
	case errors.Is(err, errSnapshotPartStale):
		return "stale_part"
	case isSnapshotSizeLimitError(err):
		return "size_limit"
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

// learnCaps asks a node nothing was asked yet what it can do: the endpoints from before the snapshot tell no
// counter epochs. It shares no request with a config sync, which may hang.
func (r *Remote) learnCaps(ctx context.Context) error {
	known := func() bool {
		r.mu.RLock()
		defer r.mu.RUnlock()
		return r.nodeCaps != nil
	}
	if known() {
		return nil
	}
	if _, err := r.do(ctx, http.MethodGet, "panel/api/server/status", nil); err != nil && !known() && !NodeEndpointUnsupported(err) {
		return err
	}
	return nil
}

func (r *Remote) FetchTrafficSnapshot(ctx context.Context) (*TrafficSnapshot, error) {
	snap, err := r.fetchTrafficSnapshot(ctx)
	if snap != nil {
		r.mu.RLock()
		snap.RunsResetZones = slices.Contains(r.nodeCaps, wirecodec.CapResetZone)
		// The flags came with v3.10.0, which cannot be told from the builds before it; v3.12.0 can.
		lacksFlags := !slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot)
		r.mu.RUnlock()
		for _, ib := range snap.Inbounds {
			if lacksFlags && ib != nil {
				ib.LacksFlags = true
			}
		}
	}
	return snap, err
}

func (r *Remote) fetchTrafficSnapshot(ctx context.Context) (*TrafficSnapshot, error) {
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
	if err := r.learnCaps(ctx); err != nil {
		return nil, err
	}
	r.mu.RLock()
	supported := slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot)
	splitSupported := slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshotStructureParts)
	epochs := r.snapshotEpochs
	r.mu.RUnlock()
	if epochs != r.snapshotSeenEpochs {
		r.snapshotSeenEpochs = epochs
		r.invalidateSnapshotCache()
		r.snapshotUnsupportedUntil = time.Time{}
		r.snapshotUseStructureParts = false
		r.snapshotSizeCooldown = snapshotSizeCooldownState{}
	}
	now := r.now()
	if !r.snapshotSizeCooldown.nextRetry.IsZero() && now.Before(r.snapshotSizeCooldown.nextRetry) {
		if a != nil {
			a.Stage = "cooldown"
			a.NextRetry = r.snapshotSizeCooldown.nextRetry
		}
		return nil, fmt.Errorf("%w: next retry %s", ErrSnapshotSizeCoolingDown, r.snapshotSizeCooldown.nextRetry.UTC().Format(time.RFC3339))
	}
	if supported && now.After(r.snapshotUnsupportedUntil) {
		wasSplit := r.snapshotUseStructureParts && splitSupported
		if a != nil {
			a.Mode = "cold"
			if r.snapshotStructure != nil {
				a.Mode = "warm"
			} else if wasSplit {
				a.Mode = "cold_parts"
			}
		}
		started := time.Now()
		deadline, _ := ctx.Deadline()
		snap, full, splitAdmitted, err := r.fetchCompactSnapshot(ctx, epochs, wasSplit)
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
		if err == nil {
			r.snapshotSizeCooldown = snapshotSizeCooldownState{}
			return snap, nil
		}
		if errors.Is(err, ErrSnapshotSplitBusy) || isInterrupted {
			if splitAdmitted && SnapshotFetchFailure(err) == "deadline" {
				// Pause after an admitted split deadline so one slow peer cannot monopolize the slot.
				nextRetry := r.armSnapshotSizeCooldown(r.now())
				if a != nil {
					a.NextRetry = nextRetry
				}
			}
			return snap, err
		}
		r.invalidateSnapshotCache()
		if errors.Is(err, errSnapshotPartStale) {
			return nil, err
		}
		if isSnapshotSizeLimitError(err) {
			if !wasSplit && splitSupported {
				// First oversize V1 response on a capable peer switches to split parts on the next poll.
				r.snapshotUseStructureParts = true
				r.forgetSnapshotBudget()
				return nil, fmt.Errorf("monolithic snapshot exceeded cap; switching to split structure parts on next poll: %w", err)
			}
			nextRetry := r.armSnapshotSizeCooldown(r.now())
			if a != nil {
				a.NextRetry = nextRetry
			}
			if !splitSupported {
				return nil, fmt.Errorf("snapshot exceeds %d byte cap and peer does not support split structure parts (upgrade peer or reduce inbound payload; next retry %s): %w",
					r.maxResponseBytes, nextRetry.UTC().Format(time.RFC3339), err)
			}
			return nil, fmt.Errorf("split snapshot exceeded transfer cap (next retry %s): %w",
				nextRetry.UTC().Format(time.RFC3339), err)
		}
		if wasSplit || !NodeEndpointUnsupported(err) {
			return nil, err
		}
		r.snapshotUnsupportedUntil = r.now().Add(5 * time.Minute)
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
		if isSnapshotSizeLimitError(err) {
			nextRetry := r.armSnapshotSizeCooldown(r.now())
			if a != nil {
				a.NextRetry = nextRetry
			}
			return nil, fmt.Errorf("legacy snapshot exceeds %d byte cap (upgrade peer or reduce inbound payload; next retry %s): %w",
				r.maxResponseBytes, nextRetry.UTC().Format(time.RFC3339), err)
		}
		return nil, err
	}
	r.snapshotSizeCooldown = snapshotSizeCooldownState{}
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

func (r *Remote) fetchCompactSnapshot(ctx context.Context, epochs snapshotEpochs, useParts bool) (*TrafficSnapshot, bool, bool, error) {
	structureRevision := r.snapshotStructureRevision
	if structureRevision == "" {
		structureRevision = "0"
	}
	path := "panel/api/inbounds/trafficSnapshot?revision=" + url.QueryEscape(r.snapshotRevision) + "&omitLastOnline=1&structureRevision=" + structureRevision
	if useParts {
		path += "&structureMode=" + SnapshotStructureModePartsV1
	}
	env, err := r.doWithTimeoutAndLimit(ctx, http.MethodGet, path, nil, maxSnapshotFetchTimeout, r.maxResponseBytes)
	if err != nil {
		return nil, false, false, err
	}
	manifestReceivedAt := r.now()
	a := snapshotdiag.From(ctx)
	if a != nil {
		a.Stage = "decode"
	}
	if err := ctx.Err(); err != nil {
		return nil, false, false, &remoteInterruptedError{err}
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
		return nil, false, false, fmt.Errorf("decode traffic snapshot: %w", err)
	}
	if wire.Version != 1 || wire.Revision == "" || wire.Clients == nil || wire.InboundTraffic == nil {
		return nil, false, false, fmt.Errorf("incomplete or unsupported traffic snapshot")
	}
	if wire.StructureRevision != "" && !isLowerHexDigest(wire.StructureRevision) {
		return nil, false, false, fmt.Errorf("invalid snapshot structure revision")
	}
	full := wire.Structure != nil
	if a != nil {
		a.Response = "counters"
		if full {
			a.Response = "full"
			if wire.Structure.InboundRefs != nil {
				a.Response = "parts"
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, full, false, &remoteInterruptedError{err}
	}
	structure := wire.Structure
	paged := false
	splitAdmitted := false
	if structure != nil {
		if structure.Inbounds != nil && structure.InboundRefs != nil {
			return nil, full, false, fmt.Errorf("traffic snapshot structure must not carry both inbounds and inboundRefs")
		}
		if structure.InboundRefs != nil {
			if !useParts {
				return nil, full, false, fmt.Errorf("unexpected split structure manifest on monolithic request")
			}
			// Hold the admission slot through part fetch, expansion, validation, and cache install.
			select {
			case splitSnapshotSlot <- struct{}{}:
				splitAdmitted = true
				defer func() { <-splitSnapshotSlot }()
			default:
				if a != nil {
					a.Stage = "busy"
				}
				return nil, full, false, ErrSnapshotSplitBusy
			}
			assembled, partErr := r.fetchSnapshotStructureParts(ctx, epochs, wire, env.decodedBytes, a)
			if partErr != nil {
				return nil, full, splitAdmitted, partErr
			}
			structure = assembled
			paged = true
		}
		structure.HostRules = keepHostRulesApart(structure.Inbounds)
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
	if structure == nil {
		matchesBase := wire.Revision == r.snapshotRevision
		if wire.StructureRevision != "" {
			matchesBase = wire.StructureRevision == r.snapshotStructureRevision
		}
		if !matchesBase || r.snapshotStructure == nil {
			return nil, full, splitAdmitted, fmt.Errorf("traffic snapshot has no matching structure")
		}
		if len(wire.Clients) != len(r.snapshotClients) {
			return nil, full, splitAdmitted, fmt.Errorf("traffic snapshot omitted client counters")
		}
		for _, row := range wire.Clients {
			if identity, ok := r.snapshotClients[row.ID]; !ok || identity.InboundID != row.InboundID || identity.Email != row.Email {
				return nil, full, splitAdmitted, fmt.Errorf("traffic snapshot changed client roster without structure")
			}
		}
		structure = r.snapshotStructure
	}
	snap, err := wire.expand(ctx, structure)
	if err != nil {
		return nil, full, splitAdmitted, err
	}
	if paged {
		snap.ObservedAt = manifestReceivedAt
	}
	r.scopeServerKeys(snap)
	snap.StructuralRevision = fmt.Sprintf("%p/%d/%s", r, r.snapshotGeneration, wire.Revision)
	identities := r.snapshotClients
	if wire.Structure != nil {
		identities = make(map[int]snapshotClientIdentity, len(wire.Clients))
		for _, row := range wire.Clients {
			if _, duplicate := identities[row.ID]; row.ID <= 0 || duplicate {
				return nil, full, splitAdmitted, fmt.Errorf("invalid snapshot client identity")
			}
			identities[row.ID] = snapshotClientIdentity{InboundID: row.InboundID, Email: row.Email}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.snapshotEpochError(epochs, true); err != nil {
		return nil, full, splitAdmitted, err
	}
	if err := ctx.Err(); err != nil {
		return nil, full, splitAdmitted, &remoteInterruptedError{err}
	}
	r.recordCapsLocked(env.caps, env.configLimit)
	if err := r.snapshotEpochError(epochs, true); err != nil {
		return nil, full, splitAdmitted, err
	}
	r.snapshotRevision = wire.Revision
	r.snapshotStructureRevision = wire.StructureRevision
	r.snapshotStructure = structure
	r.snapshotClients = identities
	return snap, full, splitAdmitted, nil
}

func (r *Remote) fetchSnapshotStructureParts(ctx context.Context, epochs snapshotEpochs, wire NodeTrafficSnapshotV1, manifestBytes int, a *snapshotdiag.Attempt) (*NodeSnapshotStructure, error) {
	if wire.StructureRevision == "" {
		return nil, fmt.Errorf("split snapshot manifest missing structureRevision")
	}
	if wire.Structure.Attachments == nil {
		return nil, fmt.Errorf("incomplete split snapshot manifest attachments")
	}
	refs := wire.Structure.InboundRefs
	if len(refs) == 0 {
		return nil, fmt.Errorf("split snapshot manifest has no inboundRefs")
	}
	if len(refs) > MaxSnapshotInboundRefs {
		return nil, fmt.Errorf("%w: manifest declared %d inbound parts (cap %d)", errSnapshotSplitSizeLimit, len(refs), MaxSnapshotInboundRefs)
	}
	refIDs := make(map[int]struct{}, len(refs))
	for _, ref := range refs {
		if ref.ID <= 0 {
			return nil, fmt.Errorf("invalid snapshot inbound ref ID %d", ref.ID)
		}
		if _, dup := refIDs[ref.ID]; dup {
			return nil, fmt.Errorf("duplicate snapshot inbound ref ID %d", ref.ID)
		}
		if !isLowerHexDigest(ref.Token) {
			return nil, fmt.Errorf("invalid snapshot inbound ref token for inbound %d", ref.ID)
		}
		refIDs[ref.ID] = struct{}{}
	}
	if len(wire.InboundTraffic) != len(refs) {
		return nil, fmt.Errorf("split snapshot inboundTraffic count %d does not match %d inboundRefs", len(wire.InboundTraffic), len(refs))
	}
	seenCounters := make(map[int]struct{}, len(wire.InboundTraffic))
	for _, counter := range wire.InboundTraffic {
		if _, declared := refIDs[counter.ID]; !declared {
			return nil, fmt.Errorf("split snapshot inboundTraffic references undeclared inbound %d", counter.ID)
		}
		if _, dup := seenCounters[counter.ID]; dup {
			return nil, fmt.Errorf("duplicate split snapshot inboundTraffic for inbound %d", counter.ID)
		}
		seenCounters[counter.ID] = struct{}{}
	}
	for _, att := range wire.Structure.Attachments {
		if att.Email == "" {
			continue
		}
		if _, declared := refIDs[att.InboundID]; !declared {
			return nil, fmt.Errorf("split snapshot attachment references undeclared inbound %d", att.InboundID)
		}
	}

	remaining := r.maxSnapshotAggregateBytes - int64(manifestBytes)
	if remaining < 0 {
		if a != nil {
			a.DecodedLimit = r.maxSnapshotAggregateBytes
		}
		return nil, fmt.Errorf("%w: manifest decoded size %d exceeds aggregate cap %d", errSnapshotSplitSizeLimit, manifestBytes, r.maxSnapshotAggregateBytes)
	}

	if a != nil {
		a.Parts = len(refs)
	}
	assembled := make([]*model.Inbound, 0, len(refs))
	for i, ref := range refs {
		if err := ctx.Err(); err != nil {
			return nil, &remoteInterruptedError{err}
		}
		r.mu.RLock()
		epochErr := r.snapshotEpochError(epochs, true)
		r.mu.RUnlock()
		if epochErr != nil {
			return nil, epochErr
		}
		if a != nil {
			a.PartOrdinal = i + 1
		}
		partCap := min(r.maxResponseBytes, remaining)
		if partCap <= 0 {
			if a != nil {
				a.DecodedLimit = r.maxSnapshotAggregateBytes
			}
			return nil, fmt.Errorf("%w: aggregate decoded budget %d exhausted before part %d/%d", errSnapshotSplitSizeLimit, r.maxSnapshotAggregateBytes, i+1, len(refs))
		}
		partPath := "panel/api/inbounds/trafficSnapshot?structurePart=" + strconv.Itoa(ref.ID) + "&partToken=" + ref.Token
		partEnv, err := r.doWithTimeoutAndLimit(ctx, http.MethodGet, partPath, nil, maxSnapshotFetchTimeout, partCap)
		if err != nil {
			var statusErr *remoteHTTPError
			if errors.As(err, &statusErr) {
				if statusErr.code == http.StatusConflict && (statusErr.apiCode == "" || statusErr.apiCode == wirecodec.SnapshotPartStaleCode) {
					return nil, fmt.Errorf("%w: part %d/%d (inbound %d)", errSnapshotPartStale, i+1, len(refs), ref.ID)
				}
				if statusErr.code == http.StatusNotFound || statusErr.code == http.StatusMethodNotAllowed {
					// Never let a part-level 404/405 trigger legacy /inbounds/list fallback.
					return nil, fmt.Errorf("snapshot structure part %d/%d rejected with HTTP %d", i+1, len(refs), statusErr.code)
				}
			}
			if errors.Is(err, errRemoteResponseTooLarge) {
				if partCap < r.maxResponseBytes {
					if a != nil {
						a.DecodedLimit = r.maxSnapshotAggregateBytes
					}
					return nil, fmt.Errorf("%w: part %d/%d exceeded aggregate cap %d: %w", errSnapshotSplitSizeLimit, i+1, len(refs), r.maxSnapshotAggregateBytes, err)
				}
				return nil, fmt.Errorf("%w: part %d/%d exceeded per-RPC cap %d: %w", errSnapshotSplitSizeLimit, i+1, len(refs), r.maxResponseBytes, err)
			}
			return nil, err
		}
		remaining -= int64(partEnv.decodedBytes)
		if remaining < 0 {
			if a != nil {
				a.DecodedLimit = r.maxSnapshotAggregateBytes
			}
			return nil, fmt.Errorf("%w: aggregate decoded budget %d exceeded on part %d/%d", errSnapshotSplitSizeLimit, r.maxSnapshotAggregateBytes, i+1, len(refs))
		}
		if partEnv.partToken != ref.Token {
			return nil, fmt.Errorf("snapshot structure part %d/%d token header mismatch", i+1, len(refs))
		}
		r.mu.RLock()
		partCapChanged := slices.Contains(partEnv.caps, wirecodec.CapTrafficSnapshot) != slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshot) ||
			slices.Contains(partEnv.caps, wirecodec.CapTrafficSnapshotStructureParts) != slices.Contains(r.nodeCaps, wirecodec.CapTrafficSnapshotStructureParts)
		epochErr = r.snapshotEpochError(epochs, true)
		r.mu.RUnlock()
		if epochErr != nil {
			return nil, epochErr
		}
		if partCapChanged {
			return nil, errSnapshotCapabilityChanged
		}
		decodeStarted := time.Now()
		var part *model.Inbound
		if partEnv.pb != nil {
			if partEnv.hasInboundStats {
				return nil, fmt.Errorf("snapshot structure part %d/%d must not carry client_stats", i+1, len(refs))
			}
			pbInbound := partEnv.pb.GetInbound()
			if pbInbound == nil {
				return nil, fmt.Errorf("snapshot structure part %d/%d missing inbound payload", i+1, len(refs))
			}
			part = InboundPartFromProto(pbInbound)
		} else {
			var decErr error
			part, decErr = decodeSnapshotInboundPart(partEnv.Obj)
			if decErr != nil {
				return nil, fmt.Errorf("decode snapshot structure part %d/%d: %w", i+1, len(refs), decErr)
			}
		}
		if a != nil {
			snapshotdiag.AddDuration(&a.Decode, time.Since(decodeStarted))
		}
		if part == nil || part.Id != ref.ID || len(part.ClientStats) > 0 {
			return nil, fmt.Errorf("snapshot structure part %d/%d returned unexpected inbound", i+1, len(refs))
		}
		assembled = append(assembled, part)
	}
	return &NodeSnapshotStructure{Inbounds: assembled, Attachments: wire.Structure.Attachments}, nil
}

func isLowerHexDigest(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (w *NodeTrafficSnapshotV1) expand(ctx context.Context, structure *NodeSnapshotStructure) (*TrafficSnapshot, error) {
	if structure.Inbounds == nil || structure.Attachments == nil {
		return nil, fmt.Errorf("incomplete traffic snapshot structure")
	}
	snap := &TrafficSnapshot{HostRules: structure.HostRules, Inbounds: make([]*model.Inbound, 0, len(structure.Inbounds)), OnlineEmails: w.OnlineEmails, OnlineTree: w.OnlineTree, ActiveInboundTree: w.ActiveInboundTree, LastOnlineMap: w.LastOnlineMap, ConfigMark: model.ConfigMark{Sequence: w.ConfigSequence, Run: w.ConfigRun}}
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
		ib.CounterEpoch = counter.CounterEpoch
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
