package service

import (
	"context"
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// The core keeps a connection on the outbound it was opened with. One opened between the save and the change
// of the core stayed on the former outbound for as long as the node was called, which is every few seconds.
func TestNodeLeavesItsFormerOutboundOnARealCore(t *testing.T) {
	prepareV6OnlyE2E(t)
	// Each outbound leads to a server of its own, so the node's requests tell which one they took.
	first, firstHits := egressTarget(t)
	second, secondHits := egressTarget(t)
	outbound := func(tag, target string) string {
		parsed, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"protocol":"freedom","tag":%q,"settings":{"redirect":%q,"finalRules":[{"action":"allow"}]}}`, tag, parsed.Host)
	}
	storeTemplateOnPort(t, freeLoopbackPort(t), directOut+","+outbound("first", first)+","+outbound("second", second), "")
	manager := useEgressManager(t)
	node := egressNode(t, first, "first")
	svc := &XrayService{}
	if err := svc.RestartXrayFrom(true, XrayOriginPanelStartup); err != nil {
		t.Fatal(err)
	}
	ask := func() error {
		rt, err := manager.RuntimeFor(&node.Id)
		if err != nil {
			return err
		}
		_, err = rt.(*runtime.Remote).ListInboundOptions(context.Background())
		return err
	}
	for range 50 {
		if ask() == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if firstHits.Load() == 0 {
		t.Fatal("the node was never reached through its first outbound")
	}
	core := currentXrayProcess()

	node.OutboundTag = "second"
	if err := (&NodeService{}).Update(node.Id, node); err != nil {
		t.Fatal(err)
	}
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	if secondHits.Load() != 0 {
		t.Fatal("the core changed before it was told to")
	}
	if err := svc.RestartXray(false); err != nil {
		t.Fatal(err)
	}
	if currentXrayProcess() != core {
		t.Fatal("the core was restarted; the switch is no longer made on a running one")
	}
	before := firstHits.Load()
	if err := ask(); err != nil {
		t.Fatal(err)
	}
	if former, now := firstHits.Load()-before, secondHits.Load(); former != 0 || now == 0 {
		t.Fatalf("after the switch %d requests took the former outbound and %d the new one", former, now)
	}
}
