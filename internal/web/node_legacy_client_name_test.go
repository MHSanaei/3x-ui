package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func legacyNamedClient() model.Client {
	return model.Client{
		Email: "legacy name", SubID: "legacy sub",
		ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000009", Enable: true,
	}
}

// A full inbound push already carries a master's legacy client names to the node;
// the per-client endpoints must take the same names or every fast push fails.
func TestNodeTakesLegacyClientNamesFromItsMaster(t *testing.T) {
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeNodeSync} {
		t.Run(scope, func(t *testing.T) {
			cleanup, err := testpg.IsolatePackage("node_legacy_name_" + scope)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			node := startContractNode(t)
			master := node.masterWithToken(t, scope)
			ctx := context.Background()
			if err := master.AddInbound(ctx, masterInbound("added", true, "c0")); err != nil {
				t.Fatalf("AddInbound: %v", err)
			}

			legacy := legacyNamedClient()
			if _, err := master.AddClient(ctx, masterInbound("added", true), legacy); err != nil {
				t.Fatalf("AddClient with a legacy name: %v", err)
			}
			if got := nodeEmails(t); !slices.Equal(got, []string{"c0", "legacy name"}) {
				t.Fatalf("node clients = %q, want c0 and the legacy name", got)
			}

			legacy.TotalGB = 5 << 30
			if _, err := master.UpdateUser(ctx, masterInbound("added", true), legacy.Email, legacy); err != nil {
				t.Fatalf("UpdateUser keeping the legacy name: %v", err)
			}
			var traffic xray.ClientTraffic
			if err := database.GetDB().Where("email = ?", legacy.Email).First(&traffic).Error; err != nil {
				t.Fatalf("legacy client traffic row: %v", err)
			}
			if traffic.Total != 5<<30 {
				t.Fatalf("node total for the legacy client = %d, want %d", traffic.Total, int64(5<<30))
			}
		})
	}
}

// The exemption belongs to a master's push. An admin token acting for itself
// still gets the name rule, or the client API would accept unaddressable names.
func TestNodeHoldsItsOwnCallersToTheClientNameRule(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("node_own_caller_name")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	node := startContractNode(t)
	master := node.masterWithToken(t, model.ApiScopeAdmin)
	if err := master.AddInbound(context.Background(), masterInbound("added", true, "c0")); err != nil {
		t.Fatalf("AddInbound: %v", err)
	}
	inbound, ok := nodeRow(t, contractTag)
	if !ok {
		t.Fatal("node has no contract inbound")
	}

	body, err := json.Marshal(map[string]any{"client": legacyNamedClient(), "inboundIds": []int{inbound.Id}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, node.srv.URL+"/panel/api/clients/add", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer contract-"+model.ApiScopeAdmin)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var reply struct {
		Success bool   `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if want := "client email contains an invalid character: legacy name"; reply.Success || !strings.Contains(reply.Msg, want) {
		t.Fatalf("reply = %+v, want a refusal carrying %q", reply, want)
	}
	if got := nodeEmails(t); !slices.Equal(got, []string{"c0"}) {
		t.Fatalf("node clients = %q, want only c0", got)
	}
}
