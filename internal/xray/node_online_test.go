package xray

import (
	"testing"
	"time"
)

func TestNodeOnlineObservationSeparatesSamplesFromLiveAttribution(t *testing.T) {
	p := NewProcess(&Config{})
	now := time.Now()
	const id = 12
	if _, ok := p.GetNodeOnlineObservations(now)[id]; ok {
		t.Fatal("new process already has a sample")
	}
	poll := p.BeginNodeOnlinePoll(id)
	poll.Publish(p, nil, nil, "own", 0, now, "")
	if zero := p.GetNodeOnlineObservations(now)[id]; zero.Status != "fresh" || zero.Total != 0 {
		t.Fatalf("zero sample: %+v", zero)
	}
	poll = p.BeginNodeOnlinePoll(id)
	poll.Publish(p, map[string][]string{"own": {"e@x"}}, map[string][]string{"own": {"x"}}, "own", 3, now, "")
	poll = p.BeginNodeOnlinePoll(id)
	poll.Publish(p, map[string][]string{"own": {"other@x"}}, nil, "own", 1, now, "unavailable")
	if sample := p.GetNodeOnlineObservations(now)[id]; sample.Status != "stale" || sample.Total != 3 {
		t.Fatalf("partial report replaced the last complete observation: %+v", sample)
	}
	if got := p.GetMergedNodeTrees()["own"]; len(got) != 1 || got[0] != "other@x" {
		t.Fatalf("partial report lost live attribution: %v", got)
	}
	poll = p.BeginNodeOnlinePoll(id)
	poll.Fail(p, "merge")
	stale := p.GetNodeOnlineObservations(now.Add(time.Second))[id]
	if stale.Status != "stale" || stale.Failure != "merge" || stale.Total != 3 || stale.Synced != 1 {
		t.Fatalf("stale sample: %+v", stale)
	}
	if len(p.GetMergedNodeTrees()) > 0 || len(p.GetMergedActiveInboundTrees()) > 0 {
		t.Fatal("sample failure kept live online or active-inbound attribution")
	}
	if expired := p.GetNodeOnlineObservations(now.Add(time.Minute))[id]; expired.Status != "expired" || expired.Total != 0 {
		t.Fatalf("expired sample: %+v", expired)
	}
}

func TestNodeLiveReadsExpireWithoutAnotherDispatch(t *testing.T) {
	p := NewProcess(&Config{})
	now := time.Now()
	poll := p.BeginNodeOnlinePoll(1)
	poll.Publish(p, map[string][]string{"edge": {"old"}}, map[string][]string{"edge": {"tag"}}, "edge", 1, now.Add(-nodeOnlineFreshFor), "")
	if len(p.GetOnlineClients()) != 0 || len(p.GetMergedNodeTrees()) != 0 ||
		len(p.GetMergedActiveInboundTrees()) != 0 || len(p.GetNodeOnlineTotals()) != 0 {
		t.Fatal("aged sample leaked through live attribution reads")
	}
	if sample := p.GetNodeOnlineObservations(now)[1]; sample.Status != "stale" || sample.Total != 1 {
		t.Fatalf("stale presentation sample: %+v", sample)
	}
}

func TestNodeOnlineObservationRejectsInvalidatedPolls(t *testing.T) {
	p := NewProcess(&Config{})
	now := time.Unix(1000, 0)
	const id = 12
	old := p.BeginNodeOnlinePoll(id)
	p.InvalidateNodeOnlinePolls(id)
	newer := p.BeginNodeOnlinePoll(id)
	old.Publish(p, nil, nil, "own", 99, now, "")
	old.Publish(&Process{}, nil, nil, "own", 99, now, "")
	newer.Publish(p, nil, nil, "own", 3, now, "")
	old.Fail(p, "canceled")
	if fresh := p.GetNodeOnlineObservations(now)[id]; fresh.Status != "fresh" || fresh.Total != 3 {
		t.Fatalf("out-of-date poll replaced a newer sample: %+v", fresh)
	}
	p.RetainNodeOnlineClients(func(int) bool { return false })
	if _, ok := p.GetNodeOnlineObservations(now)[id]; ok {
		t.Fatal("ineligible node retained an observation")
	}
}
