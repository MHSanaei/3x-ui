package runtime

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	goruntime "runtime"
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
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
)

func seedSplitRemoteForTest(r *Remote, caps string, useProto, useParts bool) {
	r.recordCaps(http.Header{wirecodec.CapsHeader: []string{caps}})
	if !useProto {
		r.clearProtobufSupport()
	}
	r.snapshotSeenEpochs = r.snapshotEpochs
	r.snapshotUseStructureParts = useParts
}

func testPartToken(id int) string {
	return fmt.Sprintf("%064x", id)
}

func testStructRev(n int) string {
	return fmt.Sprintf("%064x", n)
}

func writeTestSnapshotEnvelope(t *testing.T, w http.ResponseWriter, req *http.Request, useProto, useGzip bool, caps, partToken string, envJSON []byte, envPB *nodepb.Envelope) {
	t.Helper()
	w.Header().Set(wirecodec.CapsHeader, caps)
	if partToken != "" {
		w.Header().Set(wirecodec.SnapshotPartTokenHeader, partToken)
	}
	payload := envJSON
	if useProto {
		var err error
		payload, err = proto.Marshal(envPB)
		if err != nil {
			t.Fatalf("marshal pb: %v", err)
		}
		w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if useGzip && strings.Contains(req.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		_, _ = gz.Write(payload)
		_ = gz.Close()
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	_, _ = w.Write(payload)
}

// Verify exact-limit and limit+1 enforcement for the per-RPC and aggregate byte caps,
// ref count 256/257, declared Content-Length, and decompressed gzip in JSON and Protobuf (#7646).
func TestRemoteSnapshotSplitBoundsAndCodecs(t *testing.T) {
	splitCaps := wirecodec.CapTrafficSnapshot + "," + wirecodec.CapTrafficSnapshotStructureParts + "," + wirecodec.CapProtobuf

	t.Run("ref count 256 allowed and 257 rejected as size_limit in JSON and Protobuf", func(t *testing.T) {
		for _, useProto := range []bool{false, true} {
			name := "json"
			if useProto {
				name = "protobuf"
			}
			t.Run(name, func(t *testing.T) {
				makeRefs := func(n int) (*NodeTrafficSnapshotV1, map[int]*model.Inbound) {
					refs := make([]NodeSnapshotInboundRef, n)
					counters := make([]NodeInboundTraffic, n)
					parts := make(map[int]*model.Inbound, n)
					for i := range n {
						id := i + 1
						refs[i] = NodeSnapshotInboundRef{ID: id, Token: testPartToken(id)}
						counters[i] = NodeInboundTraffic{ID: id, Up: int64(id)}
						parts[id] = &model.Inbound{Id: id, Tag: fmt.Sprintf("in-%d", id), Protocol: model.VLESS, Settings: `{"clients":[]}`}
					}
					return &NodeTrafficSnapshotV1{
						Version: 1, Revision: "rev-refs", StructureRevision: testStructRev(1),
						Structure:      &NodeSnapshotStructure{InboundRefs: refs, Attachments: []NodeSnapshotAttachment{}},
						InboundTraffic: counters,
						Clients:        []NodeClientTraffic{},
					}, parts
				}

				for _, count := range []int{MaxSnapshotInboundRefs, MaxSnapshotInboundRefs + 1} {
					manifest, parts := makeRefs(count)
					var legacyHits, partHits atomic.Int64
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
						if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
							legacyHits.Add(1)
							http.NotFound(w, req)
							return
						}
						if rawID := req.URL.Query().Get("structurePart"); rawID != "" {
							partHits.Add(1)
							id, _ := strconv.Atoi(rawID)
							ib := parts[id]
							b, _ := json.Marshal(struct {
								Success bool           `json:"success"`
								Obj     *model.Inbound `json:"obj"`
							}{true, ib})
							writeTestSnapshotEnvelope(t, w, req, useProto, false, splitCaps, testPartToken(id), b, &nodepb.Envelope{
								Success: true, Obj: &nodepb.Envelope_Inbound{Inbound: InboundPartToProto(ib)},
							})
							return
						}
						b, _ := json.Marshal(struct {
							Success bool                   `json:"success"`
							Obj     *NodeTrafficSnapshotV1 `json:"obj"`
						}{true, manifest})
						writeTestSnapshotEnvelope(t, w, req, useProto, false, splitCaps, "", b, &nodepb.Envelope{
							Success: true, Obj: &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(manifest)},
						})
					}))
					defer srv.Close()

					r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
					seedSplitRemoteForTest(r, splitCaps, useProto, true)
					snap, err := r.FetchTrafficSnapshot(context.Background())
					if count == MaxSnapshotInboundRefs {
						if err != nil || snap == nil || len(snap.Inbounds) != MaxSnapshotInboundRefs {
							t.Fatalf("at-limit (%d refs) failed: snap=%v err=%v", count, snap, err)
						}
						if partHits.Load() != int64(MaxSnapshotInboundRefs) {
							t.Fatalf("partHits = %d, want %d", partHits.Load(), MaxSnapshotInboundRefs)
						}
					} else {
						if err == nil || snap != nil {
							t.Fatalf("over-limit (%d refs) succeeded unexpectedly", count)
						}
						if got := SnapshotFetchFailure(err); got != "size_limit" {
							t.Fatalf("over-limit failure = %q (%v), want size_limit", got, err)
						}
						if partHits.Load() != 0 || legacyHits.Load() != 0 {
							t.Fatalf("over-limit made partHits=%d legacyHits=%d, want 0/0", partHits.Load(), legacyHits.Load())
						}
					}
				}
			})
		}
	})

	t.Run("exact per-RPC and aggregate boundaries with gzip and content-length", func(t *testing.T) {
		// The real 64/128 MiB caps outran the 30s fetch window under -race on a slow runner.
		const responseCap, aggregateCap = 64 << 10, 128 << 10
		newCappedRemote := func(t *testing.T, srv *httptest.Server) *Remote {
			r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
			r.maxResponseBytes, r.maxSnapshotAggregateBytes = responseCap, aggregateCap
			return r
		}
		buildSizedJSONPart := func(id int, targetLen int) []byte {
			base := fmt.Sprintf(`{"success":true,"obj":{"id":%d,"tag":"in-%d","protocol":"vless","settings":"{\"clients\":[]}"}}`, id, id)
			if targetLen < len(base) {
				t.Fatalf("targetLen %d too small", targetLen)
			}
			buf := make([]byte, targetLen)
			copy(buf, base)
			for i := len(base); i < len(buf); i++ {
				buf[i] = ' '
			}
			return buf
		}
		precompressGzip := func(raw []byte) []byte {
			var out bytes.Buffer
			gz, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gz.Write(raw); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			return out.Bytes()
		}

		// Manifest + 3 parts whose total decoded size hits the aggregate cap vs cap + 1 (and a single part at its cap).
		for _, tc := range []struct {
			name      string
			singleCap bool
			overBy    int
		}{
			{name: "json_single_over_by_0", singleCap: true, overBy: 0},
			{name: "json_single_over_by_1", singleCap: true, overBy: 1},
			{name: "aggregate_over_by_0", singleCap: false, overBy: 0},
			{name: "aggregate_over_by_1", singleCap: false, overBy: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				refs := []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}}
				counters := []NodeInboundTraffic{{ID: 1}}
				if !tc.singleCap {
					refs = append(refs, NodeSnapshotInboundRef{ID: 2, Token: testPartToken(2)}, NodeSnapshotInboundRef{ID: 3, Token: testPartToken(3)})
					counters = append(counters, NodeInboundTraffic{ID: 2}, NodeInboundTraffic{ID: 3})
				}
				manifest := &NodeTrafficSnapshotV1{
					Version: 1, Revision: "rev-agg", StructureRevision: testStructRev(9),
					Structure:      &NodeSnapshotStructure{InboundRefs: refs, Attachments: []NodeSnapshotAttachment{}},
					InboundTraffic: counters,
					Clients:        []NodeClientTraffic{},
				}
				manifestRaw, _ := json.Marshal(struct {
					Success bool                   `json:"success"`
					Obj     *NodeTrafficSnapshotV1 `json:"obj"`
				}{true, manifest})

				rawParts := make(map[int][]byte, len(refs))
				gzParts := make(map[int][]byte, len(refs))
				if tc.singleCap {
					p1 := buildSizedJSONPart(1, responseCap+tc.overBy)
					if len(p1) != responseCap+tc.overBy {
						t.Fatalf("part1 len = %d, want %d", len(p1), responseCap+tc.overBy)
					}
					gzParts[1] = precompressGzip(p1)
				} else {
					p1 := buildSizedJSONPart(1, responseCap)
					p2 := buildSizedJSONPart(2, responseCap/2)
					rem := aggregateCap - len(manifestRaw) - len(p1) - len(p2) + tc.overBy
					p3 := buildSizedJSONPart(3, rem)
					if total := len(manifestRaw) + len(p1) + len(p2) + len(p3); total != aggregateCap+tc.overBy {
						t.Fatalf("aggregate raw len = %d, want %d", total, aggregateCap+tc.overBy)
					}
					// Precompress gzip fixtures outside FetchTrafficSnapshot; keep part 2 plain exact bytes.
					gzParts[1] = precompressGzip(p1)
					rawParts[2] = p2
					gzParts[3] = precompressGzip(p3)
				}

				var legacyHits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
						legacyHits.Add(1)
						http.NotFound(w, req)
						return
					}
					w.Header().Set(wirecodec.CapsHeader, splitCaps)
					w.Header().Set("Content-Type", "application/json")
					if rawID := req.URL.Query().Get("structurePart"); rawID != "" {
						id, _ := strconv.Atoi(rawID)
						w.Header().Set(wirecodec.SnapshotPartTokenHeader, testPartToken(id))
						if gz, ok := gzParts[id]; ok {
							w.Header().Set("Content-Encoding", "gzip")
							_, _ = w.Write(gz)
							return
						}
						raw := rawParts[id]
						w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
						_, _ = w.Write(raw)
						return
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(manifestRaw)))
					_, _ = w.Write(manifestRaw)
				}))
				defer srv.Close()

				r := newCappedRemote(t, srv)
				seedSplitRemoteForTest(r, wirecodec.CapTrafficSnapshot+","+wirecodec.CapTrafficSnapshotStructureParts, false, true)
				snap, err := r.FetchTrafficSnapshot(context.Background())
				if legacyHits.Load() != 0 {
					t.Fatalf("unexpected legacy fallback hits = %d", legacyHits.Load())
				}
				if tc.overBy == 0 {
					if err != nil || snap == nil || len(snap.Inbounds) != len(refs) {
						t.Fatalf("at-limit JSON failed: snap=%v err=%v", snap, err)
					}
				} else {
					if err == nil || snap != nil || SnapshotFetchFailure(err) != "size_limit" {
						t.Fatalf("over-limit JSON got snap=%v err=%v outcome=%q, want size_limit", snap, err, SnapshotFetchFailure(err))
					}
					if r.snapshotStructure != nil {
						t.Fatal("over-limit JSON must not install snapshot cache")
					}
				}
			})
		}

		// Exact single-RPC and aggregate (+1) Protobuf envelope boundaries.
		buildSizedProtoPart := func(t *testing.T, id int, targetLen int) []byte {
			t.Helper()
			padLen := max(targetLen-64, 0)
			for range 8 {
				ib := &model.Inbound{Id: id, Tag: fmt.Sprintf("pb-%d", id), Protocol: model.VLESS, Settings: strings.Repeat("p", padLen)}
				raw, err := proto.Marshal(&nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_Inbound{Inbound: InboundPartToProto(ib)}})
				if err != nil {
					t.Fatal(err)
				}
				if len(raw) == targetLen {
					return raw
				}
				padLen += targetLen - len(raw)
			}
			t.Fatalf("could not converge protobuf part size to %d", targetLen)
			return nil
		}

		for _, tc := range []struct {
			name      string
			singleCap bool
			overBy    int
		}{
			{name: "pb_single_over_by_0", singleCap: true, overBy: 0},
			{name: "pb_single_over_by_1", singleCap: true, overBy: 1},
			{name: "pb_aggregate_over_by_0", singleCap: false, overBy: 0},
			{name: "pb_aggregate_over_by_1", singleCap: false, overBy: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				refs := []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}}
				counters := []NodeInboundTraffic{{ID: 1}}
				if !tc.singleCap {
					refs = append(refs, NodeSnapshotInboundRef{ID: 2, Token: testPartToken(2)}, NodeSnapshotInboundRef{ID: 3, Token: testPartToken(3)})
					counters = append(counters, NodeInboundTraffic{ID: 2}, NodeInboundTraffic{ID: 3})
				}
				manifest := &NodeTrafficSnapshotV1{
					Version: 1, Revision: "rev-pb-cap", StructureRevision: testStructRev(10),
					Structure:      &NodeSnapshotStructure{InboundRefs: refs, Attachments: []NodeSnapshotAttachment{}},
					InboundTraffic: counters,
					Clients:        []NodeClientTraffic{},
				}
				manifestRaw, err := proto.Marshal(&nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(manifest)},
				})
				if err != nil {
					t.Fatal(err)
				}
				bodies := make(map[int][]byte, len(refs))
				if tc.singleCap {
					bodies[1] = buildSizedProtoPart(t, 1, responseCap+tc.overBy)
				} else {
					bodies[1] = buildSizedProtoPart(t, 1, responseCap)
					bodies[2] = buildSizedProtoPart(t, 2, responseCap/2)
					rem := aggregateCap - len(manifestRaw) - len(bodies[1]) - len(bodies[2]) + tc.overBy
					bodies[3] = buildSizedProtoPart(t, 3, rem)
				}

				var legacyHits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
						legacyHits.Add(1)
						http.NotFound(w, req)
						return
					}
					w.Header().Set(wirecodec.CapsHeader, splitCaps)
					w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
					if rawID := req.URL.Query().Get("structurePart"); rawID != "" {
						id, _ := strconv.Atoi(rawID)
						w.Header().Set(wirecodec.SnapshotPartTokenHeader, testPartToken(id))
						_, _ = w.Write(bodies[id])
						return
					}
					_, _ = w.Write(manifestRaw)
				}))
				defer srv.Close()

				r := newCappedRemote(t, srv)
				seedSplitRemoteForTest(r, splitCaps, true, true)
				snap, err := r.FetchTrafficSnapshot(context.Background())
				if legacyHits.Load() != 0 {
					t.Fatalf("unexpected legacy fallback hits = %d", legacyHits.Load())
				}
				if tc.overBy == 0 {
					if err != nil || snap == nil || len(snap.Inbounds) != len(refs) {
						t.Fatalf("at-limit protobuf failed: snap=%v err=%v", snap, err)
					}
				} else {
					if err == nil || snap != nil || SnapshotFetchFailure(err) != "size_limit" {
						t.Fatalf("over-limit protobuf got snap=%v err=%v outcome=%q, want size_limit", snap, err, SnapshotFetchFailure(err))
					}
					if r.snapshotStructure != nil {
						t.Fatal("over-limit protobuf must not install snapshot cache")
					}
				}
			})
		}

		// Single part with declared Content-Length = 64 MiB + 1 fast-fails without legacy fallback.
		t.Run("declared_content_length_over_cap", func(t *testing.T) {
			var legacyHits atomic.Int64
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
					legacyHits.Add(1)
					http.NotFound(w, req)
					return
				}
				w.Header().Set(wirecodec.CapsHeader, splitCaps)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(maxRemoteResponseBytes+1))
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
			r.recordCaps(http.Header{wirecodec.CapsHeader: []string{wirecodec.CapTrafficSnapshot}})
			_, err := r.FetchTrafficSnapshot(context.Background())
			if SnapshotFetchFailure(err) != "size_limit" || legacyHits.Load() != 0 {
				t.Fatalf("declared oversize got err=%v outcome=%q legacy=%d", err, SnapshotFetchFailure(err), legacyHits.Load())
			}
		})
	})

	t.Run("malformed manifests, bad parts, and no legacy fallback on part 404 or 409", func(t *testing.T) {
		validPart := &model.Inbound{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}
		validPartJSON, _ := json.Marshal(struct {
			Success bool           `json:"success"`
			Obj     *model.Inbound `json:"obj"`
		}{true, validPart})
		validManifest := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-1", StructureRevision: testStructRev(1),
			Structure: &NodeSnapshotStructure{
				InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		validManifestJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, validManifest})

		cases := []struct {
			name        string
			useParts    bool
			useProto    bool
			wantOutcome string
			handler     func(w http.ResponseWriter, req *http.Request)
		}{
			{
				name: "mixed inbounds and inboundRefs", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					body := []byte(`{"success":true,"obj":{"version":1,"revision":"r","structureRevision":"` + testStructRev(1) + `","structure":{"inbounds":[],"inboundRefs":[{"id":1,"token":"` + testPartToken(1) + `"}],"attachments":[]},"inboundTraffic":[{"id":1}],"clients":[]}}`)
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", body, nil)
				},
			},
			{
				name: "unsolicited inboundRefs on monolithic request", useParts: false, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "duplicate ref id", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					m := *validManifest
					m.Structure = &NodeSnapshotStructure{
						InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}, {ID: 1, Token: testPartToken(2)}},
						Attachments: []NodeSnapshotAttachment{},
					}
					b, _ := json.Marshal(struct {
						Success bool                   `json:"success"`
						Obj     *NodeTrafficSnapshotV1 `json:"obj"`
					}{true, &m})
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", b, nil)
				},
			},
			{
				name: "undeclared attachment inbound", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					m := *validManifest
					m.Structure = &NodeSnapshotStructure{
						InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
						Attachments: []NodeSnapshotAttachment{{InboundID: 99, Email: "a@x"}},
					}
					b, _ := json.Marshal(struct {
						Success bool                   `json:"success"`
						Obj     *NodeTrafficSnapshotV1 `json:"obj"`
					}{true, &m})
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", b, nil)
				},
			},
			{
				name: "part 409 stale_part", useParts: true, wantOutcome: "stale_part",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"code":"` + wirecodec.SnapshotPartStaleCode + `","msg":"stale"}`))
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "part 404 never triggers legacy fallback", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						http.NotFound(w, req)
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "part wrong token header", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(99), validPartJSON, nil)
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "part wrong inbound id", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						wrong := *validPart
						wrong.Id = 99
						b, _ := json.Marshal(struct {
							Success bool           `json:"success"`
							Obj     *model.Inbound `json:"obj"`
						}{true, &wrong})
						writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), b, nil)
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "part with unexpected clientStats JSON", useParts: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						b := []byte(`{"success":true,"obj":{"id":1,"tag":"in-1","clientStats":[{"id":1,"email":"a@x"}]}}`)
						writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), b, nil)
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
			{
				name: "part with unexpected clientStats Protobuf", useParts: true, useProto: true, wantOutcome: "protocol",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						writeTestSnapshotEnvelope(t, w, req, true, false, splitCaps, testPartToken(1), nil, &nodepb.Envelope{
							Success: true,
							Obj: &nodepb.Envelope_Inbound{Inbound: &nodepb.Inbound{
								Id: 1, Tag: "in-1", ClientStatsPresent: true, ClientStats: []*nodepb.ClientTraffic{{Id: 1, Email: "a@x"}},
							}},
						})
						return
					}
					writeTestSnapshotEnvelope(t, w, req, true, false, splitCaps, "", nil, &nodepb.Envelope{
						Success: true, Obj: &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(validManifest)},
					})
				},
			},
			{
				name: "part drops split capability mid-assembly", useParts: true, wantOutcome: "capability",
				handler: func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Query().Get("structurePart") != "" {
						writeTestSnapshotEnvelope(t, w, req, false, false, wirecodec.CapTrafficSnapshot, testPartToken(1), validPartJSON, nil)
						return
					}
					writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", validManifestJSON, nil)
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var legacyHits atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
						legacyHits.Add(1)
						http.NotFound(w, req)
						return
					}
					tc.handler(w, req)
				}))
				defer srv.Close()

				r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
				seedSplitRemoteForTest(r, splitCaps, tc.useProto, tc.useParts)
				snap, err := r.FetchTrafficSnapshot(context.Background())
				if snap != nil || err == nil {
					t.Fatalf("expected error, got snap=%v err=%v", snap, err)
				}
				if got := SnapshotFetchFailure(err); got != tc.wantOutcome {
					t.Fatalf("outcome = %q (%v), want %q", got, err, tc.wantOutcome)
				}
				if legacyHits.Load() != 0 {
					t.Fatalf("unexpected legacy fallback hits = %d", legacyHits.Load())
				}
				if tc.wantOutcome == "stale_part" && !r.snapshotSizeCooldown.nextRetry.IsZero() {
					t.Fatal("stale_part must not arm size cooldown")
				}
			})
		}
	})
}

// Verify 512-tick deterministic size cooldown, one-shot discovery switch, capability upgrade
// recovery, ObservedAt manifest timestamp, and nonblocking split admission slot (#7646).
func TestRemoteSnapshotSizeCooldownDiscoveryAndAdmissionSlot(t *testing.T) {
	splitCaps := wirecodec.CapTrafficSnapshot + "," + wirecodec.CapTrafficSnapshotStructureParts

	t.Run("512 ticks on permanently oversized old peer stay bounded with zero legacy fallback", func(t *testing.T) {
		var snapshotHits, legacyHits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
				legacyHits.Add(1)
				http.NotFound(w, req)
				return
			}
			snapshotHits.Add(1)
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapTrafficSnapshot)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(maxRemoteResponseBytes+1))
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
		r.recordCaps(http.Header{wirecodec.CapsHeader: []string{wirecodec.CapTrafficSnapshot}})
		r.snapshotNow = func() time.Time { return now }
		r.snapshotCooldownJitter = func(time.Duration) time.Duration { return 0 }

		var sizeErrors, cooldownSkips int
		for range 512 {
			_, err := r.FetchTrafficSnapshot(context.Background())
			switch SnapshotFetchFailure(err) {
			case "size_limit":
				sizeErrors++
			case "cooldown":
				cooldownSkips++
			default:
				t.Fatalf("unexpected outcome %q (%v)", SnapshotFetchFailure(err), err)
			}
			now = now.Add(5 * time.Second)
		}
		// 15s + 30s + 60s*N over 512*5s = 2560s -> ~44 scheduled attempts, never 512.
		if snapshotHits.Load() < 40 || snapshotHits.Load() > 48 {
			t.Fatalf("512 ticks made %d snapshot hits, want bounded 40..48", snapshotHits.Load())
		}
		if sizeErrors != int(snapshotHits.Load()) || cooldownSkips != 512-sizeErrors {
			t.Fatalf("sizeErrors=%d cooldownSkips=%d hits=%d", sizeErrors, cooldownSkips, snapshotHits.Load())
		}
		if legacyHits.Load() != 0 || r.snapshotBudgetSteps.Load() != 0 {
			t.Fatalf("legacyHits=%d budgetSteps=%d, want 0/0", legacyHits.Load(), r.snapshotBudgetSteps.Load())
		}

		// Capability upgrade clears cooldown immediately via capability epoch increment.
		r.recordCaps(http.Header{wirecodec.CapsHeader: []string{splitCaps}})
		if r.snapshotEpochs == r.snapshotSeenEpochs {
			t.Fatal("adding split capability must bump capability epoch")
		}
	})

	t.Run("512 ticks on split-terminal oversize stay bounded and recover once payload shrinks", func(t *testing.T) {
		var (
			partOversize atomic.Bool
			snapshotHits atomic.Int64
			legacyHits   atomic.Int64
		)
		partOversize.Store(true)
		manifest := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-term", StructureRevision: testStructRev(13),
			Structure: &NodeSnapshotStructure{
				InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		manifestJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, manifest})
		smallPartJSON, _ := json.Marshal(struct {
			Success bool           `json:"success"`
			Obj     *model.Inbound `json:"obj"`
		}{true, &model.Inbound{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/panel/api/inbounds/trafficSnapshot" {
				legacyHits.Add(1)
				http.NotFound(w, req)
				return
			}
			snapshotHits.Add(1)
			if req.URL.Query().Get("structurePart") != "" {
				if partOversize.Load() {
					w.Header().Set(wirecodec.CapsHeader, splitCaps)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Content-Length", strconv.Itoa(maxRemoteResponseBytes+1))
					w.WriteHeader(http.StatusOK)
					return
				}
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), smallPartJSON, nil)
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srv.Close()

		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
		seedSplitRemoteForTest(r, splitCaps, false, true)
		r.snapshotNow = func() time.Time { return now }
		r.snapshotCooldownJitter = func(time.Duration) time.Duration { return 0 }

		var sizeErrors, cooldownSkips int
		for range 512 {
			_, err := r.FetchTrafficSnapshot(context.Background())
			switch SnapshotFetchFailure(err) {
			case "size_limit":
				sizeErrors++
			case "cooldown":
				cooldownSkips++
			default:
				t.Fatalf("unexpected outcome %q (%v)", SnapshotFetchFailure(err), err)
			}
			now = now.Add(5 * time.Second)
		}
		if legacyHits.Load() != 0 {
			t.Fatalf("unexpected legacy fallback hits = %d", legacyHits.Load())
		}
		if sizeErrors < 40 || sizeErrors > 55 || cooldownSkips < 450 {
			t.Fatalf("split-terminal 512 ticks: sizeErrors=%d cooldownSkips=%d", sizeErrors, cooldownSkips)
		}
		// Once the oversized part shrinks and cooldown expires, split recovery succeeds immediately.
		partOversize.Store(false)
		now = now.Add(snapshotCooldownMax + time.Second)
		snap, err := r.FetchTrafficSnapshot(context.Background())
		if err != nil || snap == nil || len(snap.Inbounds) != 1 || !r.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("recovery after shrinking payload failed: snap=%v err=%v nextRetry=%v", snap, err, r.snapshotSizeCooldown.nextRetry)
		}
	})

	t.Run("discovery switches once, keeps split on changed revision, preserves manifest ObservedAt", func(t *testing.T) {
		var (
			mu         sync.Mutex
			now        = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			srev       = testStructRev(1)
			rev        = "rev-1"
			monoHits   int
			splitHits  int
			partHits   int
			warmHits   int
			part1Delay time.Duration
		)
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}
		readNow := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			q := req.URL.Query()
			if rawID := q.Get("structurePart"); rawID != "" {
				mu.Lock()
				partHits++
				delay := part1Delay
				mu.Unlock()
				if delay > 0 {
					advance(delay)
				}
				ib := &model.Inbound{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}
				b, _ := json.Marshal(struct {
					Success bool           `json:"success"`
					Obj     *model.Inbound `json:"obj"`
				}{true, ib})
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, q.Get("partToken"), b, nil)
				return
			}
			mu.Lock()
			curSrev, curRev := srev, rev
			mode := q.Get("structureMode")
			if mode == "" {
				monoHits++
				mu.Unlock()
				w.Header().Set(wirecodec.CapsHeader, splitCaps)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", strconv.Itoa(maxRemoteResponseBytes+1))
				w.WriteHeader(http.StatusOK)
				return
			}
			splitHits++
			mu.Unlock()
			if q.Get("structureRevision") == curSrev {
				mu.Lock()
				warmHits++
				mu.Unlock()
				resp := &NodeTrafficSnapshotV1{
					Version: 1, Revision: curRev, StructureRevision: curSrev,
					InboundTraffic: []NodeInboundTraffic{{ID: 1, Up: 100}},
					Clients:        []NodeClientTraffic{},
				}
				b, _ := json.Marshal(struct {
					Success bool                   `json:"success"`
					Obj     *NodeTrafficSnapshotV1 `json:"obj"`
				}{true, resp})
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", b, nil)
				return
			}
			resp := &NodeTrafficSnapshotV1{
				Version: 1, Revision: curRev, StructureRevision: curSrev,
				Structure: &NodeSnapshotStructure{
					InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
					Attachments: []NodeSnapshotAttachment{},
				},
				InboundTraffic: []NodeInboundTraffic{{ID: 1, Up: 50}},
				Clients:        []NodeClientTraffic{},
			}
			b, _ := json.Marshal(struct {
				Success bool                   `json:"success"`
				Obj     *NodeTrafficSnapshotV1 `json:"obj"`
			}{true, resp})
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", b, nil)
		}))
		defer srv.Close()

		r := NewRemote(nodeForPlainServer(t, srv, "verify", "token"), nil)
		r.recordCaps(http.Header{wirecodec.CapsHeader: []string{splitCaps}})
		r.snapshotNow = readNow
		r.snapshotCooldownJitter = func(time.Duration) time.Duration { return 0 }

		// Poll 1: monolithic discovery hits size_limit and switches mode without arming cooldown.
		if _, err := r.FetchTrafficSnapshot(context.Background()); SnapshotFetchFailure(err) != "size_limit" {
			t.Fatalf("discovery err = %v, want size_limit", err)
		}
		if r.SnapshotFetchBudget(4*time.Second) != maxSnapshotFetchTimeout {
			t.Fatal("discovery switch must reset learned budget so first split gets full 30s window")
		}

		// Poll 2: split cold succeeds immediately on next poll; ObservedAt stays at manifest receive time.
		manifestTime := readNow()
		mu.Lock()
		part1Delay = 7 * time.Second
		mu.Unlock()
		ctx, diag := snapshotdiag.New(context.Background())
		snap, err := r.FetchTrafficSnapshot(ctx)
		if err != nil || snap == nil || len(snap.Inbounds) != 1 {
			t.Fatalf("split cold failed: snap=%v err=%v", snap, err)
		}
		if !snap.ObservedAt.Equal(manifestTime) {
			t.Fatalf("snap.ObservedAt = %v, want manifest time %v (not post-part %v)", snap.ObservedAt, manifestTime, readNow())
		}
		if diag.Parts != 1 || diag.PartOrdinal != 1 || diag.Response != "parts" {
			t.Fatalf("diag = %+v, want parts=1 ordinal=1 response=parts", diag)
		}

		// Poll 3: warm counters-only makes zero part RPCs.
		mu.Lock()
		part1Delay = 0
		mu.Unlock()
		if _, err := r.FetchTrafficSnapshot(context.Background()); err != nil {
			t.Fatalf("warm poll: %v", err)
		}
		if partHits != 1 || warmHits != 1 {
			t.Fatalf("after warm poll: partHits=%d warmHits=%d, want 1/1", partHits, warmHits)
		}

		// Poll 4: structure revision changes -> uses split directly with zero monolithic retries.
		mu.Lock()
		srev = testStructRev(2)
		rev = "rev-2"
		mu.Unlock()
		if _, err := r.FetchTrafficSnapshot(context.Background()); err != nil {
			t.Fatalf("changed structure split poll: %v", err)
		}
		if monoHits != 1 || partHits != 2 {
			t.Fatalf("after structure change: monoHits=%d partHits=%d, want 1/2", monoHits, partHits)
		}
	})

	t.Run("nonblocking split admission slot holds through final cache install and releases on cancel", func(t *testing.T) {
		partEntered := make(chan struct{})
		releasePart := make(chan struct{})
		manifest := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-slot", StructureRevision: testStructRev(11),
			Structure: &NodeSnapshotStructure{
				InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		manifestJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, manifest})
		partJSON, _ := json.Marshal(struct {
			Success bool           `json:"success"`
			Obj     *model.Inbound `json:"obj"`
		}{true, &model.Inbound{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}})
		smallV1 := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-small", StructureRevision: testStructRev(12),
			Structure: &NodeSnapshotStructure{
				Inbounds:    []*model.Inbound{{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		smallJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, smallV1})

		var partEnterOnce sync.Once
		srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("structurePart") != "" {
				partEnterOnce.Do(func() { close(partEntered) })
				select {
				case <-releasePart:
				case <-req.Context().Done():
					return
				}
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), partJSON, nil)
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srvSlow.Close()

		var peerBPartReqs atomic.Int64
		srvPeerB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("structurePart") != "" {
				peerBPartReqs.Add(1)
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), partJSON, nil)
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srvPeerB.Close()

		srvHealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", smallJSON, nil)
		}))
		defer srvHealthy.Close()

		// Part A: hold slot deterministically through final mu.Lock cache publication after HTTP completes.
		rSlow := NewRemote(nodeForPlainServer(t, srvSlow, "verify", "token"), nil)
		seedSplitRemoteForTest(rSlow, splitCaps, false, true)
		rB := NewRemote(nodeForPlainServer(t, srvPeerB, "verify", "token"), nil)
		seedSplitRemoteForTest(rB, splitCaps, false, true)
		rHealthy := NewRemote(nodeForPlainServer(t, srvHealthy, "verify", "token"), nil)
		seedSplitRemoteForTest(rHealthy, splitCaps, false, false)

		slowCtx, slowCancel := context.WithCancel(context.Background())
		defer slowCancel()
		slowDone := make(chan error, 1)
		go func() {
			_, err := rSlow.FetchTrafficSnapshot(slowCtx)
			slowDone <- err
		}()
		select {
		case <-partEntered:
		case err := <-slowDone:
			t.Fatalf("rSlow returned before entering part handler: %v", err)
		}

		// Pin rSlow.mu with a read lock, release HTTP, and wait until final mu.Lock blocks on publication.
		rSlow.mu.RLock()
		readLocked := true
		t.Cleanup(func() {
			if readLocked {
				rSlow.mu.RUnlock()
			}
		})
		close(releasePart)
		waitDeadline := time.Now().Add(5 * time.Second)
		for rSlow.mu.TryRLock() {
			rSlow.mu.RUnlock()
			if time.Now().After(waitDeadline) {
				t.Fatal("timed out waiting for rSlow to reach final publication mu.Lock")
			}
			goruntime.Gosched()
		}

		// While rSlow is blocked in final cache publication (after part HTTP returned), Peer B is still busy.
		if _, err := rB.FetchTrafficSnapshot(context.Background()); !errors.Is(err, ErrSnapshotSplitBusy) || SnapshotFetchFailure(err) != "busy" {
			t.Fatalf("second split peer during final install got err=%v outcome=%q, want busy", err, SnapshotFetchFailure(err))
		}
		if peerBPartReqs.Load() != 0 {
			t.Fatalf("busy peer B issued %d part RPCs, want 0", peerBPartReqs.Load())
		}
		if snap, err := rHealthy.FetchTrafficSnapshot(context.Background()); err != nil || snap == nil {
			t.Fatalf("healthy ordinary V1 peer blocked during split publication: snap=%v err=%v", snap, err)
		}

		// Releasing RLock lets rSlow publish its cache and frees the slot for Peer B.
		readLocked = false
		rSlow.mu.RUnlock()
		if err := <-slowDone; err != nil {
			t.Fatalf("rSlow failed after RUnlock: %v", err)
		}
		if rSlow.snapshotStructure == nil {
			t.Fatal("rSlow did not install snapshot cache")
		}
		if snap, err := rB.FetchTrafficSnapshot(context.Background()); err != nil || snap == nil || len(snap.Inbounds) != 1 {
			t.Fatalf("peer B after slot release failed: snap=%v err=%v", snap, err)
		}

		// Part B: cancellation during part transfer also releases the admission slot cleanly.
		partEntered2 := make(chan struct{})
		srvCancel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("structurePart") != "" {
				close(partEntered2)
				<-req.Context().Done()
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srvCancel.Close()
		rCancel := NewRemote(nodeForPlainServer(t, srvCancel, "verify", "token"), nil)
		seedSplitRemoteForTest(rCancel, splitCaps, false, true)
		cancelCtx, cancelFn := context.WithCancel(context.Background())
		cancelDone := make(chan error, 1)
		go func() {
			_, err := rCancel.FetchTrafficSnapshot(cancelCtx)
			cancelDone <- err
		}()
		select {
		case <-partEntered2:
		case err := <-cancelDone:
			t.Fatalf("rCancel exited before part handler: %v", err)
		}
		rB2 := NewRemote(nodeForPlainServer(t, srvPeerB, "verify", "token"), nil)
		seedSplitRemoteForTest(rB2, splitCaps, false, true)
		if _, err := rB2.FetchTrafficSnapshot(context.Background()); !errors.Is(err, ErrSnapshotSplitBusy) {
			t.Fatalf("peer B2 while rCancel held slot = %v, want busy", err)
		}
		cancelFn()
		if err := <-cancelDone; SnapshotFetchFailure(err) != "canceled" {
			t.Fatalf("rCancel err = %v, want canceled", err)
		}
		if snap, err := rB2.FetchTrafficSnapshot(context.Background()); err != nil || snap == nil || len(snap.Inbounds) != 1 {
			t.Fatalf("peer B2 after cancel release = snap=%v err=%v", snap, err)
		}
		if !rCancel.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("canceled split must not arm cooldown: nextRetry=%v", rCancel.snapshotSizeCooldown.nextRetry)
		}
	})

	t.Run("admitted split deadline arms bounded cooldown so waiting peer acquires slot while warm/non-admitted timeouts stay unthrottled", func(t *testing.T) {
		manifest := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-dl", StructureRevision: testStructRev(15),
			Structure: &NodeSnapshotStructure{
				InboundRefs: []NodeSnapshotInboundRef{{ID: 1, Token: testPartToken(1)}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		manifestJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, manifest})
		partJSON, _ := json.Marshal(struct {
			Success bool           `json:"success"`
			Obj     *model.Inbound `json:"obj"`
		}{true, &model.Inbound{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}})
		smallV1 := &NodeTrafficSnapshotV1{
			Version: 1, Revision: "rev-v1-small", StructureRevision: testStructRev(16),
			Structure: &NodeSnapshotStructure{
				Inbounds:    []*model.Inbound{{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`}},
				Attachments: []NodeSnapshotAttachment{},
			},
			InboundTraffic: []NodeInboundTraffic{{ID: 1}},
			Clients:        []NodeClientTraffic{},
		}
		smallJSON, _ := json.Marshal(struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}{true, smallV1})

		var (
			blockPartA     atomic.Bool
			blockManifestA atomic.Bool
			partAEntered   = make(chan struct{}, 4)
			peerAReqs      atomic.Int64
			peerBPartReqs  atomic.Int64
		)
		blockPartA.Store(true)
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			peerAReqs.Add(1)
			if req.URL.Query().Get("structurePart") != "" {
				select {
				case partAEntered <- struct{}{}:
				default:
				}
				if blockPartA.Load() {
					<-req.Context().Done()
					return
				}
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), partJSON, nil)
				return
			}
			if blockManifestA.Load() {
				<-req.Context().Done()
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srvA.Close()

		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Query().Get("structurePart") != "" {
				peerBPartReqs.Add(1)
				writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, testPartToken(1), partJSON, nil)
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", manifestJSON, nil)
		}))
		defer srvB.Close()

		var blockV1 atomic.Bool
		srvWarm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if blockV1.Load() {
				<-req.Context().Done()
				return
			}
			writeTestSnapshotEnvelope(t, w, req, false, false, splitCaps, "", smallJSON, nil)
		}))
		defer srvWarm.Close()

		now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		rA := NewRemote(nodeForPlainServer(t, srvA, "verify", "token"), nil)
		seedSplitRemoteForTest(rA, splitCaps, false, true)
		rA.snapshotNow = func() time.Time { return now }
		rA.snapshotCooldownJitter = func(time.Duration) time.Duration { return 0 }

		rB := NewRemote(nodeForPlainServer(t, srvB, "verify", "token"), nil)
		seedSplitRemoteForTest(rB, splitCaps, false, true)
		rB.snapshotNow = func() time.Time { return now }
		rB.snapshotCooldownJitter = func(time.Duration) time.Duration { return 0 }

		rWarm := NewRemote(nodeForPlainServer(t, srvWarm, "verify", "token"), nil)
		seedSplitRemoteForTest(rWarm, splitCaps, false, false)
		rWarm.snapshotNow = func() time.Time { return now }

		// Pre-admission manifest timeout must NOT arm cooldown.
		blockManifestA.Store(true)
		preCtx, preCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, preErr := rA.FetchTrafficSnapshot(preCtx)
		preCancel()
		blockManifestA.Store(false)
		if SnapshotFetchFailure(preErr) != "deadline" || !rA.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("pre-admission manifest timeout err=%v nextRetry=%v, want deadline with no cooldown", preErr, rA.snapshotSizeCooldown.nextRetry)
		}

		// Ordinary V1 timeout must NOT arm cooldown.
		blockV1.Store(true)
		v1Ctx, v1Cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, v1Err := rWarm.FetchTrafficSnapshot(v1Ctx)
		v1Cancel()
		blockV1.Store(false)
		if SnapshotFetchFailure(v1Err) != "deadline" || !rWarm.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("ordinary V1 timeout err=%v nextRetry=%v, want deadline with no cooldown", v1Err, rWarm.snapshotSizeCooldown.nextRetry)
		}

		// Peer A holds slot until bounded deadline; Peer B gets busy (no cooldown) and Peer C (V1) succeeds.
		aCtx, aCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer aCancel()
		aDiagCtx, aDiag := snapshotdiag.New(aCtx)
		aDone := make(chan error, 1)
		go func() {
			_, err := rA.FetchTrafficSnapshot(aDiagCtx)
			aDone <- err
		}()
		select {
		case <-partAEntered:
		case err := <-aDone:
			t.Fatalf("rA exited before entering part handler: %v", err)
		}
		if _, err := rB.FetchTrafficSnapshot(context.Background()); !errors.Is(err, ErrSnapshotSplitBusy) || !rB.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("peer B while A held slot: err=%v nextRetry=%v, want busy with no cooldown", err, rB.snapshotSizeCooldown.nextRetry)
		}
		if snap, err := rWarm.FetchTrafficSnapshot(context.Background()); err != nil || snap == nil {
			t.Fatalf("ordinary peer C blocked during A split deadline: snap=%v err=%v", snap, err)
		}
		if err := <-aDone; SnapshotFetchFailure(err) != "deadline" {
			t.Fatalf("admitted split A err = %v (outcome=%q), want deadline", err, SnapshotFetchFailure(err))
		}
		if rA.snapshotSizeCooldown.nextRetry.IsZero() || aDiag.NextRetry.IsZero() || rA.snapshotBudgetSteps.Load() == 0 {
			t.Fatalf("admitted split deadline did not arm cooldown & adaptive budget: nextRetry=%v diag=%v steps=%d",
				rA.snapshotSizeCooldown.nextRetry, aDiag.NextRetry, rA.snapshotBudgetSteps.Load())
		}

		// Next tick: Peer A is cooling down (zero HTTP requests) while Peer B completes cleanly.
		reqsBeforeCooldown := peerAReqs.Load()
		now = now.Add(5 * time.Second)
		if _, err := rA.FetchTrafficSnapshot(context.Background()); SnapshotFetchFailure(err) != "cooldown" || peerAReqs.Load() != reqsBeforeCooldown {
			t.Fatalf("peer A during deadline cooldown: err=%v reqs=%d/%d", err, peerAReqs.Load(), reqsBeforeCooldown)
		}
		if snapB, err := rB.FetchTrafficSnapshot(context.Background()); err != nil || snapB == nil || len(snapB.Inbounds) != 1 || peerBPartReqs.Load() != 1 {
			t.Fatalf("peer B while A cooled down: snap=%v err=%v partReqs=%d", snapB, err, peerBPartReqs.Load())
		}

		// Repeated admitted deadline backs off 15s -> 30s; recovery clears cooldown completely.
		now = now.Add(snapshotCooldownBase)
		aCtx2, aCancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
		_, err2 := rA.FetchTrafficSnapshot(aCtx2)
		aCancel2()
		if SnapshotFetchFailure(err2) != "deadline" || rA.snapshotSizeCooldown.nextRetry.Sub(now) != 2*snapshotCooldownBase {
			t.Fatalf("second admitted deadline err=%v backoff=%v, want deadline with %v", err2, rA.snapshotSizeCooldown.nextRetry.Sub(now), 2*snapshotCooldownBase)
		}
		blockPartA.Store(false)
		now = now.Add(2*snapshotCooldownBase + time.Second)
		if snapA, err := rA.FetchTrafficSnapshot(context.Background()); err != nil || snapA == nil || !rA.snapshotSizeCooldown.nextRetry.IsZero() {
			t.Fatalf("peer A recovery after deadline cooldown: snap=%v err=%v nextRetry=%v", snapA, err, rA.snapshotSizeCooldown.nextRetry)
		}
	})
}

// Verify shared inbound row decoder preserves V1 null/discard semantics and strict part checks (#7646).
func TestDecodeSnapshotInboundRowParityAndBounds(t *testing.T) {
	// V1 preserves null rows, object/string/null config values, and bounds legacy clientStats.
	v1Raw := json.RawMessage(`[null,{"id":1,"tag":"t1","settings":{"clients":[],"extra":1},"streamSettings":"{\"network\":\"tcp\"}","sniffing":null,"clientStats":[{"email":"a@x"}]}]`)
	inbounds, err := decodeSnapshotInbounds(v1Raw)
	if err != nil || len(inbounds) != 2 || inbounds[0] != nil || inbounds[1] == nil {
		t.Fatalf("decodeSnapshotInbounds = %+v (%v)", inbounds, err)
	}
	if inbounds[1].Settings != `{"clients":[],"extra":1}` || inbounds[1].StreamSettings != `{"network":"tcp"}` || inbounds[1].Sniffing != "" {
		t.Fatalf("config preservation mismatch: %+v", inbounds[1])
	}

	// Part decoder rejects null/non-object and nonempty clientStats, accepts empty clientStats and preserves unknown fields.
	for _, bad := range []string{`null`, `[]`, `{"id":1,"clientStats":[{"email":"a@x"}]}`} {
		if _, err := decodeSnapshotInboundPart(json.RawMessage(bad)); err == nil {
			t.Fatalf("expected decodeSnapshotInboundPart(%s) to fail", bad)
		}
	}
	part, err := decodeSnapshotInboundPart(json.RawMessage(`{"id":2,"tag":"t2","settings":{"clients":[],"opaque":"v"},"streamSettings":null,"clientStats":[]}`))
	if err != nil || part.Id != 2 || part.Settings != `{"clients":[],"opaque":"v"}` || part.ClientStats != nil {
		t.Fatalf("decodeSnapshotInboundPart valid = %+v (%v)", part, err)
	}
}
