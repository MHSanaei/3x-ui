package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// holdForMove has the fake node take part in moves: until it is told the move was given up, it refuses
// every change to its inbound fencedID, as a real node does.
func (n *syncedNode) holdForMove(fencedID int) (held *atomic.Bool) {
	n.t.Helper()
	held = new(atomic.Bool)
	held.Store(true)
	target, err := url.Parse("http://" + n.node.Address + ":" + strconv.Itoa(n.node.Port))
	if err != nil {
		n.t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	peer := runtime.InboundMovePeerIdentity{Version: runtime.InboundMovePeerVersion, GUID: "owner-guid", Incarnation: strings.Repeat("e", 64)}
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/inboundMovePeer/identity"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": peer})
		case strings.HasSuffix(r.URL.Path, "/inboundMovePeer/preflight"):
			var req runtime.InboundMovePeerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || !n.vouches(req) {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": runtime.InboundMovePeerStatus{
				Peer: peer, InboundID: req.InboundID, Role: req.Role, Resource: req.Resource,
				SnapshotDigest: req.SnapshotDigest, KeepDisabled: true, Step: req.Step, RequestDigest: req.RequestDigest,
			}})
		case strings.HasSuffix(r.URL.Path, "/inboundMovePeer/apply"):
			if code := n.releaseAnswer.Load(); code != 0 {
				w.WriteHeader(int(code))
				return
			}
			var req runtime.InboundMovePeerRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Step != string(inboundmove.AbandonMove) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			held.Store(false)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": runtime.InboundMovePeerStatus{
				Peer: peer, OperationID: req.OperationID, Epoch: req.Epoch, InboundID: req.InboundID, Role: req.Role, Resource: req.Resource,
				SnapshotDigest: req.SnapshotDigest, KeepDisabled: true, Step: req.Step, RequestDigest: req.RequestDigest, EvidenceDigest: req.RequestDigest,
			}})
		case held.Load() && (strings.HasSuffix(r.URL.Path, fmt.Sprintf("/update/%d", fencedID)) || strings.HasSuffix(r.URL.Path, fmt.Sprintf("/del/%d", fencedID))):
			_, _ = fmt.Fprint(w, `{"success":false,"msg":"inbound move resource is reserved"}`)
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	n.t.Cleanup(front.Close)
	address, err := url.Parse(front.URL)
	if err != nil {
		n.t.Fatal(err)
	}
	port, err := strconv.Atoi(address.Port())
	if err != nil {
		n.t.Fatal(err)
	}
	pin := sha256.Sum256(front.Certificate().Raw)
	if err := database.GetDB().Model(n.node).Updates(map[string]any{
		"scheme": "https", "address": address.Hostname(), "port": port,
		"tls_verify_mode": "pin", "pinned_cert_sha256": hex.EncodeToString(pin[:]),
	}).Error; err != nil {
		n.t.Fatal(err)
	}
	return held
}

// loseServerAt starts the move and has its other server stop answering at the step.
func (n *syncedNode) loseServerAt(plan inboundmove.Plan, step inboundmove.Step) model.InboundMoveJob {
	n.t.Helper()
	db, ctx := database.GetDB(), n.t.Context()
	job, err := n.svc.ReserveInboundMove(ctx, plan)
	if err != nil {
		n.t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(ctx, db, job.OperationID, job.Epoch); err != nil {
		n.t.Fatal(err)
	}
	driver := &inboundMoveDriverProbe{}
	for job.PendingStep = string(inboundmove.ReserveSource); job.PendingStep != string(step); {
		if job, err = advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch); err != nil {
			n.t.Fatal(err)
		}
	}
	driver.loseReply = true
	if _, err := advanceInboundMove(ctx, db, driver, job.OperationID, job.Epoch); err == nil {
		n.t.Fatal("the lost server answered")
	}
	return job
}

// A move whose other server is gone for good kept the inbound, both nodes and restores locked for ever: every
// way out of it asked that server first.
func TestGivingUpAMoveWithALostServer(t *testing.T) {
	const owner, lost = "owner", "lost"
	for _, tc := range []struct {
		name string
		// ownerIs is the role of the node that comes back; the other one never does.
		ownerIs string
		stuckAt inboundmove.Step
		// onOwner is what the node did before the panel lost touch, on its copy of the inbound.
		onOwner   func(*model.Inbound)
		wantPhase string
		wantHost  string
		// wantOwner is what the node holds once it is told, wantPanel what the panel lists.
		wantOwner, wantPanel string
	}{
		{
			name: "destination lost before the source stopped", ownerIs: inboundmove.Source, stuckAt: inboundmove.StageDestination,
			wantPhase: inboundmove.Cancelled, wantHost: owner, wantOwner: "1:in-443-tcp:443:moved:700 2:in-444-tcp:444:stays:5", wantPanel: "443:moved:700 444:stays:5",
		},
		{
			name: "source stopped without the panel hearing of it", ownerIs: inboundmove.Source, stuckAt: inboundmove.QuiesceSource,
			onOwner:   func(ib *model.Inbound) { ib.Enable = false },
			wantPhase: inboundmove.Cancelled, wantHost: owner, wantOwner: "1:in-443-tcp:443:moved:700 2:in-444-tcp:444:stays:5", wantPanel: "443:moved:700 444:stays:5",
		},
		{
			name: "source lost before it dropped its copy", ownerIs: inboundmove.Source, stuckAt: inboundmove.CleanupSource,
			onOwner:   func(ib *model.Inbound) { ib.Enable = false },
			wantPhase: inboundmove.Completed, wantHost: lost, wantOwner: "2:in-444-tcp:444:stays:5", wantPanel: "443:moved:700 444:stays:5",
		},
		{
			name: "source lost and destination left with the staged copy", ownerIs: inboundmove.Destination, stuckAt: inboundmove.CaptureSource,
			onOwner:   func(ib *model.Inbound) { ib.Enable = false },
			wantPhase: inboundmove.Cancelled, wantHost: lost, wantOwner: "2:in-444-tcp:444:stays:5", wantPanel: "443:moved:700 444:stays:5",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			moved, stays := identityInbound("in-443-tcp", 443, "moved", oursUUID, 700), identityInbound("in-444-tcp", 444, "stays", heldUUID, 5)
			n := newSyncedNode(t, "all", nil, moved, stays)
			db, ctx := database.GetDB(), t.Context()
			other := model.Node{Name: lost, Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: uuid.NewString()}
			if err := db.Create(&other).Error; err != nil {
				t.Fatal(err)
			}
			inbound := n.row("moved")
			plan := inboundmove.Plan{
				OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: n.node.Id, DestinationNodeID: other.Id,
				SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
				SourceBinding:      model.InboundMoveHostBinding{InboundID: 1, Resource: "tag:in-443-tcp"},
				DestinationBinding: model.InboundMoveHostBinding{Resource: "tag:in-443-tcp"},
			}
			if tc.ownerIs == inboundmove.Destination {
				plan.SourceNodeID, plan.DestinationNodeID = other.Id, n.node.Id
				if err := db.Model(inbound).Updates(map[string]any{"node_id": other.Id, "origin_node_guid": other.Guid}).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.ForgetNodeInboundTx(db, inbound.Id); err != nil {
					t.Fatal(err)
				}
			}
			held := n.holdForMove(1)
			if tc.onOwner != nil {
				n.remote.change(1, tc.onOwner)
			}
			job := n.loseServerAt(plan, tc.stuckAt)
			if err := new(NodeService).SetEnable(other.Id, false); !errors.Is(err, inboundmove.ErrReserved) {
				t.Fatalf("the lost node was not locked: %v", err)
			}

			if err := ChangeDisabledInboundMove(ctx, inbound.UserId, job.OperationID, "abandon"); err != nil {
				t.Fatalf("give up: %v", err)
			}
			if status, err := ReadDisabledInboundMove(ctx, inbound.UserId, inbound.Id); err != nil || status.Phase != tc.wantPhase || status.Step != "" {
				t.Errorf("status = %+v, %v, want phase %q", status, err, tc.wantPhase)
			}
			if err := new(NodeService).SetEnable(other.Id, false); err != nil {
				t.Errorf("the lost node stays locked: %v", err)
			}
			if _, err := database.ReadInboundMoveRestoreHistory(db); err != nil {
				t.Errorf("a restore stays locked: %v", err)
			}
			n.sync()
			if held.Load() {
				t.Error("the node was never told to let go of the inbound")
			}
			n.sync()
			if got := n.remote.state(); got != tc.wantOwner {
				t.Errorf("the node holds %q, want %q", got, tc.wantOwner)
			}
			if got := n.panel(); got != tc.wantPanel {
				t.Errorf("the panel lists %q, want %q", got, tc.wantPanel)
			}
			host := map[string]int{owner: n.node.Id, lost: other.Id}[tc.wantHost]
			if got := n.row("moved"); got.NodeID == nil || *got.NodeID != host {
				t.Errorf("the inbound is on node %v, want %d", got.NodeID, host)
			}
			if tc.wantHost == owner {
				n.edit("moved", func(ib *model.Inbound) { ib.Listen = "127.0.0.1" })
				n.sync()
				if got := n.remote.inbounds(); len(got) != 2 || got[0].Listen+got[1].Listen != "127.0.0.1" {
					t.Errorf("an edit after giving up did not reach the node: %+v", got)
				}
			}
		})
	}
}

// An older build knows no release, and one whose token was replaced refuses it: asking on every pass kept the
// node pending for good. It is asked once more when it comes back as another build.
func TestARefusedReleaseDoesNotKeepTheNodePending(t *testing.T) {
	for _, tc := range []struct {
		code        int
		wantPending bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusForbidden, false},
		{http.StatusConflict, false},
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
	} {
		t.Run(strconv.Itoa(tc.code), func(t *testing.T) {
			n := newSyncedNode(t, "all", nil, identityInbound("in-443-tcp", 443, "moved", oursUUID, 700))
			db, ctx := database.GetDB(), t.Context()
			lost := model.Node{Name: "lost", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: uuid.NewString()}
			if err := db.Create(&lost).Error; err != nil {
				t.Fatal(err)
			}
			held := n.holdForMove(1)
			n.releaseAnswer.Store(int32(tc.code))
			inbound := n.row("moved")
			job := n.loseServerAt(inboundmove.Plan{
				OperationID: uuid.NewString(), InboundID: inbound.Id, SourceNodeID: n.node.Id, DestinationNodeID: lost.Id,
				SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
				SourceBinding:      model.InboundMoveHostBinding{InboundID: 1, Resource: "tag:in-443-tcp"},
				DestinationBinding: model.InboundMoveHostBinding{Resource: "tag:in-443-tcp"},
			}, inboundmove.StageDestination)
			if err := ChangeDisabledInboundMove(ctx, inbound.UserId, job.OperationID, "abandon"); err != nil {
				t.Fatal(err)
			}
			n.sync()
			row := reloadNode(t, n.node.Id)
			if row.ConfigDirty != tc.wantPending {
				t.Fatalf("pending = %v after the refusal, want %v", row.ConfigDirty, tc.wantPending)
			}
			n.releaseAnswer.Store(0)
			patch := HeartbeatPatch{Status: "online", ProbedAt: time.Now().Unix(), Guid: row.Guid, PanelVersion: "v9.9.9"}
			if applied, err := (&NodeService{}).UpdateHeartbeatForEnrollment(ctx, row, patch); err != nil || !applied {
				t.Fatalf("heartbeat applied = %v, %v", applied, err)
			}
			n.sync()
			if held.Load() {
				t.Error("the upgraded node was not asked again")
			}
			if reloadNode(t, n.node.Id).ConfigDirty {
				t.Error("the node stays pending after it let go")
			}
		})
	}
}

func TestARunningMoveIsNotGivenUp(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-running.db"))
	node := model.Node{Name: "dest", Address: "192.0.2.1", Port: 2053, Enable: true, Guid: uuid.NewString()}
	inbound := model.Inbound{Tag: "moving", Port: 443, Protocol: model.VLESS, UserId: 1}
	for _, row := range []any{&node, &inbound} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	job, err := (&InboundService{}).ReserveInboundMove(t.Context(), inboundmove.Plan{
		OperationID: uuid.NewString(), InboundID: inbound.Id, DestinationNodeID: node.Id, SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.BeginExecution(t.Context(), db, job.OperationID, job.Epoch); err != nil {
		t.Fatal(err)
	}
	if err := ChangeDisabledInboundMove(t.Context(), 1, job.OperationID, "abandon"); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("a move whose worker still sends commands was given up: %v", err)
	}
	if err := inboundmove.CheckInboundFence(t.Context(), db, inbound.Id); !errors.Is(err, inboundmove.ErrReserved) {
		t.Fatalf("the refusal released the reservation: %v", err)
	}
}

// The panel that was moving an inbound of this one is gone: nothing here could unlock it.
func TestReleasingAnInboundAnotherPanelWasMoving(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "move-held.db"))
	ctx := t.Context()
	mine := model.Inbound{Tag: "mine", Port: 443, Protocol: model.VLESS, UserId: 1, Settings: `{"clients":[]}`}
	if err := db.Create(&mine).Error; err != nil {
		t.Fatal(err)
	}
	p := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), InboundID: 22, Epoch: 4, ExpectedLocalID: mine.Id,
		Role: inboundmove.Source, Resource: "tag:mine", SnapshotDigest: strings.Repeat("a", 64), KeepDisabled: true,
		Authority: model.InboundMoveAuthority{
			CoordinatorIncarnation: strings.Repeat("b", 64), ParticipantIncarnation: inboundmove.CurrentIncarnation(),
			CredentialDigest: strings.Repeat("c", 64),
		},
	}
	if err := inboundmove.EnrollPeer(ctx, db, p.CoordinatorGUID, p.Authority); err != nil {
		t.Fatal(err)
	}
	if _, err := ReserveInboundMoveParticipant(ctx, p); err != nil {
		t.Fatal(err)
	}
	if fresh, err := InboundsHeldByOtherPanels(ctx, 1); err != nil || len(fresh) != 0 {
		t.Fatalf("a move that is going on is listed as stuck: %+v, %v", fresh, err)
	}
	if err := db.Model(&model.InboundMoveParticipant{}).Where("operation_id = ?", p.OperationID).
		UpdateColumn("created_at", time.Now().Add(-time.Hour).UnixMilli()).Error; err != nil {
		t.Fatal(err)
	}
	held, err := InboundsHeldByOtherPanels(ctx, 1)
	if err != nil || len(held) != 1 || held[0].OperationID != p.OperationID || held[0].InboundID != mine.Id || held[0].Tag != "mine" || held[0].Role != inboundmove.Source {
		t.Fatalf("held = %+v, %v", held, err)
	}
	if others, err := InboundsHeldByOtherPanels(ctx, 2); err != nil || len(others) != 0 {
		t.Fatalf("another user sees %+v, %v", others, err)
	}
	if err := ChangeDisabledInboundMove(ctx, 2, p.OperationID, "abandon"); err == nil {
		t.Fatal("another user released the inbound")
	}
	if err := ChangeDisabledInboundMove(ctx, 1, p.OperationID, "abandon"); err != nil {
		t.Fatal(err)
	}
	if err := inboundmove.CheckInboundFence(ctx, db, mine.Id); err != nil {
		t.Fatalf("the inbound stays locked: %v", err)
	}
	if left, err := InboundsHeldByOtherPanels(ctx, 1); err != nil || len(left) != 0 {
		t.Fatalf("still listed after the release: %+v, %v", left, err)
	}
	late := inboundmove.ParticipantIntent{Participant: p, Step: inboundmove.CaptureSource, RequestDigest: strings.Repeat("d", 64)}
	if _, _, err := ApplyInboundMoveParticipant(ctx, late, nil, false); !errors.Is(err, inboundmove.ErrInvalidPhase) {
		t.Fatalf("a coordinator that came back could go on: %v", err)
	}
}
