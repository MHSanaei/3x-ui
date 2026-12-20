package job

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// routingPeer plays a node panel's routing endpoint and keeps every push it got.
type routingPeer struct {
	srv *httptest.Server

	mu     sync.Mutex
	caps   string
	status int
	refuse string
	pushes []string
}

func startRoutingPeer(t *testing.T) *routingPeer {
	t.Helper()
	peer := &routingPeer{caps: wirecodec.NodeCaps, status: http.StatusOK}
	peer.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer.mu.Lock()
		defer peer.mu.Unlock()
		w.Header().Set(wirecodec.CapsHeader, peer.caps)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case "/panel/api/xray/masterRouting":
			var push struct {
				MasterGuid string          `json:"masterGuid"`
				Rules      json.RawMessage `json:"rules"`
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &push)
			peer.pushes = append(peer.pushes, string(push.Rules))
			if peer.status != http.StatusOK {
				w.WriteHeader(peer.status)
				return
			}
			if peer.refuse != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "msg": peer.refuse})
				return
			}
			rules, _ := service.ActiveSharedRoutingRules(push.Rules)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": map[string]string{"hash": service.SharedRoutingHash(rules)}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(peer.srv.Close)
	return peer
}

func (p *routingPeer) set(change func(*routingPeer)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change(p)
}

func (p *routingPeer) takePushes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.pushes
	p.pushes = nil
	return out
}

func (p *routingPeer) enroll(t *testing.T, name string) int {
	t.Helper()
	parsed, err := url.Parse(p.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(parsed.Port())
	node := &model.Node{
		Name: name, Scheme: parsed.Scheme, Address: parsed.Hostname(), Port: port, BasePath: "/",
		ApiToken: "test-token", Enable: true, AllowPrivateAddress: true, Status: "online", Guid: name + "-guid",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatal(err)
	}
	return node.Id
}

type routingSyncFixture struct {
	t   *testing.T
	job *NodeTrafficSyncJob
	mgr *runtime.Manager
	now time.Time
}

func newRoutingSyncFixture(t *testing.T) *routingSyncFixture {
	t.Helper()
	initNodeConfigSyncTestDB(t)
	// On PostgreSQL the package shares one schema: drop the nodes and policy of earlier tests.
	if err := database.GetDB().Where("1 = 1").Delete(&model.Node{}).Error; err != nil {
		t.Fatalf("clear nodes: %v", err)
	}
	if err := database.GetDB().Where("key = ?", "nodeRoutingRules").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("reset the shared rules: %v", err)
	}
	service.InvalidateSettingsCache()
	mgr := runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}})
	runtime.SetManager(mgr)
	t.Cleanup(func() { runtime.SetManager(nil) })
	job := NewNodeTrafficSyncJob()
	t.Cleanup(job.Close)
	return &routingSyncFixture{t: t, job: job, mgr: mgr, now: time.Now()}
}

// tick runs one dispatch the way the cron does, after moving the clock forward.
func (f *routingSyncFixture) tick(after time.Duration) {
	f.t.Helper()
	f.now = f.now.Add(after)
	nodes, err := f.job.nodeService.ListOperational()
	if err != nil {
		f.t.Fatalf("list nodes: %v", err)
	}
	f.job.dispatch.Lock()
	f.job.dispatchRouting(f.mgr, nodes, f.now)
	f.job.dispatch.Unlock()
	f.job.workers.Wait()
}

func (f *routingSyncFixture) save(rules string, nodeIDs ...int) string {
	f.t.Helper()
	shared, err := f.job.nodeService.SaveSharedRouting(json.RawMessage(rules), nodeIDs)
	if err != nil {
		f.t.Fatalf("save shared routing: %v", err)
	}
	return shared.Hash
}

func (f *routingSyncFixture) record(id int) (hash, reason string) {
	f.t.Helper()
	var node model.Node
	if err := database.GetDB().Take(&node, id).Error; err != nil {
		f.t.Fatalf("load node %d: %v", id, err)
	}
	return node.RoutingHash, node.RoutingError
}

func (f *routingSyncFixture) wantRecord(id int, hash, reason string) {
	f.t.Helper()
	if gotHash, gotReason := f.record(id); gotHash != hash || gotReason != reason {
		f.t.Fatalf("node %d record = (%q, %q), want (%q, %q)", id, gotHash, gotReason, hash, reason)
	}
}

func wantPushes(t *testing.T, peer *routingPeer, want ...string) {
	t.Helper()
	got := peer.takePushes()
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Fatalf("pushes = %v, want %v", got, want)
	}
}

const (
	blockAds = `[{"domain":["geosite:category-ads-all"],"outboundTag":"blocked"}]`
	blockCN  = `[{"ip":["geoip:cn"],"outboundTag":"blocked"}]`
)

func TestRoutingSyncDeliversOnceThenOnlyVerifies(t *testing.T) {
	f := newRoutingSyncFixture(t)
	selected, bystander := startRoutingPeer(t), startRoutingPeer(t)
	id := selected.enroll(t, "selected")
	bystander.enroll(t, "bystander")
	hash := f.save(blockAds, id)

	f.tick(0)
	wantPushes(t, selected, blockAds)
	wantPushes(t, bystander)
	f.wantRecord(id, hash, "")

	f.tick(nodeRoutingVerifyInterval - time.Second)
	wantPushes(t, selected)

	// The periodic verify is what repairs a node that was restored without its rules.
	f.tick(2 * time.Second)
	wantPushes(t, selected, blockAds)
	f.wantRecord(id, hash, "")
}

func TestRoutingSyncReachesANodeThatWasOfflineWhenThePolicyWasSaved(t *testing.T) {
	f := newRoutingSyncFixture(t)
	peer := startRoutingPeer(t)
	id := peer.enroll(t, "late")
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", id).Update("status", "offline").Error; err != nil {
		t.Fatal(err)
	}
	hash := f.save(blockAds, id)

	f.tick(0)
	wantPushes(t, peer)
	f.wantRecord(id, "", "")

	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", id).Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	f.tick(5 * time.Second)
	wantPushes(t, peer, blockAds)
	f.wantRecord(id, hash, "")
}

func TestRoutingSyncRemovesRulesFromADeselectedNode(t *testing.T) {
	f := newRoutingSyncFixture(t)
	peer := startRoutingPeer(t)
	id := peer.enroll(t, "leaving")
	hash := f.save(blockAds, id)
	f.tick(0)
	f.wantRecord(id, hash, "")
	peer.takePushes()

	f.save(blockAds)
	f.tick(5 * time.Second)
	wantPushes(t, peer, `[]`)
	f.wantRecord(id, "", "")

	// A node that holds nothing and is not selected is never contacted again.
	f.tick(nodeRoutingVerifyInterval + time.Second)
	wantPushes(t, peer)
}

func TestRoutingSyncRecordsARefusalAndRetriesOnAnEdit(t *testing.T) {
	f := newRoutingSyncFixture(t)
	peer := startRoutingPeer(t)
	id := peer.enroll(t, "strict")
	old := f.save(blockAds, id)
	f.tick(0)
	peer.takePushes()

	peer.set(func(p *routingPeer) { p.refuse = `outbound "warp" does not exist on this node` })
	f.save(blockCN, id)
	f.tick(5 * time.Second)
	wantPushes(t, peer, blockCN)
	f.wantRecord(id, old, `outbound "warp" does not exist on this node`)

	f.tick(nodeRoutingRetryInterval - time.Second)
	wantPushes(t, peer)
	f.tick(2 * time.Second)
	wantPushes(t, peer, blockCN)

	// An edit is a new policy: it must not wait out the retry interval.
	peer.set(func(p *routingPeer) { p.refuse = "" })
	fixed := f.save(blockAds, id)
	f.tick(5 * time.Second)
	wantPushes(t, peer, blockAds)
	f.wantRecord(id, fixed, "")
}

func TestRoutingSyncNamesWhyANodeCannotTakeTheRules(t *testing.T) {
	f := newRoutingSyncFixture(t)
	narrowToken, oldBuild := startRoutingPeer(t), startRoutingPeer(t)
	narrowToken.set(func(p *routingPeer) { p.status = http.StatusForbidden })
	oldBuild.set(func(p *routingPeer) { p.caps = wirecodec.CapZstd })
	forbidden := narrowToken.enroll(t, "narrow-token")
	unsupported := oldBuild.enroll(t, "old-build")
	f.save(blockAds, forbidden, unsupported)

	f.tick(0)
	f.wantRecord(forbidden, "", service.RoutingErrorForbidden)
	f.wantRecord(unsupported, "", service.RoutingErrorUnsupported)
	wantPushes(t, oldBuild)

	// Deselecting a node that could never hold the rules settles without a push.
	f.save(blockAds, forbidden)
	f.tick(5 * time.Second)
	f.wantRecord(unsupported, "", "")
	wantPushes(t, oldBuild)
}
