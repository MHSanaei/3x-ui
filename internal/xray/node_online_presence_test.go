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
	if got := next.PublishPresence(p, nil, nil, "peer", 0, time.Time{}, nil, true); got != PresenceUnavailable {
		t.Fatalf("missing sample = %s", got)
	}
	if p.nodeLiveAt(1, now) {
		t.Fatalf("unavailable report bumped liveAt from received timestamp")
	}

	// Re-establish a fresh baseline before verifying expired updates do not mutate state.
	freshNow := time.Now().Truncate(time.Millisecond)
	freshTree := map[string][]string{"peer": {"current"}}
	freshActive := map[string][]string{"peer": {"in-1"}}
	freshTimes := map[string]time.Time{"peer": freshNow}
	if got := next.PublishPresence(p, freshTree, freshActive, "peer", 1, freshNow, freshTimes, false); got != PresenceComplete {
		t.Fatalf("baseline fresh publish = %s", got)
	}
	baseline := p.GetNodeOnlineObservations(freshNow)[1]
	past := freshNow.Add(-NodeOnlineMaxAge)

	// An aged-out own-only report must return PresenceExpired without mutating trees or observations.
	expiredTree := map[string][]string{"peer": {"old"}}
	expiredTimes := map[string]time.Time{"peer": past}
	if got := next.PublishPresence(p, expiredTree, active, "peer", 9, past, expiredTimes, false); got != PresenceExpired {
		t.Fatalf("expired own-only at publication = %s", got)
	}
	if view := p.GetNodeOnlineObservations(freshNow)[1]; view != baseline {
		t.Fatalf("expired own-only report mutated prior observation: got=%+v want=%+v", view, baseline)
	}
	if live := p.GetOnlineClients(); len(live) != 1 || live[0] != "current" {
		t.Fatalf("expired own-only report mutated live tree: %+v", live)
	}
	if total := p.GetNodeOnlineTotals()[1]; total != 1 {
		t.Fatalf("expired own-only report mutated live own total: %d", total)
	}
	// Capability fencing must remain active even after an expired modern report.
	legacyPoll := p.BeginNodeOnlinePoll(1)
	legacyPoll.Publish(p, map[string][]string{"peer": {"legacy"}}, nil, "peer", 1, freshNow, "")
	if view := p.GetNodeOnlineObservations(freshNow)[1]; view != baseline {
		t.Fatalf("legacy publish bypassed presence capability fence: %+v", view)
	}

	// A fresh own host excludes aged-out relayed hosts without converting them into measured zero.
	mixedTree := map[string][]string{"peer": {"own-live"}, "relay": {"relay-live"}, "expired-relay": {"stale"}}
	mixedActive := map[string][]string{"peer": {"in-1"}, "relay": {"in-2"}, "expired-relay": {"in-3"}}
	mixedTimes := map[string]time.Time{"peer": freshNow, "relay": freshNow, "expired-relay": past}
	if got := next.PublishPresence(p, mixedTree, mixedActive, "peer", 1, freshNow, mixedTimes, false); got != PresenceComplete {
		t.Fatalf("fresh own with expired relay = %s", got)
	}
	mergedActive := p.GetMergedActiveInboundTrees()
	if _, leaked := mergedActive["expired-relay"]; leaked {
		t.Fatalf("aged-out relayed host leaked or turned into measured zero: %+v", mergedActive)
	}
	if len(mergedActive["relay"]) != 1 || mergedActive["relay"][0] != "in-2" {
		t.Fatalf("fresh relayed host missing from active tree: %+v", mergedActive)
	}
	// Both complete and partial expired own reports preserve a fresh authorized relay without leaking own data.
	for _, tc := range []struct {
		name    string
		at      time.Time
		partial bool
		outcome NodePresenceOutcome
	}{
		{"complete_expired_own", past, false, PresenceExpired},
		{"partial_expired_own", past, true, PresenceExpired},
		{"missing_own", time.Time{}, true, PresenceUnavailable},
	} {
		poll := p.BeginNodeOnlinePresencePoll(1)
		relayTree := map[string][]string{"peer": {"stale-own"}, "relay": {"new-relay"}}
		relayActive := map[string][]string{"peer": {"in-1"}, "relay": {"in-2"}}
		relayTimes := map[string]time.Time{"relay": freshNow}
		if !tc.at.IsZero() {
			relayTimes["peer"] = tc.at
		}
		if got := poll.PublishPresence(p, relayTree, relayActive, "peer", 9, tc.at, relayTimes, tc.partial); got != tc.outcome {
			t.Fatalf("%s = %s, want %s", tc.name, got, tc.outcome)
		}
		if _, found := p.GetNodeOnlineTotals()[1]; found {
			t.Fatalf("%s: fresh relay kept an expired or missing own total live", tc.name)
		}
		if live := p.GetOnlineClients(); len(live) != 1 || live[0] != "new-relay" {
			t.Fatalf("%s: fresh relay identities lost or contaminated: %v", tc.name, live)
		}
		if act := p.GetMergedActiveInboundTrees(); len(act) != 1 || len(act["relay"]) != 1 || act["relay"][0] != "in-2" {
			t.Fatalf("%s: active inbound tree = %+v", tc.name, act)
		}
		if after := p.GetNodeOnlineObservations(freshNow)[1]; after.ObservedAt != baseline.ObservedAt || after.Total != baseline.Total || after.Failure != "unavailable" {
			t.Fatalf("%s: did not retain last-known own observation: %+v", tc.name, after)
		}
		next = poll
	}
	if got := next.AllowLegacy(p); got != PresenceLegacyAllowed {
		t.Fatalf("valid legacy transition = %s", got)
	}
	if got := next.AllowLegacy(p); got != PresenceSuperseded {
		t.Fatalf("obsolete legacy transition = %s", got)
	}
}

func TestNodePresenceOwnTotalExpiresBeforeItsFreshRelay(t *testing.T) {
	p := NewTestProcess(nil, "")
	now := time.Now()
	own := now.Add(-NodeOnlineMaxAge + 250*time.Millisecond)
	tree := map[string][]string{"peer": {"own"}, "relay": {"relay-user"}}
	active := map[string][]string{"peer": {}, "relay": {}}
	times := map[string]time.Time{"peer": own, "relay": now}
	poll := p.BeginNodeOnlinePresencePoll(1)
	if got := poll.PublishPresence(p, tree, active, "peer", 3, own, times, false); got != PresenceComplete {
		t.Fatalf("initial publication = %s", got)
	}
	if total := p.GetNodeOnlineTotals()[1]; total != 3 {
		t.Fatalf("fresh own total = %d, want 3", total)
	}
	time.Sleep(time.Until(own.Add(NodeOnlineMaxAge)))
	if _, exists := p.GetNodeOnlineTotals()[1]; exists {
		t.Fatal("live relay prolonged the original own total")
	}
	if live := p.GetOnlineClients(); len(live) != 1 || live[0] != "relay-user" {
		t.Fatalf("own and relay identities did not expire independently: %v", live)
	}
}
