package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// A master up to v3.13.0 reads a count above the last one as a renewal the node made itself, and then keeps
// back the reset that ends the old period there. It sends its own count too, which must not come back to it.
func TestNodeTakesARenewalCountOnlyFromAMasterThatDoesNotJudgeByIt(t *testing.T) {
	node := startContractNode(t)
	master := node.masterWithToken(t, model.ApiScopeNodeSync)
	if err := master.AddInbound(t.Context(), masterInbound("prepaid", true, "c0")); err != nil {
		t.Fatal(err)
	}
	plan := func() *xray.ClientTraffic {
		row := &xray.ClientTraffic{}
		if err := database.GetDB().Where("email = ?", "c0").Take(row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	if err := database.GetDB().Model(plan()).Updates(map[string]any{"reset": 30, "reset_max": 5, "reset_count": 1}).Error; err != nil {
		t.Fatal(err)
	}

	body, err := json.Marshal(map[string]any{"masterGuid": "old-master", "traffics": []*xray.ClientTraffic{{Email: "c0", ResetCount: 4}}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, node.srv.URL+"/panel/api/inbounds/pushClientTraffics", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer contract-"+model.ApiScopeNodeSync)
	req.Header.Set("Content-Type", "application/json")
	resp, err := node.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := plan().ResetCount; resp.StatusCode != http.StatusOK || got != 1 {
		t.Fatalf("after the push of an old master (HTTP %d) the node counts %d renewals, want its own 1", resp.StatusCode, got)
	}

	// A master sends JSON until the node has told it more, as master has been.
	for i, remote := range []*runtime.Remote{node.masterWithToken(t, model.ApiScopeAdmin), master} {
		if err := remote.PushGlobalClientTraffics(t.Context(), "master-guid", []*xray.ClientTraffic{{Email: "c0", ResetCount: 2 + i}}); err != nil {
			t.Fatal(err)
		}
		if got := plan().ResetCount; got != 2+i {
			t.Fatalf("push %d: the node counts %d renewals, want the %d of its master", i, got, 2+i)
		}
	}
}
