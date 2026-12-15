package service

import (
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundOnlineAvailabilityDistinguishesEmptyFromMissing(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("online_availability")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupConflictDB(t)
	process := useOnlineTestProcess(t)
	svc := &InboundService{}
	guid := svc.panelGuid()
	if guid == "" {
		t.Fatal("test panel has no GUID")
	}

	process.RefreshLocalOnline(nil, nil, time.Now().UnixMilli(), onlineGracePeriodMs)
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("pruning before a local poll must not publish a known-empty result")
	}
	process = xray.NewTestProcess(nil, "")
	xrayState.replace(process)
	svc.RefreshLocalOnlineClients([]string{}, []string{})
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("an idle sidecar tick must not publish activity on a replacement core")
	}
	process.RecordXrayOnlineSample(nil, nil, time.Now().UnixMilli(), onlineGracePeriodMs)
	assertEmpty := func(signal map[string][]string, key string) {
		t.Helper()
		values, ok := signal[key]
		if !ok || values == nil || len(values) != 0 {
			t.Fatalf("expected an explicit empty list for %v in %v", key, signal)
		}
	}
	assertEmpty(svc.GetOnlineClientsByGuid(), guid)
	assertEmpty(svc.GetActiveInboundsByGuid(), guid)

	// Out-of-order older samples must not rewind a fresh process.
	now := time.Now().UnixMilli()
	process.RecordXrayOnlineSample([]string{"older@example"}, []string{"older"}, now-onlineGracePeriodMs, onlineGracePeriodMs)
	if !svc.HasFreshXrayOnlineSample() {
		t.Fatal("out-of-order stale sample rewound an already fresh Xray sample")
	}

	// A recently observed sidecar remains attributable while the Xray sample
	// is stale. The reserved tag marks this as a partial report.
	process = xray.NewTestProcess(nil, "")
	xrayState.replace(process)
	process.RecordXrayOnlineSample([]string{"xray@example"}, []string{"xray"}, now-onlineGracePeriodMs, onlineGracePeriodMs)
	svc.RefreshLocalOnlineClients([]string{"sidecar@example"}, []string{"sidecar"})
	if got := svc.GetOnlineClientsByGuid()[guid]; !slices.Equal(got, []string{"sidecar@example"}) {
		t.Fatalf("partial report lost the sidecar or retained expired Xray clients: %v", got)
	}
	tags := svc.GetActiveInboundsByGuid()[guid]
	if len(tags) != 2 || !slices.Contains(tags, "sidecar") || !slices.Contains(tags, xray.PartialInboundActivityTag) {
		t.Fatalf("want only the sidecar tag and the partial report marker, got %v", tags)
	}
	if got := svc.GetOnlineClients(); !slices.Equal(got, []string{"sidecar@example"}) {
		t.Fatalf("combined online list lost sidecar activity: %v", got)
	}
	process.RefreshLocalOnline(nil, nil, now+onlineGracePeriodMs+1000, onlineGracePeriodMs)
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("expired sidecar observations must not keep the partial report")
	}

	xrayState.replace(xray.NewTestProcess(nil, ""))
	if _, ok := svc.GetOnlineClientsByGuid()[guid]; ok {
		t.Fatal("replacement core has not reported online clients yet")
	}
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("replacement core has not reported active inbounds yet")
	}

	svc.SetNodeOnlineTree(5, map[string][]string{"remote": {}})
	currentXrayProcess().SetNodeActiveInboundTree(5, map[string][]string{"remote": {}})
	assertEmpty(svc.GetOnlineClientsByGuid(), "remote")
	assertEmpty(svc.GetActiveInboundsByGuid(), "remote")
	svc.ClearNodeOnlineClients(5)
	if _, ok := svc.GetOnlineClientsByGuid()["remote"]; ok {
		t.Fatal("remote timeout must remove the stale online result")
	}
	if _, ok := svc.GetActiveInboundsByGuid()["remote"]; ok {
		t.Fatal("remote timeout must remove the stale active-inbound result")
	}
}

func TestInboundOnlineExpiryAndMasterPresenceRejection(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("online_expiry_master")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	db := initNodeSnapshotDB(t, t.TempDir()+"/presence.db")
	svc := &InboundService{}

	// Flat GetOnlineClients must age out expired local entries without another poll.
	staleCore := xray.NewTestProcess(nil, "")
	t.Cleanup(SetXrayProcessForTest(staleCore))
	oldAt := time.Now().Add(-25 * time.Second).UnixMilli()
	staleCore.RecordXrayOnlineSample([]string{"expired@example"}, []string{"in-old"}, oldAt, onlineGracePeriodMs)
	if got := svc.GetOnlineClients(); len(got) != 0 {
		t.Fatalf("GetOnlineClients retained expired local client without new poll: %v", got)
	}

	// Master validates truthful AgeMs from a delayed local traffic sample (T0 committed at T0+10s).
	masterCore := useOnlineTestProcess(t)
	node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer-1"}
	seedNodeRow(t, db, &node)
	createNodeInboundWithClient(t, db, node.Id, "n1-in1", 42511, "active@example")

	peerCore := xray.NewTestProcess(nil, "")
	now := time.Now().Truncate(time.Millisecond)
	t0 := now.Add(-10 * time.Second)
	peerCore.RecordXrayOnlineObservations(xray.XrayOnlineSample{
		TrafficEmails:      []string{"active@example"},
		TrafficInboundTags: []string{"in1"},
		TrafficAt:          t0.UnixMilli(),
		HasTrafficCoverage: true,
		ConnectionEmails:   []string{"active@example"},
		ConnectionAt:       now.UnixMilli(),
		HasConnections:     true,
	}, now.UnixMilli(), onlineGracePeriodMs)

	poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	report10 := peerCore.NodeOnlineReport(node.Guid, now, onlineGracePeriodMs)
	attempt10, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, &report10, now)
	if err != nil || attempt10.Outcome != xray.PresenceComplete {
		t.Fatalf("at T0+10s publish = %+v, %v, want PresenceComplete", attempt10, err)
	}
	obs := masterCore.GetNodeOnlineObservations(now)[node.Id]
	if obs.ObservedAt != t0.UnixMilli() {
		t.Fatalf("master ObservedAt = %d, want original T0 %d", obs.ObservedAt, t0.UnixMilli())
	}

	// At T0+15s the sample reaches NodeOnlineMaxAge and master must reject it as expired.
	peerCore15 := xray.NewTestProcess(nil, "")
	t0Expired := now.Add(-xray.NodeOnlineMaxAge)
	peerCore15.RecordXrayOnlineObservations(xray.XrayOnlineSample{
		TrafficEmails:      []string{"active@example"},
		TrafficInboundTags: []string{"in1"},
		TrafficAt:          t0Expired.UnixMilli(),
		HasTrafficCoverage: true,
		ConnectionEmails:   []string{"active@example"},
		ConnectionAt:       now.UnixMilli(),
		HasConnections:     true,
	}, now.UnixMilli(), onlineGracePeriodMs)
	report15 := peerCore15.NodeOnlineReport(node.Guid, now, onlineGracePeriodMs)
	poll2, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	attempt15, err := svc.PublishNodePresence(t.Context(), &node, poll2, node.Guid, &report15, now)
	if err != nil || attempt15.Outcome != xray.PresenceExpired {
		t.Fatalf("at T0+15s publish = %+v, %v, want PresenceExpired", attempt15, err)
	}

	// When traffic is 25s old, even with a fresh connection signal, peer report omits own host.
	stalePeer := xray.NewTestProcess(nil, "")
	stalePeer.RecordXrayOnlineObservations(xray.XrayOnlineSample{
		TrafficEmails:      []string{"active@example"},
		TrafficInboundTags: []string{"in1"},
		TrafficAt:          now.Add(-25 * time.Second).UnixMilli(),
		HasTrafficCoverage: true,
		ConnectionEmails:   []string{"active@example"},
		ConnectionAt:       now.UnixMilli(),
		HasConnections:     true,
	}, now.UnixMilli(), onlineGracePeriodMs)
	report25 := stalePeer.NodeOnlineReport(node.Guid, now, onlineGracePeriodMs)
	poll3, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	attempt25, err := svc.PublishNodePresence(t.Context(), &node, poll3, node.Guid, &report25, now)
	if err != nil || attempt25.Outcome != xray.PresenceUnavailable {
		t.Fatalf("at T0+25s publish = %+v, %v, want PresenceUnavailable", attempt25, err)
	}

	// Legacy snapshot consumer preserves kernel-only flat total/availability and rejects nil fallback.
	legacyCore := useOnlineTestProcess(t)
	kernelSnap := &runtime.TrafficSnapshot{
		OnlineTree:        map[string][]string{},
		OnlineEmails:      []string{"awg@example"},
		ActiveInboundTree: map[string][]string{},
	}
	ownTotal := reportedOwnOnlineTotal(kernelSnap, node.Guid)
	if ownTotal != 1 {
		t.Fatalf("kernel-only reportedOwnOnlineTotal = %d, want 1", ownTotal)
	}
	legacyPoll := svc.BeginNodeOnlinePoll(node.Id)
	publishNodeSnapshotOnline(t.Context(), &legacyPoll, kernelSnap, node, nil, now, ownTotal, "")
	legacyObs := legacyCore.GetNodeOnlineObservations(now)[node.Id]
	if legacyObs.Status != "fresh" || legacyObs.Total != 1 {
		t.Fatalf("kernel-only legacy snapshot obs = %+v, want status=fresh total=1", legacyObs)
	}

	emptyCore := useOnlineTestProcess(t)
	unavailableSnap := &runtime.TrafficSnapshot{
		OnlineTree:        map[string][]string{},
		OnlineEmails:      nil,
		ActiveInboundTree: map[string][]string{},
	}
	if got := reportedOwnOnlineTotal(unavailableSnap, node.Guid); got != 0 {
		t.Fatalf("unavailable reportedOwnOnlineTotal = %d, want 0", got)
	}
	unavailablePoll := svc.BeginNodeOnlinePoll(node.Id)
	publishNodeSnapshotOnline(t.Context(), &unavailablePoll, unavailableSnap, node, nil, now, 0, "")
	unavailableObs := emptyCore.GetNodeOnlineObservations(now)[node.Id]
	if unavailableObs.Status != "unknown" || unavailableObs.Failure != "unavailable" || unavailableObs.Total != 0 {
		t.Fatalf("unavailable legacy snapshot obs = %+v, want status=unknown failure=unavailable total=0", unavailableObs)
	}
}
