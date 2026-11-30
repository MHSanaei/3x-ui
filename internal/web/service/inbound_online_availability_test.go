package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestInboundOnlineAvailabilityDistinguishesEmptyFromMissing(t *testing.T) {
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
	svc.RefreshLocalOnlineClients([]string{"sidecar@example"}, []string{"sidecar"})
	if _, ok := svc.GetOnlineClientsByGuid()[guid]; ok {
		t.Fatal("sidecar traffic must not publish a local Xray sample")
	}
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("sidecar tags must not mark Xray activity as available")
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

	// Sidecar activity remains visible in the combined list. It cannot renew
	// a stale Xray sample for the per-GUID endpoints.
	process.RecordXrayOnlineSample(nil, nil, time.Now().UnixMilli()-onlineGracePeriodMs, onlineGracePeriodMs)
	svc.RefreshLocalOnlineClients([]string{"sidecar@example"}, []string{"sidecar"})
	if _, ok := svc.GetOnlineClientsByGuid()[guid]; ok {
		t.Fatal("a sidecar tick must not renew an expired Xray sample")
	}
	if _, ok := svc.GetActiveInboundsByGuid()[guid]; ok {
		t.Fatal("sidecar tags must not renew an expired Xray sample")
	}
	if got := svc.GetOnlineClients(); len(got) != 1 || got[0] != "sidecar@example" {
		t.Fatalf("combined online list lost sidecar activity: %v", got)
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
