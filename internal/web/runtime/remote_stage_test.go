package runtime

import (
	"bytes"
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
	failStatus     int
	failCode       string
	failMsg        string
}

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
			if s.alreadyApplied {
				out := s.appliedOutcome
				s.mu.Unlock()
				writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
					Success: true,
					Obj: &nodepb.Envelope_InboundStageBegin{InboundStageBegin: &nodepb.InboundStageBeginResponse{
						AlreadyApplied:   true,
						AppliedInboundId: 7,
						AppliedTag:       "edge",
						RuntimeOutcome:   out,
					}},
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
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj: &nodepb.Envelope_InboundStageBegin{InboundStageBegin: &nodepb.InboundStageBeginResponse{
					Handle:         h,
					MaxTotalBytes:  wirecodec.StageMaxTotalBytes,
					MaxChunkBytes:  wirecodec.StageMaxChunkBytes,
					MaxChunks:      wirecodec.StageMaxChunks,
					MaxMemberships: wirecodec.StageMaxMemberships,
					TtlSeconds:     wirecodec.StageTTLSeconds,
				}},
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
			s.mu.Unlock()
			if gotHash != wantHash || req.PayloadSha256 != wantHash {
				writeFakeProto(w, http.StatusBadRequest, &nodepb.Envelope{Success: false, Code: wirecodec.StageIntegrityFailedCode})
				return
			}
			writeFakeProto(w, http.StatusOK, &nodepb.Envelope{
				Success: true,
				Obj: &nodepb.Envelope_InboundStageCommit{InboundStageCommit: &nodepb.InboundStageCommitResponse{
					InboundId:      7,
					Tag:            "edge",
					PayloadSha256:  wantHash,
					Committed:      true,
					RuntimeOutcome: out,
				}},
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
	fs := &fakeStageServer{caps: wirecodec.NodeCaps, configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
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
	fs := &fakeStageServer{caps: wirecodec.NodeCaps, configLimit: limit}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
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
		caps:          wirecodec.NodeCaps,
		configLimit:   limit,
		commitOutcome: nodepb.InboundStageRuntimeOutcome_INBOUND_STAGE_RUNTIME_RESTART_PENDING,
	}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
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
	if _, stamped := r.pushedFP[ib.Tag]; stamped {
		t.Fatal("RESTART_PENDING must not stamp pushedFP")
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
	pushed, err = r.reconcileInboundAt(ctx, ib, true, func() time.Time { return clock })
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
		caps:        wirecodec.NodeCaps,
		configLimit: limit,
		failStatus:  http.StatusTooManyRequests,
		failCode:    wirecodec.StageBusyCode,
		failMsg:     "secret-peer-internal-stack-trace",
	}
	srv := httptest.NewServer(fs.handler())
	defer srv.Close()

	r := NewRemote(nodeForPlainServer(t, srv, "verify", "tok"), nil)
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
