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
