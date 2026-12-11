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
	ownAt       time.Time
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
		return poll.publishPresenceLocked(p, tree, active, ownKey, total, observedAt, hostTimes, failure)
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
		sample.ownAt = time.Time{}
		sample.hostTimes = hostTimes
		p.nodeOnlineSamples[id] = sample
		return PresencePartial
	}
	p.nodeOnlineSamples[id] = nodeOnlineSample{
		observation: NodeOnlineObservation{ObservedAt: observedAt.UnixMilli(), Synced: len(tree[ownKey]), Total: total},
		observedAt:  observedAt,
		liveAt:      liveAt,
		hostTimes:   hostTimes,
	}
	return PresenceComplete
}

func (poll NodeOnlinePoll) publishPresenceLocked(p *Process, tree, active map[string][]string, ownKey string, total int, observedAt time.Time, hostTimes map[string]time.Time, failure string) NodePresenceOutcome {
	id := poll.nodeID
	now := time.Now()
	expired := !observedAt.IsZero() && now.Sub(observedAt) >= nodeOnlineFreshFor
	if failure == "" && expired {
		return PresenceExpired
	}
	freshTree, freshActive, freshTimes, liveAt := filterFreshPresenceHosts(tree, active, hostTimes, now)
	if expired && len(freshTimes) == 0 {
		return PresenceExpired
	}
	ownAt := freshTimes[ownKey]
	if ownAt.IsZero() {
		total = 0
		failure = "unavailable"
	}
	p.setNodeOnlineTree(id, freshTree)
	p.setNodeActiveInboundTree(id, freshActive)
	p.setNodeOnlineTotal(id, total)
	if p.nodeOnlineSamples == nil {
		p.nodeOnlineSamples = make(map[int]nodeOnlineSample)
	}
	if failure != "" {
		sample := p.nodeOnlineSamples[id]
		sample.observation.Failure = failure
		sample.liveAt = liveAt
		sample.ownAt = ownAt
		sample.hostTimes = freshTimes
		p.nodeOnlineSamples[id] = sample
		if expired {
			return PresenceExpired
		}
		if ownAt.IsZero() {
			return PresenceUnavailable
		}
		return PresencePartial
	}
	p.nodeOnlineSamples[id] = nodeOnlineSample{
		observation: NodeOnlineObservation{ObservedAt: observedAt.UnixMilli(), Synced: len(freshTree[ownKey]), Total: total},
		observedAt:  observedAt,
		liveAt:      liveAt,
		ownAt:       ownAt,
		hostTimes:   freshTimes,
	}
	return PresenceComplete
}

func filterFreshPresenceHosts(tree, active map[string][]string, hostTimes map[string]time.Time, now time.Time) (map[string][]string, map[string][]string, map[string]time.Time, time.Time) {
	if len(hostTimes) == 0 {
		return nil, nil, nil, time.Time{}
	}
	var freshTree, freshActive map[string][]string
	var freshTimes map[string]time.Time
	var liveAt time.Time
	for key, at := range hostTimes {
		if at.IsZero() || now.Sub(at) >= nodeOnlineFreshFor {
			continue
		}
		if freshTimes == nil {
			freshTimes = make(map[string]time.Time, len(hostTimes))
		}
		freshTimes[key] = at
		if at.After(liveAt) {
			liveAt = at
		}
		if emails, ok := tree[key]; ok {
			if freshTree == nil {
				freshTree = make(map[string][]string, len(tree))
			}
			freshTree[key] = emails
		}
		if tags, ok := active[key]; ok {
			if freshActive == nil {
				freshActive = make(map[string][]string, len(active))
			}
			freshActive[key] = tags
		}
	}
	return freshTree, freshActive, freshTimes, liveAt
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
