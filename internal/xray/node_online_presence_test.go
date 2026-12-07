package xray

import (
	"testing"
	"time"
)

func TestNodePresenceReportPreservesSampleAgeAndCoverage(t *testing.T) {
	p := NewTestProcess(nil, "")
	now := time.Now().Truncate(time.Millisecond)
	if got := p.NodeOnlineReport("own", now, 30_000); len(got.Hosts) != 0 {
		t.Fatalf("missing sample became an observation: %+v", got)
	}
	p.RecordXrayOnlineSample(nil, nil, now.Add(-time.Second).UnixMilli(), 30_000)
	own := p.NodeOnlineReport("own", now, 30_000).Hosts["own"]
	if own.AgeMs != 1000 || own.Emails == nil || own.Active == nil || len(own.Emails) != 0 || len(own.Active) != 0 {
		t.Fatalf("measured zero or age lost: %+v", own)
	}

	// A replacement process has no Xray observation but can still report sidecar coverage.
	q := NewTestProcess(nil, "")
	q.RefreshLocalOnline([]string{"sidecar"}, []string{"tg"}, now.UnixMilli(), 30_000)
	partial := q.NodeOnlineReport("own", now.Add(time.Second), 30_000)
	sample := partial.Hosts["own"]
	if sample.AgeMs != 1000 || len(sample.Active) != 2 || sample.Active[1] != PartialInboundActivityTag {
		t.Fatalf("partial observation became measured zero: %+v", sample)
	}

	poll := p.BeginNodeOnlinePresencePoll(1)
	poll.PublishPresence(p, map[string][]string{"child": {"online"}, "grandchild": {"old"}},
		map[string][]string{"child": {}, "grandchild": {}}, "child", 1, now,
		map[string]time.Time{"child": now.Add(-14 * time.Second), "grandchild": now.Add(-time.Second)}, false)
	next := p.NodeOnlineReport("own", now.Add(2*time.Second), 30_000)
	if next.Hosts["grandchild"].AgeMs != 3000 {
		t.Fatalf("forwarded sample was refreshed: %+v", next)
	}
	if _, exists := next.Hosts["child"]; exists {
		t.Fatalf("expired descendant was relayed: %+v", next)
	}
}

func TestNodePresencePublicationOutcomes(t *testing.T) {
	p := NewTestProcess(nil, "")
	now := time.Now().Truncate(time.Millisecond)
	poll := p.BeginNodeOnlinePresencePoll(1)
	tree := map[string][]string{"peer": {}}
	active := map[string][]string{"peer": {}}
	times := map[string]time.Time{"peer": now}
	if got := poll.PublishPresence(p, tree, active, "peer", 0, now, times, false); got != PresenceComplete {
		t.Fatalf("measured zero = %s", got)
	}
	before := p.GetNodeOnlineObservations(now)[1]
	if before.Status != "fresh" || before.ObservedAt != now.UnixMilli() || before.Total != 0 {
		t.Fatalf("measured zero = %+v", before)
	}
	next := p.BeginNodeOnlinePresencePoll(1)
	if got := poll.PublishPresence(p, tree, active, "peer", 0, now, times, false); got != PresenceSuperseded {
		t.Fatalf("superseded poll = %s", got)
	}
	if got := next.PublishPresence(NewTestProcess(nil, ""), tree, active, "peer", 0, now, times, false); got != PresenceProcessChanged {
		t.Fatalf("replaced process = %s", got)
	}
	if after := p.GetNodeOnlineObservations(now)[1]; after != before {
		t.Fatalf("no-op changed observation: %+v", after)
	}
	if got := next.PublishPresence(p, tree, active, "peer", 0, now, times, true); got != PresencePartial {
		t.Fatalf("partial poll = %s", got)
	}
	if got := next.PublishPresence(p, nil, nil, "peer", 0, now, nil, true); got != PresenceUnavailable {
		t.Fatalf("missing sample = %s", got)
	}
	past := now.Add(-NodeOnlineMaxAge)
	// The previous ordering still stores the observation. The expired host
	// is stale for display and filtered out of the live tree.
	tree = map[string][]string{"peer": {"old"}, "relay": {"live"}, "expired-relay": {"expired"}}
	times = map[string]time.Time{"peer": past, "relay": now, "expired-relay": past}
	if got := next.PublishPresence(p, tree, active, "peer", 1, now, times, false); got != PresenceExpired {
		t.Fatalf("expired at publication = %s", got)
	}
	if view := p.GetNodeOnlineObservations(now)[1]; view.Status != "stale" || view.ObservedAt != past.UnixMilli() || view.Total != 1 {
		t.Fatalf("expired own sample changed the existing display semantics: %+v", view)
	}
	if live := p.GetOnlineClients(); len(live) != 1 || live[0] != "live" {
		t.Fatalf("expired own or relayed sample leaked into live tree: %+v", live)
	}
	if got := next.AllowLegacy(p); got != PresenceLegacyAllowed {
		t.Fatalf("valid legacy transition = %s", got)
	}
	if got := next.AllowLegacy(p); got != PresenceSuperseded {
		t.Fatalf("obsolete legacy transition = %s", got)
	}
}
