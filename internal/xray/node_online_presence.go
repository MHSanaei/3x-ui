package xray

import (
	"time"
)

const (
	NodeOnlineHeader         = "X-3x-Node-Online"
	NodeOnlineVersion        = "1"
	NodeOnlineMaxAge         = nodeOnlineFreshFor
	NodeOnlineMaxReportBytes = 768 << 10
)

// NodeOnlineReport accompanies an opted-in heartbeat.
type NodeOnlineReport struct {
	Hosts map[string]NodeOnlineHost `json:"hosts,omitempty"`
}

type NodeOnlineHost struct {
	AgeMs    int64    `json:"ageMs"`
	Emails   []string `json:"emails"`
	Active   []string `json:"active"`
	Coverage bool     `json:"coverage,omitempty"`
}

func (p *Process) BeginNodeOnlinePresencePoll(nodeID int) NodeOnlinePoll {
	if p == nil {
		return NodeOnlinePoll{}
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	if p.nodePresenceGenerations == nil {
		p.nodePresenceGenerations = make(map[int]uint64)
	}
	p.nodeOnlineSequence++
	p.nodePresenceGenerations[nodeID] = p.nodeOnlineSequence
	return NodeOnlinePoll{process: p, nodeID: nodeID, generation: p.nodeOnlineSequence, presence: true}
}

// CurrentNodeOnlinePresencePoll captures a presence fence without starting a new poll.
func (p *Process) CurrentNodeOnlinePresencePoll(nodeID int) (NodeOnlinePoll, bool) {
	if p == nil {
		return NodeOnlinePoll{}, false
	}
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	generation, exists := p.nodePresenceGenerations[nodeID]
	return NodeOnlinePoll{process: p, nodeID: nodeID, generation: generation, presence: true}, exists
}

func (poll NodeOnlinePoll) current(p *Process) bool {
	if poll.presence {
		return p.nodePresenceGenerations[poll.nodeID] == poll.generation
	}
	return !p.nodePresenceCapable[poll.nodeID] && p.nodeOnlineGenerations[poll.nodeID] == poll.generation
}

// NodePresenceOutcome describes what happened at the in-memory publication fence.
type NodePresenceOutcome string

const (
	PresenceComplete       NodePresenceOutcome = "published_complete"
	PresencePartial        NodePresenceOutcome = "published_partial"
	PresenceUnavailable    NodePresenceOutcome = "source_unavailable"
	PresenceExpired        NodePresenceOutcome = "source_expired"
	PresenceSuperseded     NodePresenceOutcome = "superseded"
	PresenceProcessChanged NodePresenceOutcome = "process_changed"
	PresenceLegacyNoFence  NodePresenceOutcome = "legacy_no_fence"
	PresenceLegacyAllowed  NodePresenceOutcome = "legacy_allowed"
)

func (poll NodeOnlinePoll) AllowLegacy(p *Process) NodePresenceOutcome {
	if p == nil || p != poll.process {
		return PresenceProcessChanged
	}
	if !poll.presence {
		return PresenceSuperseded
	}
	p.onlineMu.Lock()
	defer p.onlineMu.Unlock()
	if !poll.current(p) {
		return PresenceSuperseded
	}
	// Keep the last observation, but require a new poll from either source.
	delete(p.nodePresenceGenerations, poll.nodeID)
	delete(p.nodePresenceCapable, poll.nodeID)
	p.beginNodeOnlinePollLocked(poll.nodeID)
	return PresenceLegacyAllowed
}

func (poll NodeOnlinePoll) PublishPresence(p *Process, tree, active map[string][]string, ownKey string, total int, ownAt time.Time, hostTimes map[string]time.Time, partial bool) NodePresenceOutcome {
	failure := ""
	at := hostTimes[ownKey]
	if at.IsZero() {
		at = ownAt
	}
	if at.IsZero() || partial {
		failure = "unavailable"
	}
	return poll.publish(p, tree, active, ownKey, total, at, hostTimes, failure)
}

func (p *Process) nodeHostLiveAt(nodeID int, guid string, now time.Time) bool {
	sample := p.nodeOnlineSamples[nodeID]
	if sample.hostTimes == nil {
		return true
	}
	at := sample.hostTimes[guid]
	return !at.IsZero() && now.Sub(at) < nodeOnlineFreshFor
}

// NodeOnlineReport captures identities, active coverage and their original sample ages together.
func (p *Process) NodeOnlineReport(guid string, now time.Time, graceMs int64) NodeOnlineReport {
	if p == nil || guid == "" {
		return NodeOnlineReport{}
	}
	p.onlineMu.RLock()
	defer p.onlineMu.RUnlock()
	online := p.mergeNodeOnlineTrees(p.nodeOnlineTrees, false, now)
	active := p.mergeNodeOnlineTrees(p.nodeActiveInboundTrees, true, now)
	hosts := make(map[string]NodeOnlineHost, len(active)+1)
	for id := range p.nodeOnlineSamples {
		if !p.nodeLiveAt(id, now) {
			continue
		}
		sample := p.nodeOnlineSamples[id]
		for _, tree := range []map[string][]string{p.nodeActiveInboundTrees[id], p.nodeOnlineTrees[id]} {
			for key := range tree {
				if key == guid || !p.nodeHostLiveAt(id, key, now) {
					continue
				}
				at := sample.liveAt
				if sample.hostTimes != nil {
					at = sample.hostTimes[key]
				}
				if at.IsZero() || now.Sub(at) >= nodeOnlineFreshFor {
					continue
				}
				age := max(int64(0), now.Sub(at).Milliseconds())
				host := hosts[key]
				host.AgeMs = max(host.AgeMs, age)
				host.Emails = online[key]
				host.Active, host.Coverage = active[key]
				hosts[key] = host
			}
		}
	}
	ms := now.UnixMilli()
	if p.hasFreshXrayOnlineSample(ms, graceMs) {
		hosts[guid] = NodeOnlineHost{
			AgeMs:    max(0, ms-p.localXraySampleAt),
			Emails:   liveOnlineKeys(p.onlineClients, p.localLastOnline, p.localOnlineMinAt, ms, graceMs),
			Coverage: true,
			Active:   liveOnlineKeys(p.localActiveInbounds, p.localInboundLastActive, p.localInboundMinAt, ms, graceMs),
		}
	} else if tags := recentOnlineObservations(p.localSidecarInboundLastActive, ms, graceMs); len(tags) > 0 {
		// As with an Xray sample, the age is that of the last look, not of the first who left since.
		var last int64
		for _, tag := range tags {
			last = max(last, p.localSidecarInboundLastActive[tag])
		}
		emails := recentOnlineObservations(p.localSidecarLastOnline, ms, graceMs)
		for _, email := range emails {
			last = max(last, p.localSidecarLastOnline[email])
		}
		hosts[guid] = NodeOnlineHost{AgeMs: max(0, ms-last), Emails: emails, Coverage: true, Active: append(tags, PartialInboundActivityTag)}
	}
	return NodeOnlineReport{Hosts: hosts}
}
