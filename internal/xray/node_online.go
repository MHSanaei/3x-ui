package xray

import "time"

const (
	// Three normal 5s dispatch intervals. Late reports surface as stale coverage.
	nodeOnlineFreshFor = 15 * time.Second
	nodeOnlineKeepFor  = time.Minute
)

// nodeLiveAt is called under onlineMu. Unstamped entries come from the legacy setters.
func (p *Process) nodeLiveAt(id int, now time.Time) bool {
	sample, sampled := p.nodeOnlineSamples[id]
	return !sampled || now.Sub(sample.liveAt) < nodeOnlineFreshFor
}

// NodeOnlineObservation is for display only. It carries no live identities.
type NodeOnlineObservation struct {
	Status     string `json:"status" enum:"fresh,stale,unknown,expired" example:"fresh"`
	ObservedAt int64  `json:"observedAt,omitempty" example:"1735689600000"`
	Synced     int    `json:"synced" example:"5"`
	Total      int    `json:"total" example:"9"`
	Failure    string `json:"failure,omitempty" enum:"fetch,merge,lookup,canceled,skipped,unavailable" example:"fetch"`
}

type nodeOnlineSample struct {
	observation NodeOnlineObservation
	observedAt  time.Time
	liveAt      time.Time
	hostTimes   map[string]time.Time
}

// NodeOnlinePoll ties a response to the process and node generation at dispatch.
type NodeOnlinePoll struct {
	process    *Process
	nodeID     int
	generation uint64
	presence   bool
}

func (p *Process) BeginNodeOnlinePoll(nodeID int) NodeOnlinePoll {
	if p == nil {
		return NodeOnlinePoll{}
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	return p.beginNodeOnlinePollLocked(nodeID)
}

func (p *Process) beginNodeOnlinePollLocked(nodeID int) NodeOnlinePoll {
	if p.nodeOnlineGenerations == nil {
		p.nodeOnlineGenerations = make(map[int]uint64)
	}
	p.nodeOnlineSequence++
	p.nodeOnlineGenerations[nodeID] = p.nodeOnlineSequence
	return NodeOnlinePoll{process: p, nodeID: nodeID, generation: p.nodeOnlineSequence}
}

func (poll NodeOnlinePoll) Publish(p *Process, tree, active map[string][]string, ownKey string, total int, observedAt time.Time, failure string) {
	poll.publish(p, tree, active, ownKey, total, observedAt, nil, failure)
}

func (poll NodeOnlinePoll) publish(p *Process, tree, active map[string][]string, ownKey string, total int, observedAt time.Time, hostTimes map[string]time.Time, failure string) NodePresenceOutcome {
	if p == nil || p != poll.process {
		return PresenceProcessChanged
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	id := poll.nodeID
	if !poll.current(p) {
		return PresenceSuperseded
	}
	if poll.presence {
		if p.nodePresenceCapable == nil {
			p.nodePresenceCapable = make(map[int]bool)
		}
		p.nodePresenceCapable[id] = true
	}
	p.setNodeOnlineTree(id, tree)
	p.setNodeActiveInboundTree(id, active)
	p.setNodeOnlineTotal(id, total)
	if p.nodeOnlineSamples == nil {
		p.nodeOnlineSamples = make(map[int]nodeOnlineSample)
	}
	liveAt := observedAt
	for _, at := range hostTimes {
		if at.After(liveAt) {
			liveAt = at
		}
	}
	if failure != "" {
		// A fresh partial report can still attribute some live clients and inbounds.
		sample := p.nodeOnlineSamples[id]
		sample.observation.Failure = failure
		sample.liveAt = liveAt
		sample.hostTimes = hostTimes
		p.nodeOnlineSamples[id] = sample
		if poll.presence && hostTimes[ownKey].IsZero() {
			return PresenceUnavailable
		}
		return PresencePartial
	}
	p.nodeOnlineSamples[id] = nodeOnlineSample{
		observation: NodeOnlineObservation{ObservedAt: observedAt.UnixMilli(), Synced: len(tree[ownKey]), Total: total},
		observedAt:  observedAt,
		liveAt:      liveAt,
		hostTimes:   hostTimes,
	}
	// Count completeness only if the original sample is still fresh at commit.
	if poll.presence && time.Since(observedAt) >= nodeOnlineFreshFor {
		return PresenceExpired
	}
	return PresenceComplete
}

func (poll NodeOnlinePoll) Fail(p *Process, reason string) {
	if p == nil || p != poll.process {
		return
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	id := poll.nodeID
	if !poll.current(p) {
		return
	}
	p.clearNodeOnlineClients(id)
	if p.nodeOnlineSamples == nil {
		p.nodeOnlineSamples = make(map[int]nodeOnlineSample)
	}
	sample := p.nodeOnlineSamples[id]
	sample.observation.Failure = reason
	sample.liveAt = time.Time{}
	p.nodeOnlineSamples[id] = sample
}

func (p *Process) GetNodeOnlineObservations(now time.Time) map[int]NodeOnlineObservation {
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	out := make(map[int]NodeOnlineObservation, len(p.nodeOnlineSamples))
	for id, sample := range p.nodeOnlineSamples {
		out[id] = sample.at(now)
	}
	return out
}

func (sample nodeOnlineSample) at(now time.Time) NodeOnlineObservation {
	view := sample.observation
	age := now.Sub(sample.observedAt)
	switch {
	case sample.observedAt.IsZero():
		view.Status = "unknown"
	case age >= nodeOnlineKeepFor:
		view.Status = "expired"
		view.Synced, view.Total = 0, 0
	case age >= nodeOnlineFreshFor || view.Failure != "":
		view.Status = "stale"
		if view.Failure == "" {
			view.Failure = "skipped"
		}
	default:
		view.Status = "fresh"
	}
	return view
}
