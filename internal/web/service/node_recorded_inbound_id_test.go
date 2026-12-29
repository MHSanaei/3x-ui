package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// The node moved our inbound 1 and gave its tag to inbound 3 of its own: a client meant for ours may not
// be added there, and still has to reach the other inbound of the same request.
func TestClientGroupSkipsAnInboundTheNodeReplaced(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	useTestRuntimeManager(t)
	for _, link := range []model.NodeInboundLink{
		{InboundId: 11, NodeId: 1, RemoteId: 1, Tag: "in-443-tcp"},
		{InboundId: 12, NodeId: 1, RemoteId: 2, Tag: "in-444-tcp"},
	} {
		if err := database.GetDB().Create(&link).Error; err != nil {
			t.Fatal(err)
		}
	}
	var added []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/panel/api/inbounds/") {
			fmt.Fprint(w, `{"success":true,"obj":[{"id":1,"tag":"in-445-tcp"},{"id":2,"tag":"in-444-tcp"},{"id":3,"tag":"in-443-tcp"}]}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		added = append(added, string(body))
		fmt.Fprint(w, `{"success":true}`)
	}))
	defer server.Close()
	remote, err := runtime.GetManager().RemoteFor(reconcileTestNode(t, server, "owner", "all", nil))
	if err != nil {
		t.Fatal(err)
	}
	_, taken, err := remote.AddClientGroup(t.Context(), []*model.Inbound{
		{Id: 11, Tag: "in-443-tcp"}, {Id: 12, Tag: "in-444-tcp"},
	}, json.RawMessage(`{"email":"new"}`))
	if err == nil || !strings.Contains(err.Error(), `changed this inbound since the last sync: tag "in-443-tcp"`) || !slices.Equal(taken, []bool{false, true}) {
		t.Fatalf("taken = %v, err = %v; want only the second, and the first named as moved", taken, err)
	}
	if len(added) != 1 || !strings.Contains(added[0], `"inboundIds":[2]`) {
		t.Fatalf("the node was sent %q, want one client for inbound 2 only", added)
	}
}
