package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// holding is the node's copy of an inbound as its catalog lists it.
func holding(id int, tag string) *RemoteInboundOption { return &RemoteInboundOption{Id: id, Tag: tag} }

// TestReconcileInbound_SkipsUnchanged proves the delta-skip: a second reconcile
// of an unchanged inbound that the node still reports sends no push, while a
// content change or an absent-on-node inbound forces a fresh push.
func TestReconcileInbound_SkipsUnchanged(t *testing.T) {
	var pushes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/panel/api/inbounds/add" {
			pushes.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"obj":{"id":7,"tag":"in-1"}}`))
			return
		}
		if r.Method == http.MethodPost && (strings.Contains(r.URL.Path, "/panel/api/inbounds/update/") ||
			strings.Contains(r.URL.Path, "/panel/api/inbounds/add")) {
			pushes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "in-1", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	// Pre-seed the tag→id cache so resolveRemoteID needs no network round-trip.
	r.noteHeld(ib.Tag, 7)

	// First reconcile: node doesn't report it yet → must push and record the fp.
	if pushed, err := r.ReconcileInbound(context.Background(), ib, nil); err != nil || !pushed {
		t.Fatalf("first reconcile: pushed=%v err=%v, want push", pushed, err)
	}
	if got := pushes.Load(); got != 1 {
		t.Fatalf("after first reconcile pushes=%d, want 1", got)
	}

	// Second reconcile: unchanged and present on node → skip.
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || pushed {
		t.Fatalf("second reconcile: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := pushes.Load(); got != 1 {
		t.Fatalf("unchanged reconcile pushed again: pushes=%d, want 1", got)
	}

	// Content change → push again even though it's present on node.
	ib.Settings = `{"clients":[{"email":"a@x"}]}`
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
		t.Fatalf("changed reconcile: pushed=%v err=%v, want push", pushed, err)
	}
	if got := pushes.Load(); got != 2 {
		t.Fatalf("changed reconcile pushes=%d, want 2", got)
	}

	// Absent on node (e.g. node restarted/lost it) → re-push even if fp matches.
	if pushed, err := r.ReconcileInbound(context.Background(), ib, nil); err != nil || !pushed {
		t.Fatalf("absent-on-node reconcile: pushed=%v err=%v, want push", pushed, err)
	}
	if got := pushes.Load(); got != 3 {
		t.Fatalf("absent-on-node reconcile pushes=%d, want 3", got)
	}
}

func TestDeleteClientInvalidatesOnlyInboundsStampedWithThatClient(t *testing.T) {
	for _, response := range []struct {
		name   string
		body   string
		failed bool
	}{
		{name: "acknowledged", body: `{"success":true}`},
		{name: "uncertain", body: `{"success":false,"msg":"apply failed"}`, failed: true},
	} {
		t.Run(response.name, func(t *testing.T) {
			srv, _ := newCountingNodeServer(t, response.body)
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			affected := &model.Inbound{Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[{"email":"delete@example.test"}]}`}
			unaffected := &model.Inbound{Tag: "in-2", Protocol: model.VLESS, Settings: `{"clients":[{"email":"keep@example.test"}]}`}
			r.AdoptInboundAlias(affected, RemoteInboundOption{Tag: "adopted-1", Id: 1})
			r.AdoptInboundAlias(unaffected, RemoteInboundOption{Tag: "adopted-2", Id: 2})
			if _, err := r.DeleteClient(t.Context(), "delete@example.test"); (err != nil) != response.failed {
				t.Fatalf("unexpected delete result: %v", err)
			}
			if pushed, err := r.ReconcileInbound(t.Context(), unaffected, holding(2, unaffected.Tag)); err != nil || pushed {
				t.Fatalf("unaffected inbound: pushed=%v err=%v", pushed, err)
			}
			if pushed, err := r.ReconcileInbound(t.Context(), affected, holding(1, affected.Tag)); err != nil || !pushed {
				t.Fatalf("affected inbound: pushed=%v err=%v", pushed, err)
			}
			if id, err := r.resolveRemoteID(t.Context(), unaffected); err != nil || id != 2 {
				t.Fatalf("unaffected alias: id=%d err=%v", id, err)
			}
		})
	}
}

func TestDeleteClientDoesNotTreatUnverifiedAbsenceAsCompletion(t *testing.T) {
	for _, test := range []struct {
		name, body       string
		wantErr, pending bool
	}{
		{"legacy exact absence", `{"success":false,"msg":"client \"e@x\" not found in any inbound or client record"}`, true, false},
		{"legacy controller envelope", `{"success":false,"msg":"Error (client \"e@x\" not found in any inbound or client record\n)"}`, true, false},
		{"typed pending", `{"success":true,"obj":{"deleteOutcome":"pending"}}`, false, true},
		{"verified absence", `{"success":true,"obj":{"deleteOutcome":"verified_absent"}}`, false, false},
		{"malformed typed outcome", `{"success":true,"obj":{"deleteOutcome":true}}`, true, false},
		{"contradictory typed outcome", `{"success":true,"obj":{"deleteOutcome":"applied","nodePending":true}}`, true, false},
		{"legacy downstream pending", `{"success":true,"obj":{"nodePending":true}}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := newCountingNodeServer(t, test.body)
			remote := NewRemote(nodeForPlainServer(t, server, "verify", "token"), nil)
			result, err := remote.DeleteClient(t.Context(), "e@x")
			if (err != nil) != test.wantErr || result.DownstreamPending != test.pending {
				t.Fatalf("unexpected outcome: %+v %v", result, err)
			}
		})
	}
}

type nodeCallCounts struct {
	adds            atomic.Int32
	inboundUpdates  atomic.Int32
	clientMutations atomic.Int32
}

func newCountingNodeServer(t *testing.T, clientsResp string) (*httptest.Server, *nodeCallCounts) {
	t.Helper()
	counts := &nodeCallCounts{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/panel/api/inbounds/catalog":
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		case strings.Contains(r.URL.Path, "/panel/api/inbounds/add"):
			counts.adds.Add(1)
		case strings.Contains(r.URL.Path, "/panel/api/inbounds/update/"):
			counts.inboundUpdates.Add(1)
		case strings.Contains(r.URL.Path, "/panel/api/clients/"):
			counts.clientMutations.Add(1)
			_, _ = w.Write([]byte(clientsResp))
			return
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	t.Cleanup(srv.Close)
	return srv, counts
}

func perClientMutationCases(client model.Client) []struct {
	name string
	run  func(*Remote, *model.Inbound) (ClientApplyResult, error)
} {
	return []struct {
		name string
		run  func(*Remote, *model.Inbound) (ClientApplyResult, error)
	}{
		{"add", func(r *Remote, ib *model.Inbound) (ClientApplyResult, error) {
			return r.AddClient(context.Background(), ib, client)
		}},
		{"delete", func(r *Remote, ib *model.Inbound) (ClientApplyResult, error) {
			return r.DeleteUser(context.Background(), ib, client.Email)
		}},
		{"update", func(r *Remote, ib *model.Inbound) (ClientApplyResult, error) {
			return r.UpdateUser(context.Background(), ib, client.Email, client)
		}},
	}
}

// TestPerClientMutationsAloneDoNotSeedReconcileFingerprint: a per-client RPC
// only proves one client's slice converged, so without an explicit advance the
// dirty-reconcile backup must still send the full inbound.
func TestPerClientMutationsAloneDoNotSeedReconcileFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	client := model.Client{ID: "11111111-1111-1111-1111-111111111111", Email: "a@x", SubID: "s", Enable: true}
	for _, tt := range perClientMutationCases(client) {
		t.Run(tt.name, func(t *testing.T) {
			counts.inboundUpdates.Store(0)
			counts.clientMutations.Store(0)
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			ib := &model.Inbound{Tag: "in-" + tt.name, Protocol: model.VLESS, Port: 443, Settings: `{"clients":[{"id":"11111111-1111-1111-1111-111111111111","email":"a@x","subId":"s","enable":true}]}`}
			r.noteHeld(ib.Tag, 7)

			if result, err := tt.run(r, ib); err != nil || result.DownstreamPending {
				t.Fatalf("%s client mutation: result=%+v err=%v, want legacy ack with no pending flag", tt.name, result, err)
			}
			if got := counts.clientMutations.Load(); got != 1 {
				t.Fatalf("%s client mutation requests=%d, want 1", tt.name, got)
			}
			if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
				t.Fatalf("%s reconcile after unadvanced mutation: pushed=%v err=%v, want full push", tt.name, pushed, err)
			}
			if got := counts.inboundUpdates.Load(); got != 1 {
				t.Fatalf("%s reconcile sent %d full inbound updates, want 1", tt.name, got)
			}
		})
	}
}

// TestAdvancePushedInboundEnablesReconcileSkip: when the node provably held the
// pre-edit payload and every per-client push succeeded, advancing the
// fingerprint lets the next reconcile skip the redundant full push.
func TestAdvancePushedInboundEnablesReconcileSkip(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	client := model.Client{ID: "11111111-1111-1111-1111-111111111111", Email: "a@x", SubID: "s", Enable: true}
	prevByOp := map[string]string{
		"add":    `{"clients":[]}`,
		"delete": `{"clients":[{"email":"a@x","enable":true}]}`,
		"update": `{"clients":[{"email":"a@x","enable":false}]}`,
	}
	newByOp := map[string]string{
		"add":    `{"clients":[{"email":"a@x","enable":true}]}`,
		"delete": `{"clients":[]}`,
		"update": `{"clients":[{"email":"a@x","enable":true}]}`,
	}
	for _, tt := range perClientMutationCases(client) {
		t.Run(tt.name, func(t *testing.T) {
			counts.inboundUpdates.Store(0)
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
			prevIb := &model.Inbound{Tag: "in-adv-" + tt.name, Protocol: model.VLESS, Port: 443, Settings: prevByOp[tt.name]}
			ib := &model.Inbound{Tag: prevIb.Tag, Protocol: model.VLESS, Port: 443, Settings: newByOp[tt.name]}
			r.noteHeld(ib.Tag, 7)
			r.recordPushedInbound(prevIb)

			if _, err := tt.run(r, ib); err != nil {
				t.Fatalf("%s client mutation: %v", tt.name, err)
			}
			r.AdvancePushedInbound(prevIb, ib)
			if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || pushed {
				t.Fatalf("%s reconcile after advance: pushed=%v err=%v, want skip", tt.name, pushed, err)
			}
			if got := counts.inboundUpdates.Load(); got != 0 {
				t.Fatalf("%s reconcile sent %d full inbound updates, want 0", tt.name, got)
			}
		})
	}
}

// TestAdvancePushedInboundRequiresMatchingPreviousFingerprint: if changes were
// folded to dirty (or an earlier push failed), the recorded fingerprint no
// longer matches the pre-edit payload; a later successful client push must not
// mask the pending reconcile.
func TestAdvancePushedInboundRequiresMatchingPreviousFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	staleIb := &model.Inbound{Tag: "in-stale", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[{"email":"folded@x"}]}`}
	prevIb := &model.Inbound{Tag: "in-stale", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	ib := &model.Inbound{Tag: "in-stale", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[{"email":"a@x"}]}`}
	r.noteHeld(ib.Tag, 7)
	r.recordPushedInbound(staleIb)

	if _, err := r.UpdateUser(context.Background(), ib, "a@x", model.Client{Email: "a@x"}); err != nil {
		t.Fatalf("client mutation: %v", err)
	}
	r.AdvancePushedInbound(prevIb, ib)
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
		t.Fatalf("reconcile with unproven pre-state: pushed=%v err=%v, want full push", pushed, err)
	}
	if got := counts.inboundUpdates.Load(); got != 1 {
		t.Fatalf("reconcile sent %d full inbound updates, want 1", got)
	}
}

// TestAdoptedSerializationChainKeepsReconcileSkip: after a push the node
// re-serializes settings its own way and the master adopts that form back into
// its DB; stamping the adopted payload keeps edit->advance->skip alive instead
// of degrading every edit to a full reconcile push.
func TestAdoptedSerializationChainKeepsReconcileSkip(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	pushForm := &model.Inbound{Tag: "in-adopt", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[{"email":"a@x"}]}`}
	adoptedForm := &model.Inbound{Tag: "in-adopt", Protocol: model.VLESS, Port: 443, Settings: "{\n  \"clients\": [{\"email\": \"a@x\"}]\n}"}
	edited := &model.Inbound{Tag: "in-adopt", Protocol: model.VLESS, Port: 443, Settings: "{\n  \"clients\": [{\"comment\": \"c\", \"email\": \"a@x\"}]\n}"}
	r.noteHeld(pushForm.Tag, 7)

	r.recordPushedInbound(pushForm)
	r.RecordAdoptedInbound(adoptedForm)
	if _, err := r.UpdateUser(context.Background(), edited, "a@x", model.Client{Email: "a@x"}); err != nil {
		t.Fatalf("client mutation: %v", err)
	}
	r.AdvancePushedInbound(adoptedForm, edited)
	if pushed, err := r.ReconcileInbound(context.Background(), edited, holding(7, edited.Tag)); err != nil || pushed {
		t.Fatalf("reconcile after adopted-form advance: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load(); got != 0 {
		t.Fatalf("full inbound updates=%d, want 0", got)
	}
}

func TestDeleteUserNotFoundHandling(t *testing.T) {
	t.Run("envelope not-found counts as already deleted", func(t *testing.T) {
		srv, counts := newCountingNodeServer(t, `{"success":false,"msg":"client not found"}`)
		r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
		ib := &model.Inbound{Tag: "in-delete-missing", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
		r.noteHeld(ib.Tag, 7)

		if _, err := r.DeleteUser(context.Background(), ib, "missing@x"); err != nil {
			t.Fatalf("DeleteUser missing client: %v", err)
		}
		if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
			t.Fatalf("reconcile after missing-client delete: pushed=%v err=%v, want full push", pushed, err)
		}
		if got := counts.inboundUpdates.Load(); got != 1 {
			t.Fatalf("reconcile sent %d full inbound updates, want 1", got)
		}
	})
	t.Run("http 404 from an old node stays an error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/panel/api/clients/") {
				http.Error(w, "404 page not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		defer srv.Close()

		r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
		ib := &model.Inbound{Tag: "in-delete-404", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
		r.noteHeld(ib.Tag, 7)

		_, err := r.DeleteUser(context.Background(), ib, "missing@x")
		if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
			t.Fatalf("DeleteUser against old node = %v, want HTTP 404 error", err)
		}
	})
}

// The node can have taken a push whose answer was lost, so putting the former config back is a change to it.
func TestReconcilePutsBackWhatAnUnansweredPushMayHaveChanged(t *testing.T) {
	var held atomic.Value
	var lose atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		held.Store(r.Form.Get("remark"))
		if lose.Load() {
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	push := func(remark string) error {
		ib := &model.Inbound{Tag: "in-1", Protocol: model.VLESS, Port: 443, Remark: remark, Settings: `{"clients":[]}`}
		_, err := r.ReconcileInbound(t.Context(), ib, holding(7, ib.Tag))
		return err
	}
	if err := push("first"); err != nil {
		t.Fatal(err)
	}
	lose.Store(true)
	if err := push("second"); !errors.Is(err, ErrInboundPushUnanswered) {
		t.Fatalf("push without an answer = %v", err)
	}
	lose.Store(false)
	if err := push("first"); err != nil || held.Load() != "first" {
		t.Fatalf("node holds %q after the edit was taken back (%v)", held.Load(), err)
	}
}

// TestDelInboundDropsReconcileFingerprint: deleting an inbound must forget its
// fingerprint so a later same-tag inbound with identical content is re-pushed.
func TestDelInboundDropsReconcileFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "in-del", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	r.noteHeld(ib.Tag, 7)

	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
		t.Fatalf("initial reconcile: pushed=%v err=%v, want push", pushed, err)
	}
	if err := r.DelInbound(context.Background(), ib); err != nil {
		t.Fatalf("DelInbound: %v", err)
	}
	r.noteHeld(ib.Tag, 7)
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || !pushed {
		t.Fatalf("reconcile after DelInbound: pushed=%v err=%v, want full push", pushed, err)
	}
	if got := counts.inboundUpdates.Load(); got != 2 {
		t.Fatalf("full inbound updates=%d, want 2", got)
	}
}

func TestUpdateInboundFallbackAddSeedsReconcileFingerprint(t *testing.T) {
	srv, counts := newCountingNodeServer(t, `{"success":true}`)

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "in-add-fallback", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}

	if err := r.UpdateInbound(context.Background(), ib, ib); err != nil {
		t.Fatalf("UpdateInbound fallback add: %v", err)
	}
	if got := counts.adds.Load(); got != 1 {
		t.Fatalf("fallback add requests=%d, want 1", got)
	}
	if pushed, err := r.ReconcileInbound(context.Background(), ib, holding(7, ib.Tag)); err != nil || pushed {
		t.Fatalf("reconcile after fallback add: pushed=%v err=%v, want skip", pushed, err)
	}
	if got := counts.inboundUpdates.Load(); got != 0 {
		t.Fatalf("reconcile sent %d full inbound updates, want 0", got)
	}
}

// An inbound deleted on the node must be re-created by the next reconcile; a
// cached tag→id from before the delete used to send update/<gone id> forever.
func TestReconcileInbound_RecreatesInboundTheNodeLost(t *testing.T) {
	var adds, staleUpdates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/panel/api/inbounds/list"):
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
		case strings.Contains(r.URL.Path, "/panel/api/inbounds/update/"):
			staleUpdates.Add(1)
			_, _ = w.Write([]byte(`{"success":false,"msg":"record not found"}`))
		case strings.Contains(r.URL.Path, "/panel/api/inbounds/add"):
			adds.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"obj":{"id":9,"tag":"in-1"}}`))
		default:
			_, _ = w.Write([]byte(`{"success":true}`))
		}
	}))
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
	ib := &model.Inbound{Tag: "n1-in-1", Protocol: model.VLESS, Port: 443, Settings: `{"clients":[]}`}
	r.noteHeld("in-1", 7)

	if pushed, err := r.ReconcileInbound(context.Background(), ib, nil); err != nil || !pushed {
		t.Fatalf("reconcile of a lost inbound: pushed=%v err=%v, want a re-create", pushed, err)
	}
	if staleUpdates.Load() != 0 || adds.Load() != 1 {
		t.Fatalf("updates to the stale id=%d adds=%d, want 0 and 1", staleUpdates.Load(), adds.Load())
	}
}
