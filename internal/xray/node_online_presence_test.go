package xray

import (
	"slices"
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

func TestNodePresenceCachedSlicesExpireWithoutNewPoll(t *testing.T) {
	p := NewTestProcess(nil, "")
	base := time.Now().Truncate(time.Millisecond)
	const grace int64 = 20_000

	p.RecordXrayOnlineSample([]string{"old@x"}, []string{"in-old"}, base.UnixMilli(), grace)
	p.RecordXrayOnlineSample([]string{"fresh@x"}, []string{"in-fresh"}, base.Add(10*time.Second).UnixMilli(), grace)

	at := base.Add(21 * time.Second)
	own, ok := p.NodeOnlineReport("own", at, grace).Hosts["own"]
	if !ok {
		t.Fatal("expected fresh own host at T0+21s from T0+10s poll")
	}
	if own.AgeMs != 11_000 {
		t.Fatalf("own.AgeMs = %d, want 11000", own.AgeMs)
	}
	if slices.Contains(own.Emails, "old@x") || !slices.Contains(own.Emails, "fresh@x") {
		t.Fatalf("own.Emails = %v, want only fresh@x without expired old@x", own.Emails)
	}
	if slices.Contains(own.Active, "in-old") || !slices.Contains(own.Active, "in-fresh") {
		t.Fatalf("own.Active = %v, want only in-fresh without expired in-old", own.Active)
	}
	emails, tags := p.LocalOnlineSnapshot(at.UnixMilli(), grace)
	if slices.Contains(emails, "old@x") || !slices.Contains(emails, "fresh@x") ||
		slices.Contains(tags, "in-old") || !slices.Contains(tags, "in-fresh") {
		t.Fatalf("LocalOnlineSnapshot = %v / %v, want only fresh observations", emails, tags)
	}
}

func TestNodePresenceOutOfOrderSampleDoesNotRewindCoverage(t *testing.T) {
	p := NewTestProcess(nil, "")
	now := time.Now().Truncate(time.Millisecond)
	const grace int64 = 20_000

	p.RecordXrayOnlineSample([]string{"newer@x"}, []string{"in-new"}, now.Add(-2*time.Second).UnixMilli(), grace)
	p.RecordXrayOnlineSample([]string{"older@x"}, []string{"in-old"}, now.Add(-10*time.Second).UnixMilli(), grace)

	own := p.NodeOnlineReport("own", now, grace).Hosts["own"]
	if own.AgeMs != 2_000 {
		t.Fatalf("out-of-order replay rewound coverage age: got %d, want 2000", own.AgeMs)
	}
}

func TestRecordXrayOnlineObservationsTruthfulAgeAndCoverage(t *testing.T) {
	const grace int64 = 20_000
	base := time.Now().Truncate(time.Millisecond)

	t.Run("stale traffic 25s old does not revive or certify fresh host while fresh connections remain positive", func(t *testing.T) {
		p := NewTestProcess(nil, "")
		at := base.Add(25 * time.Second)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"old@x", "both@x"},
			TrafficInboundTags: []string{"in-old"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
			ConnectionEmails:   []string{"both@x", "conn@x"},
			ConnectionAt:       at.UnixMilli(),
			HasConnections:     true,
		}, at.UnixMilli(), grace)

		if got := p.NodeOnlineReport("own", at, grace).Hosts; len(got) != 0 {
			t.Fatalf("stale traffic certified own host: %+v", got)
		}
		if emails, tags := p.LocalOnlineSnapshot(at.UnixMilli(), grace); emails != nil || tags != nil {
			t.Fatalf("stale traffic leaked snapshot: %v / %v", emails, tags)
		}
		assertSameSet(t, "fresh local connections", p.GetOnlineClientsAt(at, grace), []string{"both@x", "conn@x"})
		assertSameSet(t, "fresh local online", p.GetLocalOnlineClientsAt(at.UnixMilli(), grace), []string{"both@x", "conn@x"})
		if expired := p.GetOnlineClientsAt(at.Add(20*time.Second), grace); expired != nil {
			t.Fatalf("connection observations did not expire at exact grace: %v", expired)
		}
	})

	t.Run("delayed traffic 10s old keeps original coverage age and newer duplicate wins", func(t *testing.T) {
		p := NewTestProcess(nil, "")
		at10 := base.Add(10 * time.Second)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"old@x", "both@x"},
			TrafficInboundTags: []string{"in-old"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
			ConnectionEmails:   []string{"both@x", "conn@x"},
			ConnectionAt:       at10.UnixMilli(),
			HasConnections:     true,
		}, at10.UnixMilli(), grace)

		own10, ok := p.NodeOnlineReport("own", at10, grace).Hosts["own"]
		if !ok || own10.AgeMs != 10_000 {
			t.Fatalf("at T0+10s own = %+v (ok=%t), want AgeMs=10000", own10, ok)
		}
		assertSameSet(t, "at T0+10s emails", own10.Emails, []string{"old@x", "both@x", "conn@x"})
		assertSameSet(t, "at T0+10s active", own10.Active, []string{"in-old"})

		own15, ok := p.NodeOnlineReport("own", base.Add(15*time.Second), grace).Hosts["own"]
		if !ok || own15.AgeMs != 15_000 {
			t.Fatalf("at T0+15s own = %+v (ok=%t), want AgeMs=15000", own15, ok)
		}

		at20 := base.Add(20 * time.Second)
		if got := p.NodeOnlineReport("own", at20, grace).Hosts; len(got) != 0 {
			t.Fatalf("at T0+20s expired coverage remained live: %+v", got)
		}
		assertSameSet(t, "at T0+20s newer duplicate and conn survive", p.GetOnlineClientsAt(at20, grace), []string{"both@x", "conn@x"})
		if expired := p.GetOnlineClientsAt(base.Add(30*time.Second), grace); expired != nil {
			t.Fatalf("at T0+30s connection observations did not expire: %v", expired)
		}
	})

	t.Run("new idle full poll does not conflate historical grace entries and ages them out without another poll", func(t *testing.T) {
		p := NewTestProcess(nil, "")
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"old@x"},
			TrafficInboundTags: []string{"in-old"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
		}, base.UnixMilli(), grace)

		at12 := base.Add(12 * time.Second)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficAt:          at12.UnixMilli(),
			HasTrafficCoverage: true,
		}, at12.UnixMilli(), grace)

		own12 := p.NodeOnlineReport("own", at12, grace).Hosts["own"]
		if own12.AgeMs != 0 || !slices.Contains(own12.Emails, "old@x") || !slices.Contains(own12.Active, "in-old") {
			t.Fatalf("at T0+12s idle poll = %+v, want AgeMs=0 with historical grace entries", own12)
		}

		at20 := base.Add(20 * time.Second)
		own20, ok := p.NodeOnlineReport("own", at20, grace).Hosts["own"]
		if !ok || own20.AgeMs != 8_000 || own20.Emails == nil || len(own20.Emails) != 0 || own20.Active == nil || len(own20.Active) != 0 {
			t.Fatalf("at T0+20s idle poll = %+v (ok=%t), want AgeMs=8000 and explicit empty slices", own20, ok)
		}
	})

	t.Run("zero future equal out-of-order and empty-connection-only samples behave conservatively", func(t *testing.T) {
		p := NewTestProcess(nil, "")
		for _, sample := range []XrayOnlineSample{
			{TrafficEmails: []string{"z@x"}, TrafficAt: 0, HasTrafficCoverage: true},
			{TrafficEmails: []string{"f@x"}, TrafficAt: base.Add(time.Second).UnixMilli(), HasTrafficCoverage: true},
			{ConnectionEmails: []string{}, ConnectionAt: base.UnixMilli(), HasConnections: true},
		} {
			p.RecordXrayOnlineObservations(sample, base.UnixMilli(), grace)
		}
		if got := p.NodeOnlineReport("own", base, grace).Hosts; len(got) != 0 {
			t.Fatalf("invalid or connection-only samples certified host: %+v", got)
		}
		if got := p.GetOnlineClientsAt(base, grace); got != nil {
			t.Fatalf("invalid samples populated online clients: %v", got)
		}

		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"alice@x"},
			TrafficInboundTags: []string{"in-a"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
		}, base.UnixMilli(), grace)
		// Equal-time and out-of-order replays must not extend grace or shorten newer timestamps.
		at5 := base.Add(5 * time.Second)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"alice@x"},
			TrafficInboundTags: []string{"in-a"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
		}, at5.UnixMilli(), grace)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"alice@x"},
			TrafficInboundTags: []string{"in-a"},
			TrafficAt:          base.Add(-2 * time.Second).UnixMilli(),
			HasTrafficCoverage: true,
		}, at5.UnixMilli(), grace)
		if got := p.NodeOnlineReport("own", base.Add(20*time.Second), grace).Hosts; len(got) != 0 {
			t.Fatalf("replay extended grace past T0+20s: %+v", got)
		}
	})

	t.Run("sidecar partial fallback keeps independent ages without mixing xray-only connection emails", func(t *testing.T) {
		p := NewTestProcess(nil, "")
		at24 := base.Add(24 * time.Second)
		at25 := base.Add(25 * time.Second)
		p.RefreshLocalOnline([]string{"tuic@x"}, []string{"tuic-in"}, at24.UnixMilli(), grace)
		p.RecordXrayOnlineObservations(XrayOnlineSample{
			TrafficEmails:      []string{"old-xray@x"},
			TrafficInboundTags: []string{"vless-in"},
			TrafficAt:          base.UnixMilli(),
			HasTrafficCoverage: true,
			ConnectionEmails:   []string{"xray-conn@x"},
			ConnectionAt:       at25.UnixMilli(),
			HasConnections:     true,
		}, at25.UnixMilli(), grace)

		own, ok := p.NodeOnlineReport("own", at25, grace).Hosts["own"]
		if !ok || own.AgeMs != 1_000 {
			t.Fatalf("sidecar partial own = %+v (ok=%t), want AgeMs=1000", own, ok)
		}
		assertSameSet(t, "sidecar partial emails exclude xray-only conn", own.Emails, []string{"tuic@x"})
		assertSameSet(t, "sidecar partial active tags", own.Active, []string{"tuic-in", PartialInboundActivityTag})
		assertSameSet(t, "flat local includes both sidecar and fresh xray conn", p.GetOnlineClientsAt(at25, grace), []string{"tuic@x", "xray-conn@x"})
	})
}
