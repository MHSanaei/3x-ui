package runtime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

type fakeStageServer struct {
	mu             sync.Mutex
	caps           string
	configLimit    int
	handle         string
	payload        []byte
	expectedHash   string
	expectedTotal  int64
	chunksReceived int
	beginCalls     int
	chunkCalls     int
	commitCalls    int
	abortCalls     int
	ordinaryCalls  int
	commitOutcome  nodepb.InboundStageRuntimeOutcome
	alreadyApplied bool
	appliedOutcome nodepb.InboundStageRuntimeOutcome
	beginRespMod   func(*nodepb.InboundStageBeginResponse)
	commitRespMod  func(*nodepb.InboundStageCommitResponse)
	failStatus     int
	failCode       string
	failMsg        string
}

const (
	fakeStageIncarnation  = "0123456789abcdef0123456789abcdef:1"
	fakeStageBaselineHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func (s *fakeStageServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		caps := s.caps
		limit := s.configLimit
		s.mu.Unlock()
		if caps != "" {
			w.Header().Set(wirecodec.CapsHeader, caps)
		}
		if limit > 0 {
			w.Header().Set(wirecodec.ConfigLimitHeader, strconv.Itoa(limit))
		}
		if r.URL.Path == "/panel/api/inbounds/catalog" {
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj: &nodepb.Envelope_InboundCatalog{
					InboundCatalog: &nodepb.RemoteInboundOptionList{
						Items: []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "vless", Port: 443}},
					},
				},
			})
			return
		}
		raw, err := readFakeEnvelopeBody(r, limit)
		if err != nil {
			writeFakeProto(w, http.StatusRequestEntityTooLarge, &nodepb.Envelope{
				Success: false,
				Code:    wirecodec.ConfigTooLargeCode,
				Msg:     "config envelope exceeds the size limit",
				Obj:     &nodepb.Envelope_ConfigTooLarge{ConfigTooLarge: &nodepb.ConfigTooLargeRejection{LimitBytes: int64(limit)}},
			})
			return
		}

		switch r.URL.Path {
		case "/panel/api/inbounds/add", "/panel/api/inbounds/update/7":
			s.mu.Lock()
			s.ordinaryCalls++
			s.mu.Unlock()
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj:     &nodepb.Envelope_Inbound{Inbound: &nodepb.Inbound{Id: 7, Tag: "edge"}},
			})
		case "/panel/api/inbounds/stage/begin":
			var req nodepb.InboundStageBeginRequest
			_ = proto.Unmarshal(raw, &req)
			s.mu.Lock()
			s.beginCalls++
			if s.failStatus > 0 {
				st, code, msg := s.failStatus, s.failCode, s.failMsg
				s.mu.Unlock()
				writeFakeProto(w, st, &nodepb.Envelope{Success: false, Code: code, Msg: msg})
				return
			}
			mod := s.beginRespMod
			if s.alreadyApplied {
				out := s.appliedOutcome
				if out == nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_UNSPECIFIED {
					out = nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED
				}
				s.mu.Unlock()
				resp := &nodepb.InboundStageBeginResponse{
					MaxTotalBytes:       wirecodec.StageMaxTotalBytes,
					MaxChunkBytes:       wirecodec.StageMaxChunkBytes,
					MaxChunks:           wirecodec.StageMaxChunks,
					MaxMemberships:      wirecodec.StageMaxMemberships,
					TtlSeconds:          wirecodec.StageTTLSeconds,
					ReceiverIncarnation: fakeStageIncarnation,
					BaselineDigest:      fakeStageBaselineHash,
					AlreadyApplied:      true,
					AppliedInboundId:    7,
					AppliedTag:          "edge",
					RuntimeOutcome:      out,
				}
				if mod != nil {
					mod(resp)
				}
				writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_InboundStageBegin{InboundStageBegin: resp},
				})
				return
			}
			s.handle = "0123456789abcdef0123456789abcdef"
			s.payload = make([]byte, 0, req.TotalBytes)
			s.expectedHash = req.PayloadSha256
			s.expectedTotal = req.TotalBytes
			s.chunksReceived = 0
			h := s.handle
			s.mu.Unlock()
			resp := &nodepb.InboundStageBeginResponse{
				Handle:              h,
				MaxTotalBytes:       wirecodec.StageMaxTotalBytes,
				MaxChunkBytes:       wirecodec.StageMaxChunkBytes,
				MaxChunks:           wirecodec.StageMaxChunks,
				MaxMemberships:      wirecodec.StageMaxMemberships,
				TtlSeconds:          wirecodec.StageTTLSeconds,
				ReceiverIncarnation: fakeStageIncarnation,
				BaselineDigest:      fakeStageBaselineHash,
			}
			if mod != nil {
				mod(resp)
			}
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj:     &nodepb.Envelope_InboundStageBegin{InboundStageBegin: resp},
			})
		case "/panel/api/inbounds/stage/chunk":
			var req nodepb.InboundStageChunkRequest
			_ = proto.Unmarshal(raw, &req)
			s.mu.Lock()
			s.chunkCalls++
			s.payload = append(s.payload, req.Data...)
			s.chunksReceived++
			next := int32(s.chunksReceived)
			rec := int64(len(s.payload))
			s.mu.Unlock()
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj: &nodepb.Envelope_InboundStageChunk{InboundStageChunk: &nodepb.InboundStageChunkResponse{
					Handle:         req.Handle,
					AcceptedIndex:  req.Index,
					NextChunkIndex: next,
					ReceivedBytes:  rec,
				}},
			})
		case "/panel/api/inbounds/stage/commit":
			var req nodepb.InboundStageCommitRequest
			_ = proto.Unmarshal(raw, &req)
			s.mu.Lock()
			s.commitCalls++
			out := s.commitOutcome
			if out == nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_UNSPECIFIED {
				out = nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED
			}
			gotHash := wirecodec.Sha256Hex(s.payload)
			wantHash := s.expectedHash
			mod := s.commitRespMod
			s.mu.Unlock()
			if gotHash != wantHash || req.PayloadSha256 != wantHash {
				writeFakeProto(w, http.StatusBadRequest, &nodepb.Envelope{Success: false, Code: wirecodec.StageIntegrityFailedCode})
				return
			}
			resp := &nodepb.InboundStageCommitResponse{
				InboundId:      7,
				Tag:            "edge",
				PayloadSha256:  wantHash,
				Committed:      true,
				RuntimeOutcome: out,
			}
			if mod != nil {
				mod(resp)
			}
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj:     &nodepb.Envelope_InboundStageCommit{InboundStageCommit: resp},
			})
		case "/panel/api/inbounds/stage/abort":
			s.mu.Lock()
			s.abortCalls++
			s.mu.Unlock()
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{Success: true})
		default:
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{Success: true})
		}
	}
}

func readFakeEnvelopeBody(r *http.Request, limit int) ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if r.Header.Get("Content-Encoding") == wirecodec.EncodingZstd {
		raw, err = wirecodec.Decompress(raw, wirecodec.MaxDecodedConfigBytes)
		if err != nil {
			return nil, err
		}
	}
	if limit > 0 && len(raw) > limit {
		return nil, wirecodec.ErrDecodedTooLarge
	}
	return raw, nil
}

func writeFakeProto(w http.ResponseWriter, status int, env *nodepb.Envelope) {
	wire, _ := proto.Marshal(env)
	w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
	w.WriteHeader(status)
	_, _ = w.Write(wire)
}

func TestRemoteStagedBoundaryAndMixedVersionCompatibility(t *testing.T) {
	// Boundary: exact limit uses single ordinary RPC; limit+1 uses staged transfer on capable peer.
	const limit = 16 << 10
	fs := &fakeStageServer{caps: (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage), configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}

	baseIb := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: `{"clients":[],"note":""}`}
	baseSize := proto.Size(InboundConfigPushToProto(baseIb, r.node.Id))
	pad := limit - baseSize
	exactIb := *baseIb
	exactIb.Settings = `{"clients":[],"note":"` + strings.Repeat("a", pad) + `"}`
	if got := proto.Size(InboundConfigPushToProto(&exactIb, r.node.Id)); got != limit {
		// Protobuf varint length prefix grows by 1 byte across 128/16384 boundaries; adjust cleanly.
		exactIb.Settings = `{"clients":[],"note":"` + strings.Repeat("a", pad-(got-limit)) + `"}`
	}
	if got := proto.Size(InboundConfigPushToProto(&exactIb, r.node.Id)); got != limit {
		t.Fatalf("could not construct exact limit payload: got=%d want=%d", got, limit)
	}
	if err := r.AddInbound(ctx, &exactIb); err != nil {
		t.Fatalf("exact-limit AddInbound: %v", err)
	}
	if fs.ordinaryCalls != 1 || fs.beginCalls != 0 {
		t.Fatalf("exact limit used wrong path: ordinary=%d begin=%d", fs.ordinaryCalls, fs.beginCalls)
	}

	overIb := exactIb
	overIb.Settings = `{"clients":[],"note":"` + strings.Repeat("a", len(exactIb.Settings)-len(`{"clients":[],"note":""}`)+1) + `"}`
	if err := r.AddInbound(ctx, &overIb); err != nil {
		t.Fatalf("limit+1 staged AddInbound: %v", err)
	}
	if fs.beginCalls != 1 || fs.chunkCalls < 2 || fs.commitCalls != 1 || fs.ordinaryCalls != 1 {
		t.Fatalf("limit+1 staged counts unexpected: ordinary=%d begin=%d chunks=%d commit=%d",
			fs.ordinaryCalls, fs.beginCalls, fs.chunkCalls, fs.commitCalls)
	}
	wantRaw, _ := proto.Marshal(InboundConfigPushToProto(&overIb, r.node.Id))
	if !bytes.Equal(fs.payload, wantRaw) {
		t.Fatal("reassembled staged payload did not match sender protobuf bytes")
	}

	// Downgrade peer by dropping CapInboundConfigStage: must reject with CONFIG_TOO_LARGE, no staging.
	fs.mu.Lock()
	fs.caps = wirecodec.CapZstd + "," + wirecodec.CapProtobuf
	fs.mu.Unlock()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	prevFP := r.pushedFP[overIb.Tag].fingerprint
	overIb.Remark = "changed-after-downgrade"
	err := r.UpdateInbound(ctx, &overIb, &overIb)
	var tooLarge *InboundConfigTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("downgraded peer error = %v, want InboundConfigTooLargeError", err)
	}
	if fs.beginCalls != 1 || r.pushedFP[overIb.Tag].fingerprint != prevFP {
		t.Fatalf("downgraded peer attempted staging or overwrote pushedFP: begin=%d", fs.beginCalls)
	}
}

func TestRemoteStagedRecheckAbortsAndPreservesFingerprint(t *testing.T) {
	const limit = 12 << 10
	fs := &fakeStageServer{caps: (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage), configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}

	ib := &model.Inbound{
		Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
		Settings: `{"clients":[],"note":"` + strings.Repeat("x", 30<<10) + `"}`,
	}
	errSuperseded := errors.New("master revision superseded")
	var checks atomic.Int32
	recheckCtx := WithInboundReconcileRecheck(ctx, func() error {
		if checks.Add(1) >= 3 {
			return errSuperseded
		}
		return nil
	})
	err := r.AddInbound(recheckCtx, ib)
	if !errors.Is(err, errSuperseded) {
		t.Fatalf("err = %v, want superseded", err)
	}
	if fs.abortCalls != 1 || fs.commitCalls != 0 {
		t.Fatalf("superseded stage did not abort cleanly: abort=%d commit=%d", fs.abortCalls, fs.commitCalls)
	}
	if _, stamped := r.pushedFP[ib.Tag]; stamped {
		t.Fatal("superseded stage must not stamp pushedFP")
	}
}

func TestRemoteStagedRuntimePendingAndAlreadyAppliedConvergence(t *testing.T) {
	const limit = 12 << 10
	fs := &fakeStageServer{
		caps:          (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage),
		configLimit:   limit,
		commitOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING,
	}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}

	ib := &model.Inbound{
		Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
		Settings: `{"clients":[],"note":"` + strings.Repeat("y", 25<<10) + `"}`,
	}
	clock := time.Unix(1000, 0)
	pushed, err := r.reconcileInboundAt(ctx, ib, false, func() time.Time { return clock })
	if pushed || !errors.Is(err, ErrInboundStageRuntimePending) {
		t.Fatalf("pending commit got pushed=%t err=%v", pushed, err)
	}
	if _, stamped := r.pushedFP[ib.Tag]; stamped || len(r.pushedFP) != 0 {
		t.Fatal("RESTART_PENDING must not stamp pushedFP")
	}
	if len(r.remoteIDByTag) != 1 {
		t.Fatalf("RESTART_PENDING recorded unexpected mappings: %v", r.remoteIDByTag)
	}
	if id, ok := r.cacheGetTag(ib.Tag); !ok || id != 7 {
		t.Fatalf("RESTART_PENDING did not record committed remote ID: ok=%t id=%d", ok, id)
	}

	// Next tick after node Xray converges: Begin returns AlreadyApplied with zero chunk re-upload.
	fs.mu.Lock()
	fs.alreadyApplied = true
	fs.appliedOutcome = nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED
	chunksBefore := fs.chunkCalls
	fs.mu.Unlock()

	clock = clock.Add(time.Minute)
	targetCtx := WithInboundReconcileTarget(ctx, RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.VLESS})
	pushed, err = r.reconcileInboundAt(targetCtx, ib, true, func() time.Time { return clock })
	if err != nil || !pushed {
		t.Fatalf("already-applied convergence failed: pushed=%t err=%v", pushed, err)
	}
	if fs.chunkCalls != chunksBefore {
		t.Fatalf("already-applied re-uploaded chunks: before=%d after=%d", chunksBefore, fs.chunkCalls)
	}
	if _, stamped := r.pushedFP[ib.Tag]; !stamped {
		t.Fatal("converged staged revision did not stamp pushedFP")
	}
}

func TestRemoteStagedErrorSanitization(t *testing.T) {
	const limit = 12 << 10
	fs := &fakeStageServer{
		caps:        (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage),
		configLimit: limit,
		failStatus:  http.StatusTooManyRequests,
		failCode:    wirecodec.StageBusyCode,
		failMsg:     "secret-peer-internal-stack-trace",
	}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{
		Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
		Settings: `{"clients":[],"note":"` + strings.Repeat("z", 20<<10) + `"}`,
	}
	err := r.AddInbound(ctx, ib)
	if err == nil || strings.Contains(err.Error(), "secret-peer-internal-stack-trace") || !strings.Contains(err.Error(), wirecodec.StageBusyCode) {
		t.Fatalf("stage error leaked or misclassified: %v", err)
	}
}

func TestRemoteStagedSupersessionBeforePublication(t *testing.T) {
	const limit = 12 << 10
	errSuperseded := errors.New("master revision superseded")
	for _, tc := range []struct {
		name           string
		alreadyApplied bool
		commitOutcome  nodepb.InboundStageRuntimeOutcome
		appliedOutcome nodepb.InboundStageRuntimeOutcome
		served         func(*fakeStageServer) bool
	}{
		{
			name:          "pending commit ack",
			commitOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING,
			served: func(fs *fakeStageServer) bool {
				fs.mu.Lock()
				defer fs.mu.Unlock()
				return fs.commitCalls > 0
			},
		},
		{
			name:          "applied commit ack",
			commitOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED,
			served: func(fs *fakeStageServer) bool {
				fs.mu.Lock()
				defer fs.mu.Unlock()
				return fs.commitCalls > 0
			},
		},
		{
			name:           "already applied begin ack",
			alreadyApplied: true,
			appliedOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_APPLIED,
			served: func(fs *fakeStageServer) bool {
				fs.mu.Lock()
				defer fs.mu.Unlock()
				return fs.beginCalls > 0
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStageServer{
				caps:           (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage),
				configLimit:    limit,
				alreadyApplied: tc.alreadyApplied,
				commitOutcome:  tc.commitOutcome,
				appliedOutcome: tc.appliedOutcome,
			}
			srv := httptest.NewServer(fs.handler())
			defer srv.Close()
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
			ctx := t.Context()
			if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
				t.Fatal(err)
			}
			recheckCtx := WithInboundReconcileRecheck(ctx, func() error {
				if tc.served(fs) {
					return errSuperseded
				}
				return nil
			})
			ib := &model.Inbound{
				Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
				Settings: `{"clients":[],"note":"` + strings.Repeat("q", 25<<10) + `"}`,
			}
			err := r.AddInbound(recheckCtx, ib)
			if !errors.Is(err, errSuperseded) {
				t.Fatalf("err = %v, want superseded", err)
			}
			if len(r.remoteIDByTag) != 0 || len(r.pushedFP) != 0 || len(r.inboundRetries) != 0 || r.catalogVersion != 0 {
				t.Fatalf("superseded ack published state: ids=%v pushed=%v retries=%v catalog=%d",
					r.remoteIDByTag, r.pushedFP, r.inboundRetries, r.catalogVersion)
			}
			if fs.beginCalls != 1 {
				t.Fatalf("begin calls = %d, want 1", fs.beginCalls)
			}
			if tc.alreadyApplied {
				if fs.chunkCalls != 0 || fs.commitCalls != 0 {
					t.Fatalf("already-applied path transferred data: chunks=%d commits=%d", fs.chunkCalls, fs.commitCalls)
				}
			} else if fs.commitCalls != 1 || fs.chunkCalls == 0 {
				t.Fatalf("commit ack not reached: chunks=%d commits=%d", fs.chunkCalls, fs.commitCalls)
			}
			if fs.abortCalls != 0 {
				t.Fatalf("committed/already-applied stage aborted: abort=%d", fs.abortCalls)
			}
		})
	}
}

func TestRemoteStagedRejectsInconsistentAcknowledgments(t *testing.T) {
	const limit = 12 << 10
	validHash := strings.Repeat("a", 64)
	type ackCase struct {
		name           string
		alreadyApplied bool
		update         bool
		beginMod       func(*nodepb.InboundStageBeginResponse)
		commitMod      func(*nodepb.InboundStageCommitResponse)
		wantErr        string
	}
	cases := []ackCase{
		{
			name:     "normal begin malformed incarnation",
			beginMod: func(r *nodepb.InboundStageBeginResponse) { r.ReceiverIncarnation = "invalid-incarnation" },
			wantErr:  "staged inbound begin returned invalid receiver incarnation",
		},
		{
			name:     "normal begin malformed baseline digest",
			beginMod: func(r *nodepb.InboundStageBeginResponse) { r.BaselineDigest = "short" },
			wantErr:  "staged inbound begin returned invalid baseline digest",
		},
		{
			name:           "already applied with handle",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.Handle = "0123456789abcdef0123456789abcdef" },
			wantErr:        "staged inbound begin returned inconsistent already-applied acknowledgment",
		},
		{
			name:           "already applied zero id",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.AppliedInboundId = 0 },
			wantErr:        "staged inbound acknowledgment id does not match add",
		},
		{
			name:           "already applied negative id",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.AppliedInboundId = -1 },
			wantErr:        "staged inbound acknowledgment id does not match add",
		},
		{
			name:           "already applied mismatched tag",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.AppliedTag = "other-edge" },
			wantErr:        "staged inbound acknowledgment tag does not match",
		},
		{
			name:           "already applied unspecified outcome",
			alreadyApplied: true,
			beginMod: func(r *nodepb.InboundStageBeginResponse) {
				r.RuntimeOutcome = nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_UNSPECIFIED
			},
			wantErr: "staged inbound acknowledgment returned invalid runtime outcome",
		},
		{
			name:           "already applied unknown outcome",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.RuntimeOutcome = nodepb.InboundStageRuntimeOutcome(99) },
			wantErr:        "staged inbound acknowledgment returned invalid runtime outcome",
		},
		{
			name:           "already applied malformed incarnation",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.ReceiverIncarnation = "" },
			wantErr:        "staged inbound begin returned invalid receiver incarnation",
		},
		{
			name:           "already applied malformed baseline digest",
			alreadyApplied: true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.BaselineDigest = strings.ToUpper(validHash) },
			wantErr:        "staged inbound begin returned invalid baseline digest",
		},
		{
			name:           "already applied update mismatched id",
			alreadyApplied: true,
			update:         true,
			beginMod:       func(r *nodepb.InboundStageBeginResponse) { r.AppliedInboundId = 8 },
			wantErr:        "staged inbound acknowledgment id does not match update target",
		},
		{
			name:      "commit zero id",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.InboundId = 0 },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit negative id",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.InboundId = -7 },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit empty tag",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.Tag = "" },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit mismatched tag",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.Tag = "other-edge" },
			wantErr:   "staged inbound acknowledgment tag does not match",
		},
		{
			name:      "commit not committed",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.Committed = false },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit mismatched payload sha",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.PayloadSha256 = validHash },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name: "commit unspecified outcome",
			commitMod: func(r *nodepb.InboundStageCommitResponse) {
				r.RuntimeOutcome = nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_UNSPECIFIED
			},
			wantErr: "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit unknown outcome",
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.RuntimeOutcome = nodepb.InboundStageRuntimeOutcome(99) },
			wantErr:   "staged inbound commit returned incomplete acknowledgment",
		},
		{
			name:      "commit update mismatched id",
			update:    true,
			commitMod: func(r *nodepb.InboundStageCommitResponse) { r.InboundId = 8 },
			wantErr:   "staged inbound acknowledgment id does not match update target",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeStageServer{
				caps:           (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage),
				configLimit:    limit,
				alreadyApplied: tc.alreadyApplied,
				beginRespMod:   tc.beginMod,
				commitRespMod:  tc.commitMod,
			}
			srv := httptest.NewServer(fs.handler())
			defer srv.Close()
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
			ctx := t.Context()
			if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
				t.Fatal(err)
			}
			ib := &model.Inbound{
				Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
				Settings: `{"clients":[],"note":"` + strings.Repeat("r", 25<<10) + `"}`,
			}
			if tc.update {
				r.cacheSet("edge", 7)
			}
			beforeCatalog := r.catalogVersion
			var err error
			if tc.update {
				err = r.UpdateInbound(ctx, ib, ib)
			} else {
				err = r.AddInbound(ctx, ib)
			}
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if len(r.pushedFP) != 0 {
				t.Fatalf("rejected ack published pushedFP: %v", r.pushedFP)
			}
			if tc.update {
				if len(r.remoteIDByTag) != 1 || r.remoteIDByTag["edge"] != 7 || r.catalogVersion != beforeCatalog {
					t.Fatalf("rejected update ack mutated tag cache: ids=%v catalog=%d wantCatalog=%d",
						r.remoteIDByTag, r.catalogVersion, beforeCatalog)
				}
			} else if len(r.remoteIDByTag) != 0 || len(r.inboundRetries) != 0 || r.catalogVersion != beforeCatalog {
				t.Fatalf("rejected ack published cache: ids=%v retries=%v catalog=%d wantCatalog=%d",
					r.remoteIDByTag, r.inboundRetries, r.catalogVersion, beforeCatalog)
			}
			if tc.alreadyApplied && (fs.chunkCalls != 0 || fs.commitCalls != 0) {
				t.Fatalf("rejected already-applied ack uploaded chunks: chunks=%d commits=%d", fs.chunkCalls, fs.commitCalls)
			}
		})
	}
}

func TestRemoteReconcileInboundOrdinarySkipUnchanged(t *testing.T) {
	const limit = 12 << 10
	fs := &fakeStageServer{caps: (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage), configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: `{"clients":[]}`}
	pushed, err := r.ReconcileInbound(ctx, ib, false)
	if err != nil || !pushed {
		t.Fatalf("first reconcile: pushed=%t err=%v, want push", pushed, err)
	}
	if fs.ordinaryCalls != 1 || fs.beginCalls != 0 {
		t.Fatalf("ordinary push used wrong path: ordinary=%d begin=%d", fs.ordinaryCalls, fs.beginCalls)
	}
	pushed, err = r.ReconcileInbound(ctx, ib, true)
	if err != nil || pushed {
		t.Fatalf("unchanged reconcile: pushed=%t err=%v, want skip", pushed, err)
	}
	if fs.ordinaryCalls != 1 || fs.beginCalls != 0 {
		t.Fatalf("unchanged reconcile pushed again: ordinary=%d begin=%d", fs.ordinaryCalls, fs.beginCalls)
	}
}

func TestRemoteStagedRejectsUnsupportedProtocolsAndTransitions(t *testing.T) {
	const limit = 12 << 10
	fs := &fakeStageServer{caps: (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage), configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}

	// Ordinary <= limit sidecar Add/Update stays on the single-RPC path.
	smallMT := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.MTProto, Port: 443, Enable: true, Settings: `{"clients":[]}`}
	if err := r.AddInbound(ctx, smallMT); err != nil {
		t.Fatalf("small mtproto AddInbound: %v", err)
	}
	smallMT.Remark = "small-update"
	if err := r.UpdateInbound(ctx, smallMT, smallMT); err != nil {
		t.Fatalf("small mtproto UpdateInbound: %v", err)
	}
	if fs.ordinaryCalls != 2 || fs.beginCalls != 0 {
		t.Fatalf("small mtproto used wrong path: ordinary=%d begin=%d", fs.ordinaryCalls, fs.beginCalls)
	}
	prevFP := r.pushedFP[smallMT.Tag].fingerprint

	largeSettings := `{"clients":[],"note":"` + strings.Repeat("z", limit+4096) + `"}`
	// Oversized unsupported Add must reject via preflight without touching stage endpoints.
	for _, proto := range []model.Protocol{model.MTProto, model.TUIC, model.AmneziaWG, model.VMESS} {
		over := &model.Inbound{Id: 2, Tag: "over-" + string(proto), Protocol: proto, Port: 443, Enable: true, Settings: largeSettings}
		err := r.AddInbound(ctx, over)
		var tooLarge *InboundConfigTooLargeError
		if !errors.As(err, &tooLarge) {
			t.Fatalf("oversized %s AddInbound err = %v, want InboundConfigTooLargeError", proto, err)
		}
		if _, stamped := r.pushedFP[over.Tag]; stamped {
			t.Fatalf("oversized %s AddInbound stamped pushedFP", proto)
		}
	}

	// Oversized cross-protocol transitions involving sidecars must not stage or overwrite pushedFP.
	vlessBig := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: largeSettings}
	mtBig := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.MTProto, Port: 443, Enable: true, Settings: largeSettings}
	tuicSmall := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.TUIC, Port: 443, Enable: true, Settings: `{"clients":[]}`}
	for _, tc := range []struct {
		name      string
		oldIb     *model.Inbound
		newIb     *model.Inbound
		resetCaps bool
	}{
		{name: "vless-to-mtproto-preflight", oldIb: vlessBig, newIb: mtBig},
		{name: "tuic-to-vless-preflight", oldIb: tuicSmall, newIb: vlessBig},
		{name: "mtproto-to-mtproto-413-fallback", oldIb: smallMT, newIb: mtBig, resetCaps: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.resetCaps {
				// Pretend sender has a larger limit so the receiver returns 413 CONFIG_TOO_LARGE.
				r.mu.Lock()
				r.configLimit = limit * 4
				r.mu.Unlock()
			}
			err := r.UpdateInbound(ctx, tc.oldIb, tc.newIb)
			var tooLarge *InboundConfigTooLargeError
			if !errors.As(err, &tooLarge) {
				t.Fatalf("err = %v, want InboundConfigTooLargeError", err)
			}
			if fs.beginCalls != 0 {
				t.Fatalf("unsupported protocol invoked stage begin: calls=%d", fs.beginCalls)
			}
			if r.pushedFP["edge"].fingerprint != prevFP {
				t.Fatal("rejected oversized transition mutated pushedFP")
			}
		})
	}
}

func TestRemoteStagedCapsControlResponsesAndFencesIdentityEpoch(t *testing.T) {
	const limit = 12 << 10

	t.Run("oversized control response rejected without cache pollution", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(wirecodec.CapsHeader, (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage))
			w.Header().Set(wirecodec.ConfigLimitHeader, strconv.Itoa(limit))
			if strings.HasSuffix(r.URL.Path, "/stage/begin") {
				w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(bytes.Repeat([]byte("A"), maxStageControlResponseBytes+1))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true}`))
		}))
		defer srv.Close()

		r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
		ctx := t.Context()
		if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
			t.Fatal(err)
		}
		ib := &model.Inbound{
			Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
			Settings: `{"clients":[],"note":"` + strings.Repeat("r", 25<<10) + `"}`,
		}
		err := r.AddInbound(ctx, ib)
		if !errors.Is(err, errRemoteResponseTooLarge) {
			t.Fatalf("oversized stage response err = %v, want errRemoteResponseTooLarge", err)
		}
		if len(r.remoteIDByTag) != 0 || len(r.pushedFP) != 0 {
			t.Fatalf("oversized response mutated cache: ids=%v fp=%v", r.remoteIDByTag, r.pushedFP)
		}
	})

	t.Run("delayed commit ack after identity invalidation does not publish cache or pushedFP", func(t *testing.T) {
		var r *Remote
		fs := &fakeStageServer{
			caps:        (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage),
			configLimit: limit,
			commitRespMod: func(*nodepb.InboundStageCommitResponse) {
				// Simulate concurrent node reset/rebind before Commit response is finalized.
				r.invalidateSnapshotIdentity()
			},
		}
		srv := httptest.NewServer(fs.handler())
		defer srv.Close()

		r = NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
		ctx := t.Context()
		if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
			t.Fatal(err)
		}
		ib := &model.Inbound{
			Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
			Settings: `{"clients":[],"note":"` + strings.Repeat("r", 25<<10) + `"}`,
		}
		err := r.AddInbound(ctx, ib)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("commit racing identity invalidation err = %v, want context.Canceled", err)
		}
		if len(r.remoteIDByTag) != 0 || len(r.pushedFP) != 0 {
			t.Fatalf("stale commit ack polluted cache after identity invalidation: ids=%v fp=%v", r.remoteIDByTag, r.pushedFP)
		}
	})

	t.Run("sender preflight rejects non-canonical roster and oversized non-roster metadata", func(t *testing.T) {
		fs := &fakeStageServer{caps: (wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage), configLimit: limit}
		srv := httptest.NewServer(fs.handler())
		defer srv.Close()

		r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
		ctx := t.Context()
		if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
			t.Fatal(err)
		}
		badRoster := &model.Inbound{
			Id: 1, Tag: "edge-bad-roster", Protocol: model.VLESS, Port: 443, Enable: true,
			Settings: `{"users":[{"id":"11111111-1111-4111-8111-111111111111"}],"pad":"` + strings.Repeat("x", limit+4096) + `"}`,
		}
		if err := r.AddInbound(ctx, badRoster); !errors.Is(err, wirecodec.InboundValidationFailed) {
			t.Fatalf("users alias preflight err = %v, want InboundValidationFailed", err)
		}
		overMeta := &model.Inbound{
			Id: 2, Tag: "edge-over-meta", Protocol: model.VLESS, Port: 443, Enable: true,
			Settings:       `{"clients":[]}`,
			StreamSettings: `{"network":"tcp","pad":"` + strings.Repeat("m", wirecodec.StageMaxMetadataBytes+64) + `"}`,
		}
		var tooLarge *InboundConfigTooLargeError
		if err := r.AddInbound(ctx, overMeta); !errors.As(err, &tooLarge) {
			t.Fatalf("oversized non-roster metadata preflight err = %v, want InboundConfigTooLargeError", err)
		}
		if fs.beginCalls != 0 {
			t.Fatalf("preflight-rejected payloads called /stage/begin %d times", fs.beginCalls)
		}
	})
}

func TestRemoteStageOptInAndHourlyNotice(t *testing.T) {
	const limit = 16 << 10
	fs := &fakeStageServer{caps: wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage, configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	enabled := false
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return enabled })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{
		Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
		Settings: `{"clients":[],"note":"` + strings.Repeat("a", 2*limit) + `"}`,
	}
	at := time.Now()
	now := func() time.Time { return at }
	var sizeErr *InboundConfigTooLargeError
	if pushed, err := r.reconcileInboundAt(ctx, ib, false, now); pushed ||
		!errors.Is(err, ErrInboundStageDisabled) || !errors.As(err, &sizeErr) {
		t.Fatalf("default off: pushed=%v err=%v", pushed, err)
	}
	if fs.beginCalls != 0 {
		t.Fatal("disabled master attempted staging")
	}
	at = at.Add(10 * time.Minute)
	if _, err := r.reconcileInboundAt(ctx, ib, false, now); !errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("early retry: %v", err)
	}
	ib.Remark = "new revision"
	if _, err := r.reconcileInboundAt(ctx, ib, false, now); !errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("revision edit repeated the warning: %v", err)
	}
	at = at.Add(50 * time.Minute)
	if _, err := r.reconcileInboundAt(ctx, ib, false, now); !errors.Is(err, ErrInboundStageDisabled) {
		t.Fatalf("missing hourly reminder: %v", err)
	}
	enabled = true
	at = at.Add(time.Second)
	if pushed, err := r.reconcileInboundAt(ctx, ib, false, now); !pushed || err != nil {
		t.Fatalf("opt-in should bypass cooldown: pushed=%v err=%v", pushed, err)
	}
	if fs.beginCalls != 1 || fs.commitCalls != 1 {
		t.Fatalf("opt-in did not use stage: begin=%d commit=%d", fs.beginCalls, fs.commitCalls)
	}
}

func TestRemoteStageOptOutStillRetriesOrdinaryConfig(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(strconv.FormatBool(exists), func(t *testing.T) {
			const limit = 16 << 10
			fs := &fakeStageServer{caps: wirecodec.NodeCaps, configLimit: limit}
			srv := httptest.NewServer(fs.handler())
			defer srv.Close()
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return false })
			ctx := t.Context()
			if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
				t.Fatal(err)
			}
			ib := &model.Inbound{
				Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
				Settings: `{"clients":[],"note":"` + strings.Repeat("a", 2*limit) + `"}`,
			}
			at := time.Now()
			now := func() time.Time { return at }
			reqCtx := ctx
			if exists {
				reqCtx = WithInboundReconcileTarget(ctx, RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.VLESS})
			}
			if pushed, err := r.reconcileInboundAt(reqCtx, ib, exists, now); pushed || !errors.Is(err, ErrInboundStageDisabled) {
				t.Fatalf("first attempt: pushed=%v err=%v", pushed, err)
			}
			if len(r.pushedFP) != 0 {
				t.Fatal("refused revision was marked pushed")
			}
			fs.mu.Lock()
			fs.configLimit = 4 * limit
			fs.mu.Unlock()
			if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
				t.Fatal(err)
			}

			at = at.Add(17 * time.Second)
			if pushed, err := r.reconcileInboundAt(reqCtx, ib, exists, now); !pushed || err != nil {
				t.Fatalf("ordinary retry after limit increase: pushed=%v err=%v", pushed, err)
			}
			if fs.beginCalls != 0 || fs.ordinaryCalls != 1 || len(r.inboundRetries) != 0 {
				t.Fatalf("ordinary retry: begin=%d ordinary=%d retries=%d", fs.beginCalls, fs.ordinaryCalls, len(r.inboundRetries))
			}
			if got := r.pushedFP[ib.Tag].fingerprint; got != wireFingerprint(wireInbound(ib, r.node.Id)) {
				t.Fatalf("pushed fingerprint = %q", got)
			}
		})
	}
}

func TestRemoteStageStaleCapabilityHonorsReceiverOptOut(t *testing.T) {
	const limit = 16 << 10
	fs := &fakeStageServer{caps: wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage, configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()
	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return true })
	ctx := t.Context()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	fs.mu.Lock()
	fs.caps = wirecodec.NodeCaps
	fs.failStatus = http.StatusConflict
	fs.failCode = wirecodec.StageDisabledCode
	fs.mu.Unlock()
	ib := &model.Inbound{
		Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true,
		Settings: `{"clients":[],"note":"` + strings.Repeat("a", 2*limit) + `"}`,
	}
	at := time.Now()
	now := func() time.Time { return at }
	if pushed, err := r.reconcileInboundAt(ctx, ib, false, now); pushed || !errors.Is(err, ErrInboundStageDisabled) {
		t.Fatalf("receiver opt-out: pushed=%v err=%v", pushed, err)
	}
	if r.nodeSupportsStagedConfig() || fs.beginCalls != 1 || fs.chunkCalls != 0 {
		t.Fatalf("stale advertised capability not retired: begin=%d chunks=%d", fs.beginCalls, fs.chunkCalls)
	}
	at = at.Add(time.Minute)
	if _, err := r.reconcileInboundAt(ctx, ib, false, now); !errors.Is(err, ErrInboundReconcileCoolingDown) {
		t.Fatalf("unexpected retry while peer is off: %v", err)
	}
	fs.mu.Lock()
	fs.caps = wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage
	fs.failStatus = 0
	fs.failCode = ""
	fs.mu.Unlock()
	if _, err := r.do(ctx, http.MethodGet, "ping", nil); err != nil {
		t.Fatal(err)
	}
	if pushed, err := r.reconcileInboundAt(ctx, ib, false, now); !pushed || err != nil {
		t.Fatalf("receiver opt-in did not bypass cooldown: pushed=%v err=%v", pushed, err)
	}
	if fs.commitCalls != 1 {
		t.Fatal("enabled transfer did not commit")
	}
}

func TestRemoteScheduledUpdateRequiresProvenActualVLESS(t *testing.T) {
	const limit = 12 << 10
	largeSettings := `{"clients":[],"note":"` + strings.Repeat("p", limit+4096) + `"}`

	newServer := func(t *testing.T, catalog []*nodepb.RemoteInboundOption, stageEnabled bool) (*Remote, *fakeStageServer, *atomic.Value) {
		t.Helper()
		var lastBeginTag atomic.Value
		lastBeginTag.Store("")
		fs := &fakeStageServer{
			caps:        wirecodec.NodeCaps + "," + wirecodec.CapInboundConfigStage,
			configLimit: limit,
		}
		baseHandler := fs.handler()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/panel/api/inbounds/catalog" {
				w.Header().Set(wirecodec.CapsHeader, fs.caps)
				w.Header().Set(wirecodec.ConfigLimitHeader, strconv.Itoa(fs.configLimit))
				writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_InboundCatalog{InboundCatalog: &nodepb.RemoteInboundOptionList{Items: catalog}},
				})
				return
			}
			if r.URL.Path == "/panel/api/inbounds/stage/begin" {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var req nodepb.InboundStageBeginRequest
				if proto.Unmarshal(raw, &req) == nil {
					lastBeginTag.Store(req.TargetTag)
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(srv.Close)
		r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil, func() bool { return stageEnabled })
		if _, err := r.do(t.Context(), http.MethodGet, "ping", nil); err != nil {
			t.Fatal(err)
		}
		return r, fs, &lastBeginTag
	}

	ineligibleCases := []struct {
		name      string
		target    *RemoteInboundOption
		stale413  bool
		stageFlag bool
	}{
		{
			name:      "actual-non-vless-preflight",
			target:    &RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.VMESS},
			stageFlag: true,
		},
		{
			name:      "actual-non-vless-413-fallback",
			target:    &RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.VMESS},
			stale413:  true,
			stageFlag: true,
		},
		{
			name:      "actual-non-vless-stage-disabled-not-wrapped",
			target:    &RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.Trojan},
			stageFlag: false,
		},
		{
			name:      "missing-or-ambiguous-target-preflight",
			target:    nil,
			stageFlag: true,
		},
		{
			name:      "missing-or-ambiguous-target-413-fallback",
			target:    nil,
			stale413:  true,
			stageFlag: true,
		},
		{
			name:      "unknown-blank-protocol-target",
			target:    &RemoteInboundOption{Id: 7, Tag: "edge", Protocol: ""},
			stageFlag: true,
		},
		{
			name:      "mismatched-target-id",
			target:    &RemoteInboundOption{Id: 99, Tag: "edge", Protocol: model.VLESS},
			stageFlag: true,
		},
	}

	for _, tc := range ineligibleCases {
		t.Run(tc.name, func(t *testing.T) {
			r, fs, _ := newServer(t, []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "vmess", Port: 443}}, tc.stageFlag)
			// Seed a prior ordinary push so we can prove rejected reconcile never overwrites pushedFP.
			prev := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VMESS, Port: 443, Enable: true, Settings: `{"clients":[]}`}
			if err := r.UpdateInbound(t.Context(), prev, prev); err != nil {
				t.Fatalf("seed ordinary update: %v", err)
			}
			prevFP := r.pushedFP["edge"].fingerprint
			if tc.stale413 {
				r.mu.Lock()
				r.configLimit = limit * 4
				r.mu.Unlock()
			}
			ctx := t.Context()
			if tc.target != nil {
				ctx = WithInboundReconcileTarget(ctx, *tc.target)
			}
			over := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: largeSettings}
			pushed, err := r.ReconcileInbound(ctx, over, true)
			var tooLarge *InboundConfigTooLargeError
			if pushed || !errors.As(err, &tooLarge) {
				t.Fatalf("pushed=%t err=%v, want InboundConfigTooLargeError", pushed, err)
			}
			if errors.Is(err, ErrInboundStageDisabled) {
				t.Fatalf("ineligible transition wrapped as ErrInboundStageDisabled: %v", err)
			}
			if fs.beginCalls != 0 {
				t.Fatalf("ineligible reconcile called /stage/begin %d times", fs.beginCalls)
			}
			if r.pushedFP["edge"].fingerprint != prevFP {
				t.Fatal("rejected reconcile mutated pushedFP")
			}
		})
	}

	t.Run("small-cross-protocol-stays-ordinary", func(t *testing.T) {
		r, fs, _ := newServer(t, []*nodepb.RemoteInboundOption{{Id: 7, Tag: "edge", Protocol: "vmess", Port: 443}}, true)
		ctx := WithInboundReconcileTarget(t.Context(), RemoteInboundOption{Id: 7, Tag: "edge", Protocol: model.VMESS})
		small := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: `{"clients":[]}`}
		pushed, err := r.ReconcileInbound(ctx, small, true)
		if !pushed || err != nil {
			t.Fatalf("small cross-protocol reconcile: pushed=%t err=%v", pushed, err)
		}
		if fs.ordinaryCalls != 1 || fs.beginCalls != 0 {
			t.Fatalf("small cross-protocol path: ordinary=%d begin=%d", fs.ordinaryCalls, fs.beginCalls)
		}
	})

	for _, tc := range []struct {
		name      string
		remoteTag string
		alias     bool
		stale413  bool
	}{
		{name: "proven-vless-same-tag-413-fallback", remoteTag: "edge", stale413: true},
		{name: "proven-vless-alias-preflight-and-clears-alias", remoteTag: "node-side-edge", alias: true},
		{name: "proven-vless-alias-413-fallback", remoteTag: "node-side-edge", alias: true, stale413: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, fs, lastBeginTag := newServer(t, []*nodepb.RemoteInboundOption{{Id: 7, Tag: tc.remoteTag, Protocol: "vless", Port: 443}}, true)
			over := &model.Inbound{Id: 1, Tag: "edge", Protocol: model.VLESS, Port: 443, Enable: true, Settings: largeSettings}
			target := RemoteInboundOption{Id: 7, Tag: tc.remoteTag, Protocol: model.VLESS, Port: 443}
			if tc.alias {
				over.NodeDeliveredFp = "prior-delivered-fp"
				r.AdoptInboundAlias(over, target)
			}
			if tc.stale413 {
				r.mu.Lock()
				r.configLimit = limit * 4
				r.mu.Unlock()
			}
			ctx := WithInboundReconcileTarget(t.Context(), target)
			pushed, err := r.ReconcileInbound(ctx, over, true)
			if !pushed || err != nil {
				t.Fatalf("proven VLESS reconcile: pushed=%t err=%v", pushed, err)
			}
			if fs.beginCalls != 1 || fs.commitCalls != 1 {
				t.Fatalf("proven VLESS did not stage: begin=%d commit=%d", fs.beginCalls, fs.commitCalls)
			}
			if gotTag, _ := lastBeginTag.Load().(string); gotTag != tc.remoteTag {
				t.Fatalf("stage begin TargetTag = %q, want %q", gotTag, tc.remoteTag)
			}
			if tc.alias {
				r.mu.RLock()
				_, stillAliased := r.adoptedAliases[over.Tag]
				r.mu.RUnlock()
				if stillAliased {
					t.Fatal("stale adopted alias survived staged commit tag convergence")
				}
			}
		})
	}
}
