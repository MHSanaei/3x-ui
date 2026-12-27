package service

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func panelUpdateCapabilityNode(t *testing.T) (*model.Node, *NodeService) {
	t.Helper()
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "node-capability.db"))
	n := &model.Node{Name: "third-party", Scheme: "http", Address: "203.0.113.10", Port: 2053, BasePath: "/", Enable: true, Status: "online", AllowPrivateAddress: true, TlsVerifyMode: "skip"}
	if err := database.GetDB().Create(n).Error; err != nil {
		t.Fatal(err)
	}
	return n, &NodeService{}
}

func TestProbeReadsPanelUpdateCapability(t *testing.T) {
	svc, node, response := availabilityNodeFixture(t,
		`{"success":true,"obj":{"panelVersion":"lite-node/v0.3.0-beta.5","panelGuid":"g-cap","capabilities":{"panelUpdate":false}}}`)
	patch, err := svc.Probe(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	if patch.PanelUpdateDisabled == nil || !*patch.PanelUpdateDisabled {
		t.Fatalf("capabilities.panelUpdate:false not observed on the patch: %+v", patch.PanelUpdateDisabled)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(node.Id, patch); err != nil {
		t.Fatal(err)
	}
	var stored model.Node
	if err := database.GetDB().First(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.PanelUpdateDisabled == nil || !*stored.PanelUpdateDisabled {
		t.Fatalf("capability declaration not persisted: %+v", stored.PanelUpdateDisabled)
	}

	// An explicit true clears the flag.
	response(`{"success":true,"obj":{"panelVersion":"v3.12.0","panelGuid":"g-cap","capabilities":{"panelUpdate":true}}}`)
	patch, err = svc.Probe(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	if patch.PanelUpdateDisabled == nil || *patch.PanelUpdateDisabled {
		t.Fatalf("capabilities.panelUpdate:true not observed: %+v", patch.PanelUpdateDisabled)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(node.Id, patch); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.PanelUpdateDisabled == nil || *stored.PanelUpdateDisabled {
		t.Fatalf("explicit true must clear the stored declaration: %+v", stored.PanelUpdateDisabled)
	}

	// A response without the capabilities object (an older node build) leaves
	// the learned value untouched.
	response(`{"success":true,"obj":{"panelVersion":"v3.12.0","panelGuid":"g-cap"}}`)
	patch, err = svc.Probe(t.Context(), node)
	if err != nil {
		t.Fatal(err)
	}
	if patch.PanelUpdateDisabled != nil {
		t.Fatalf("absent capabilities must not fabricate a value: %+v", patch.PanelUpdateDisabled)
	}
	patch.Status = "online"
	if err := svc.UpdateHeartbeat(node.Id, patch); err != nil {
		t.Fatal(err)
	}
	if err := database.GetDB().First(&stored, node.Id).Error; err != nil {
		t.Fatal(err)
	}
	if stored.PanelUpdateDisabled == nil || *stored.PanelUpdateDisabled {
		t.Fatalf("absent capabilities must keep the stored declaration: %+v", stored.PanelUpdateDisabled)
	}
}

func TestUpdatePanelsRejectsNodeWithoutPanelUpdater(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	node, _ := panelUpdateCapabilityNode(t)
	disabled := true
	if err := database.GetDB().Model(node).Update("panel_update_disabled", true).Error; err != nil {
		t.Fatal(err)
	}
	node.PanelUpdateDisabled = &disabled

	results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{node.Id}, PanelUpdateOptions{Mode: PanelUpdateLegacy})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if results[0].OK {
		t.Fatalf("capability-disabled node must not be updated: %+v", results[0])
	}
	if results[0].Error != "node does not support the official panel updater" {
		t.Fatalf("error = %q, want the capability refusal", results[0].Error)
	}
}

func TestPreserveChannelUpdateRefusesCapabilityDeclaredLive(t *testing.T) {
	setupConflictDB(t)
	useTestRuntimeManager(t)
	node, _ := panelUpdateCapabilityNode(t)

	updateCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "server/status"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":{"panelVersion":"v3.12.0","capabilities":{"panelUpdate":false}}}`))
		case strings.HasSuffix(r.URL.Path, "server/updatePanel"):
			updateCalled = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	host, port, _ := strings.Cut(strings.TrimPrefix(srv.URL, "http://"), ":")
	portNum, _ := strconv.Atoi(port)
	if err := database.GetDB().Model(node).Updates(map[string]any{
		"address": host, "port": portNum, "panel_version": "v3.12.0",
	}).Error; err != nil {
		t.Fatal(err)
	}

	results, err := (&NodeService{}).UpdatePanelsWithOptions([]int{node.Id}, PanelUpdateOptions{Mode: PanelUpdatePreserveChannel})
	if err != nil {
		t.Fatal(err)
	}
	if results[0].OK {
		t.Fatalf("node that declares capabilities.panelUpdate:false live must be refused: %+v", results[0])
	}
	if results[0].Error != "node does not support the official panel updater" {
		t.Fatalf("error = %q, want the capability refusal", results[0].Error)
	}
	if updateCalled {
		t.Fatal("no updatePanel RPC may reach the node")
	}
}
