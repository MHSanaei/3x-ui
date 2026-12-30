package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

type scriptedRoutingRemote struct {
	hash string
	err  error
}

func (r scriptedRoutingRemote) SupportsMasterRouting(context.Context) (bool, error) { return true, nil }

func (r scriptedRoutingRemote) PushRoutingRules(context.Context, string, []map[string]any) (string, error) {
	return r.hash, r.err
}

func seedRoutingNode(t *testing.T, name string) *model.Node {
	t.Helper()
	node := &model.Node{
		Name: name, Scheme: "https", Address: name + ".example", Port: 2053, BasePath: "/",
		ApiToken: "token-" + name, Enable: true, Status: "online",
	}
	if err := database.GetDB().Create(node).Error; err != nil {
		t.Fatalf("seed node %s: %v", name, err)
	}
	return node
}

func TestSaveSharedRoutingKeepsTheOldPolicyWhenTheNewOneIsRefused(t *testing.T) {
	initRoutingDB(t)
	svc := &NodeService{}
	node := seedRoutingNode(t, "kept")
	const policy = `[{"comment":"ads","domain":["geosite:category-ads-all"],"outboundTag":"blocked"}]`
	if _, err := svc.SaveSharedRouting(json.RawMessage(policy), []int{node.Id}); err != nil {
		t.Fatalf("save: %v", err)
	}

	_, err := svc.SaveSharedRouting(json.RawMessage(`[{"inboundTag":["in-443"],"outboundTag":"blocked"}]`), nil)
	if err == nil || err.Error() != "rule 1: inboundTag cannot be used, inbound tags differ on every node" {
		t.Fatalf("bad rules: error = %v", err)
	}
	_, err = svc.SaveSharedRouting(json.RawMessage(`[{"enabled":false,"outboundTag":"direct"},{"attrs":{":path":"*"},"outboundTag":"blocked"}]`), nil)
	if err == nil || !strings.HasPrefix(err.Error(), `routing rule #2: attrs ":path"`) {
		t.Fatalf("rule that panics the core: error = %v", err)
	}
	_, err = svc.SaveSharedRouting(json.RawMessage(`[]`), []int{node.Id, node.Id + 99})
	if err == nil || err.Error() != "a selected node does not exist" {
		t.Fatalf("unknown node: error = %v", err)
	}

	shared, err := svc.GetSharedRouting()
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if string(shared.Rules) != policy || len(shared.NodeIds) != 1 || shared.NodeIds[0] != node.Id {
		t.Fatalf("after the refused saves: rules = %s, nodes = %v", shared.Rules, shared.NodeIds)
	}
}

func TestDeliverSharedRoutingLeavesTheRecordAloneWhenTheNodeDidNotAnswer(t *testing.T) {
	initRoutingDB(t)
	svc := &NodeService{}
	node := seedRoutingNode(t, "silent")
	if err := database.GetDB().Model(node).Updates(map[string]any{"routing_hash": "held", "routing_error": ""}).Error; err != nil {
		t.Fatal(err)
	}
	node.RoutingHash = "held"

	unreachable := errors.New("dial tcp: connection refused")
	err := svc.DeliverSharedRouting(context.Background(), scriptedRoutingRemote{err: unreachable}, node, "master", nil)
	if !errors.Is(err, unreachable) {
		t.Fatalf("error = %v, want the transport error", err)
	}
	var stored model.Node
	if err := database.GetDB().Take(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RoutingHash != "held" || stored.RoutingError != "" {
		t.Fatalf("record = (%q, %q), want it untouched", stored.RoutingHash, stored.RoutingError)
	}
}

func TestDeliverSharedRoutingDropsAnAnswerFromAReplacedEnrollment(t *testing.T) {
	initRoutingDB(t)
	svc := &NodeService{}
	sampled := seedRoutingNode(t, "repointed")
	// The operator points the row at another panel while the push is in flight.
	if err := database.GetDB().Model(&model.Node{}).Where("id = ?", sampled.Id).Update("address", "other.example").Error; err != nil {
		t.Fatal(err)
	}

	if err := svc.DeliverSharedRouting(context.Background(), scriptedRoutingRemote{hash: "from-the-old-panel"}, sampled, "master", nil); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	var stored model.Node
	if err := database.GetDB().Take(&stored, sampled.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.RoutingHash != "" {
		t.Fatalf("routing hash = %q: the old panel's answer was recorded for the new one", stored.RoutingHash)
	}
}

// The node may have applied a push whose answer was lost. With nothing recorded, neither
// deselecting nor deleting the node would ever take the rules off it again.
func TestAnUnansweredFirstRoutingPushIsStillTakenBack(t *testing.T) {
	initRoutingDB(t)
	svc := &NodeService{}
	node := seedRoutingNode(t, "unanswered")
	lost := errors.New("context deadline exceeded")
	rules := []map[string]any{{"domain": []string{"example.com"}, "outboundTag": "blocked"}}

	if err := svc.DeliverSharedRouting(t.Context(), scriptedRoutingRemote{err: lost}, node, "master", rules); !errors.Is(err, lost) {
		t.Fatalf("error = %v, want the transport error", err)
	}
	if svc.sharedRoutingHolder(node.Id) == nil {
		t.Fatal("the node is not known to hold rules after an unanswered push")
	}

	refusing := seedRoutingNode(t, "refusing")
	refusal := &runtime.RoutingRefusedError{Reason: "no outbound blocked"}
	if err := svc.DeliverSharedRouting(t.Context(), scriptedRoutingRemote{err: refusal}, refusing, "master", rules); err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if svc.sharedRoutingHolder(refusing.Id) != nil {
		t.Fatal("a node that refused the rules is recorded as holding them")
	}
}

func TestDeletingADisabledNodeTakesTheSharedRulesOffIt(t *testing.T) {
	initRoutingDB(t)
	pushed := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/masterRouting") {
			body, _ := io.ReadAll(r.Body)
			pushed <- string(body)
		}
		_, _ = io.WriteString(w, `{"success":true,"obj":{"hash":""}}`)
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	node := seedRoutingNode(t, "disabled")
	if err := database.GetDB().Model(node).Updates(map[string]any{
		"scheme": "http", "address": u.Hostname(), "port": port, "allow_private_address": true,
		"enable": false, "routing_hash": "held",
	}).Error; err != nil {
		t.Fatal(err)
	}
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{}))
	t.Cleanup(func() { runtime.SetManager(previous) })

	if err := (&NodeService{}).Delete(node.Id); err != nil {
		t.Fatalf("delete: %v", err)
	}
	select {
	case body := <-pushed:
		if !strings.Contains(body, `"rules":[]`) {
			t.Fatalf("pushed %s, want the empty rule list", body)
		}
	default:
		t.Fatal("the deleted node was never asked to drop the shared rules")
	}
}
