package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

// panelServer answers as the panel process it is told to be, and like a server that is down for "".
type panelServer struct {
	*httptest.Server
	process atomic.Value
}

func newPanelServer(t *testing.T, guid, process string) *panelServer {
	t.Helper()
	p := &panelServer{}
	p.process.Store(process)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if p.process.Load() == "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set(wirecodec.InstanceHeader, p.process.Load().(string))
		_, _ = fmt.Fprintf(w, `{"success":true,"obj":{"cpu":1,"mem":{"current":1,"total":2},"xray":{"version":"1","state":"running"},"panelVersion":"v3","panelGuid":%q,"uptime":7}}`, guid)
	}))
	t.Cleanup(p.Close)
	return p
}

// heartbeat asks the server of a node and stores what it said.
func heartbeat(t *testing.T, n *model.Node) (refusal string) {
	t.Helper()
	svc := &NodeService{}
	patch, err := svc.Probe(t.Context(), n)
	patch.Status = "online"
	if err != nil {
		patch.Status, refusal = "offline", err.Error()
	}
	if _, err := svc.UpdateHeartbeatForEnrollment(t.Context(), n, patch); err != nil {
		t.Fatal(err)
	}
	return refusal
}

func claimEntry(t *testing.T, srv *panelServer, name, guid string) *model.Node {
	t.Helper()
	n := reconcileTestNode(t, srv.Server, name, "all", nil)
	n.Guid = guid
	if err := database.GetDB().Model(n).Update("guid", guid).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nodeInstances.forget(n.Id) })
	return n
}

// The process id that tells one server from its clone is new after every start of either panel. Until it is
// known again, an entry that was not on a server yet must not take it from the one that is.
func TestAnEntryTakesNoServerThatAnotherOneHas(t *testing.T) {
	for _, tc := range []struct {
		name string
		// between happens after the first entry was last heard, and before the second one is asked.
		between func(t *testing.T, first *model.Node, server, second *panelServer)
		// clone is whether the second entry leads to a clone, not to the server of the first.
		clone   bool
		refusal string
	}{
		{"the server restarted", func(_ *testing.T, _ *model.Node, server, _ *panelServer) { server.process.Store("run-2") }, false, "already connected as node"},
		{"this panel restarted", func(_ *testing.T, first *model.Node, _, _ *panelServer) { nodeInstances.forget(first.Id) }, false, "already connected as node"},
		{"it is a clone", nil, true, ""},
		{"it is a clone, and this panel restarted", func(_ *testing.T, first *model.Node, _, _ *panelServer) { nodeInstances.forget(first.Id) }, true, ""},
		{"the other server does not answer", func(_ *testing.T, first *model.Node, server, _ *panelServer) {
			nodeInstances.forget(first.Id)
			server.process.Store("")
		}, true, "may be that server"},
		{"the other entry is switched off", func(t *testing.T, first *model.Node, _, _ *panelServer) {
			if err := (&NodeService{}).SetEnable(first.Id, false); err != nil {
				t.Fatal(err)
			}
		}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			server := newPanelServer(t, "server-a", "run-1")
			at := server
			if tc.clone {
				at = newPanelServer(t, "server-a", "clone")
			}
			first := claimEntry(t, server, "first", "server-a")
			if refusal := heartbeat(t, first); refusal != "" {
				t.Fatal(refusal)
			}
			second := claimEntry(t, at, "second", "server-b")
			if tc.between != nil {
				tc.between(t, first, server, at)
			}
			refusal := heartbeat(t, second)
			if tc.refusal == "" && refusal != "" || !strings.Contains(refusal, tc.refusal) {
				t.Fatalf("refusal %q, want %q", refusal, tc.refusal)
			}
			want := "server-a"
			if tc.refusal != "" {
				want = "server-b"
			}
			if got := reloadNode(t, second.Id).Guid; got != want {
				t.Fatalf("the second entry is on %q, want %q", got, want)
			}
		})
	}
}

// Two new entries for one server are asked side by side: neither finds the other on it yet.
func TestOnlyOneOfTwoNewEntriesGetsTheServer(t *testing.T) {
	setupConflictDB(t)
	server := newPanelServer(t, "server-a", "run-1")
	svc := &NodeService{}
	entries := []*model.Node{claimEntry(t, server, "first", ""), claimEntry(t, server, "second", "")}
	var answers []HeartbeatPatch
	for _, n := range entries {
		patch, err := svc.Probe(t.Context(), n)
		if err != nil {
			t.Fatal(err)
		}
		patch.Status = "online"
		answers = append(answers, patch)
	}
	for i, n := range entries {
		if _, err := svc.UpdateHeartbeatForEnrollment(t.Context(), n, answers[i]); err != nil {
			t.Fatal(err)
		}
	}
	if got := []string{reloadNode(t, entries[0].Id).Guid, reloadNode(t, entries[1].Id).Guid}; got[0] != "server-a" || got[1] != "" {
		t.Fatalf("the entries are on %q, want only the first on server-a", got)
	}
	if refusal := heartbeat(t, entries[1]); !strings.Contains(refusal, "already connected as node") {
		t.Fatalf("the next heartbeat of the second entry says %q", refusal)
	}
}
