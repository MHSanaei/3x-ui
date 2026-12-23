package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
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
