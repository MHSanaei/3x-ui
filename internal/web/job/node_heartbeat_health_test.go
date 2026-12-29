package job

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
)

func TestHeartbeatPreservesHealthWhilePublisherIsBlocked(t *testing.T) {
	up := switchableNode(t)
	db := database.GetDB()
	if err := db.Model(&model.Node{}).Where("name = ?", "flaky").Update("down_notified", true).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.SettingService{}).SetNodeDownThreshold(3); err != nil {
		t.Fatal(err)
	}
	events := heartbeatEventReader(t)
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	entered, release := blockHeartbeatFlagWrite(t, db)
	probe := func(online bool) {
		up.Store(online)
		runHeartbeatProbe(t, j)
	}
	probe(true)
	awaitHeartbeatSignal(t, entered, "recovery did not reach the blocked publisher")

	probe(false)
	probe(false)
	probe(true)
	probe(false)
	assertQueuedHealth(t, j) // The success must reset the two-failure streak.
	probe(false)
	assertQueuedHealth(t, j)
	probe(false)
	probe(false)
	assertQueuedHealth(t, j, eventbus.EventNodeDown)
	probe(true)
	probe(false)
	want := []eventbus.EventType{eventbus.EventNodeDown, eventbus.EventNodeUp}
	assertQueuedHealth(t, j, want...)

	for len(want) < nodeHealthPendingLimit {
		for range 3 {
			probe(false)
		}
		probe(true)
		want = append(want, eventbus.EventNodeDown, eventbus.EventNodeUp)
	}
	probe(false) // This node has reached its pending transition limit.
	assertQueuedHealth(t, j, want...)
	var n model.Node
	if err := db.First(&n).Error; err != nil || n.Status != "online" {
		t.Fatalf("saturated node was probed: status=%q err=%v", n.Status, err)
	}

	release()
	j.workers.Wait()
	want = append([]eventbus.EventType{eventbus.EventNodeUp}, want...)
	if got := events(); !slices.Equal(got, want) {
		t.Fatalf("published transitions = %v, want %v", got, want)
	}
	if err := db.First(&n).Error; err != nil || n.DownNotified {
		t.Fatalf("final recovery flag was not persisted: down=%t err=%v", n.DownNotified, err)
	}
}

func TestHeartbeatPrunesDisabledHealthWithoutWebSockets(t *testing.T) {
	svc := &service.NodeService{}
	setEnable := func(n model.Node, enable bool) error { return svc.SetEnable(n.Id, enable) }
	for _, tc := range []struct {
		name         string
		disabledTick bool
		mutate       func(model.Node, bool) error
	}{
		{"disabled roster", true, setEnable},
		{"toggle between ticks", false, setEnable},
		{"update endpoint between ticks", false, func(n model.Node, enable bool) error {
			return svc.UpdateFromRequest(n.Id, &service.NodeMutationRequest{
				Name: n.Name, Scheme: n.Scheme, Address: n.Address, Port: n.Port, BasePath: n.BasePath,
				Enable: new(enable), AllowPrivateAddress: n.AllowPrivateAddress, TlsVerifyMode: n.TlsVerifyMode,
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { testHeartbeatHealthAfterToggle(t, tc.disabledTick, tc.mutate) })
	}
}

func testHeartbeatHealthAfterToggle(t *testing.T, disabledTick bool, mutate func(model.Node, bool) error) {
	t.Helper()
	up := switchableNode(t)
	up.Store(false)
	if websocket.HasClients() {
		t.Fatal("this test requires an idle websocket hub")
	}
	if err := (&service.SettingService{}).SetNodeDownThreshold(3); err != nil {
		t.Fatal(err)
	}
	events := heartbeatEventReader(t)
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	run := func() {
		j.Run()
		j.workers.Wait()
	}
	run()
	run()
	var n model.Node
	if err := database.GetDB().First(&n).Error; err != nil {
		t.Fatal(err)
	}
	if err := mutate(n, true); err != nil {
		t.Fatal(err)
	}
	if err := j.health[n.Id].ctx.Err(); err != nil {
		t.Fatalf("saving the same enabled state canceled the enrollment: %v", err)
	}
	if err := mutate(n, false); err != nil {
		t.Fatal(err)
	}
	if disabledTick {
		run()
	}
	if err := mutate(n, true); err != nil {
		t.Fatal(err)
	}
	run()
	if got := events(); len(got) != 0 {
		t.Fatalf("one failure after re-enable reused an obsolete streak: %v", got)
	}
	run()
	run()
	if got := events(); !slices.Equal(got, []eventbus.EventType{eventbus.EventNodeDown}) {
		t.Fatalf("new enrollment did not reach its own threshold: %v", got)
	}
}

func TestHeartbeatDiscardsDetachedTransitionAfterDisable(t *testing.T) {
	up := switchableNode(t)
	up.Store(false)
	if err := (&service.SettingService{}).SetNodeDownThreshold(1); err != nil {
		t.Fatal(err)
	}
	events := heartbeatEventReader(t)
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	db := database.GetDB()
	entered, release := blockHeartbeatFlagWrite(t, db)
	runHeartbeatProbe(t, j)
	awaitHeartbeatSignal(t, entered, "down event did not reach the blocked publisher")
	var n model.Node
	if err := db.First(&n).Error; err != nil {
		t.Fatal(err)
	}
	svc := &service.NodeService{}
	if err := svc.SetEnable(n.Id, false); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetEnable(n.Id, true); err != nil {
		t.Fatal(err)
	}
	up.Store(true)
	runHeartbeatProbe(t, j)
	release()
	j.workers.Wait()
	if got := events(); len(got) != 0 {
		t.Fatalf("an obsolete enrollment published a transition: %v", got)
	}
	if err := db.First(&n).Error; err != nil || n.DownNotified {
		t.Fatalf("obsolete enrollment changed the persisted flag: down=%t err=%v", n.DownNotified, err)
	}
}

func runHeartbeatProbe(t *testing.T, j *NodeHeartbeatJob) {
	t.Helper()
	j.Run()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		j.dispatch.Lock()
		idle := len(j.probes.active) == 0 && len(j.probes.queue) == 0
		j.dispatch.Unlock()
		if idle {
			return
		}
		select {
		case <-timer.C:
			t.Fatal("heartbeat did not finish while publication was delayed")
		case <-tick.C:
		}
	}
}

func assertQueuedHealth(t *testing.T, j *NodeHeartbeatJob, want ...eventbus.EventType) {
	t.Helper()
	j.dispatch.Lock()
	defer j.dispatch.Unlock()
	var got []eventbus.EventType
	for _, tr := range j.transitions {
		got = append(got, tr.event.Type)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("queued transitions = %v, want %v", got, want)
	}
}

func blockHeartbeatFlagWrite(t *testing.T, db *gorm.DB) (<-chan struct{}, func()) {
	t.Helper()
	const name = "test:blocked-heartbeat-flag"
	entered, released := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	var once sync.Once
	if err := db.Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		values, _ := tx.Statement.Dest.(map[string]any)
		if _, ok := values["down_notified"]; ok && tx.Statement.Table == "nodes" {
			once.Do(func() {
				close(entered)
				<-released
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return entered, release
}

func heartbeatEventReader(t *testing.T) func() []eventbus.EventType {
	t.Helper()
	const fence eventbus.EventType = "test.heartbeat-fence"
	bus := eventbus.New(0)
	prev := EventBus
	EventBus = bus
	t.Cleanup(func() { EventBus = prev; bus.Stop() })
	delivered := make(chan eventbus.EventType, 32)
	bus.Subscribe("test-heartbeat", func(e eventbus.Event) { delivered <- e.Type })
	return func() []eventbus.EventType {
		bus.Publish(eventbus.Event{Type: fence})
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		var events []eventbus.EventType
		for {
			select {
			case e := <-delivered:
				if e == fence {
					return events
				}
				events = append(events, e)
			case <-timer.C:
				t.Fatal("heartbeat events did not drain")
			}
		}
	}
}

// coreSwitch is a panel whose own core has or lacks the way to a pinned node.
type coreSwitch struct{ down atomic.Bool }

func (c *coreSwitch) NodeEgressProxyURL(int, string) (string, error) {
	if c.down.Load() {
		return "", fmt.Errorf("refused: %w", service.ErrNodeEgressDown)
	}
	return "", nil
}

// A restart of the core here says nothing about the nodes behind its outbounds.
func TestHeartbeatWaitsForTheCoreThatLeadsToTheNode(t *testing.T) {
	switchableNode(t)
	db := database.GetDB()
	if err := db.Model(&model.Node{}).Where("name = ?", "flaky").Update("outbound_tag", "proxy").Error; err != nil {
		t.Fatal(err)
	}
	core := &coreSwitch{}
	runtime.GetManager().SetNodeEgressResolver(core)
	events := heartbeatEventReader(t)
	j := NewNodeHeartbeatJob()
	t.Cleanup(j.Close)
	beat := func(coreDown bool) model.Node {
		core.down.Store(coreDown)
		j.Run()
		j.workers.Wait()
		var n model.Node
		if err := db.First(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	beat(false)
	for _, coreDown := range []bool{true, true, false, true} {
		if n := beat(coreDown); n.Status != "online" || n.LastError != "" {
			t.Fatalf("with the core down %t for a moment the node is %q: %s", coreDown, n.Status, n.LastError)
		}
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("a restart of the core sent %v", got)
	}

	n := beat(true)
	j.health[n.Id].egressDownSince = time.Now().Add(-nodeEgressGrace)
	if n = beat(true); n.Status != "offline" || !strings.Contains(n.LastError, service.ErrNodeEgressDown.Error()) {
		t.Fatalf("the core stays down and the node is %q: %s", n.Status, n.LastError)
	}
	if n = beat(false); n.Status != "online" {
		t.Fatalf("the core is back and the node is %q: %s", n.Status, n.LastError)
	}
	if n = beat(true); n.Status != "online" {
		t.Fatalf("the next restart of the core leaves the node %q: %s", n.Status, n.LastError)
	}
	if got, want := events(), []eventbus.EventType{eventbus.EventNodeDown, eventbus.EventNodeUp}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}
