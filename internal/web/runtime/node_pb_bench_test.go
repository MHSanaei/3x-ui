package runtime

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func buildBenchSnapshot(inbounds, uniqueClients, membershipsPerClient int, withStructure bool) *NodeTrafficSnapshotV1 {
	snap := &NodeTrafficSnapshotV1{
		Version:           1,
		Revision:          "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2",
		StructureRevision: "f6e5d4c3b2a1f6e5d4c3b2a1f6e5d4c3b2a1f6e5d4c3b2a1f6e5d4c3b2a1f6e5",
		InboundTraffic:    make([]NodeInboundTraffic, inbounds),
		Clients:           make([]NodeClientTraffic, uniqueClients),
		OnlineTree:        map[string][]string{"node-guid-bench": make([]string, 0, uniqueClients/10+1)},
		ActiveInboundTree: map[string][]string{"node-guid-bench": make([]string, 0, inbounds)},
	}
	for i := range inbounds {
		snap.InboundTraffic[i] = NodeInboundTraffic{
			ID:   i + 1,
			Up:   int64(i+1) * 1024 * 1024 * 128,
			Down: int64(i+1) * 1024 * 1024 * 512,
		}
		snap.ActiveInboundTree["node-guid-bench"] = append(snap.ActiveInboundTree["node-guid-bench"], fmt.Sprintf("in-%02d", i+1))
	}
	for i := range uniqueClients {
		email := fmt.Sprintf("user-%06d@example.test", i)
		snap.Clients[i] = NodeClientTraffic{
			ID:           i + 1,
			InboundID:    (i % inbounds) + 1,
			Email:        email,
			Enable:       i%17 != 0,
			Up:           int64(i+1) * 4096,
			Down:         int64(i+1) * 16384,
			Total:        50 * 1024 * 1024 * 1024,
			ExpiryTime:   1893456000000,
			Reset:        30,
			ResetDay:     1,
			ResetWeekday: 0,
			ResetMax:     12,
			ResetCount:   i % 5,
			LastOnline:   1700000000000 + int64(i)*1000,
		}
		if i%10 == 0 {
			snap.OnlineTree["node-guid-bench"] = append(snap.OnlineTree["node-guid-bench"], email)
		}
	}
	if withStructure {
		st := &NodeSnapshotStructure{
			Inbounds:    make([]*model.Inbound, inbounds),
			Attachments: make([]NodeSnapshotAttachment, 0, uniqueClients*membershipsPerClient),
		}
		for i := range inbounds {
			st.Inbounds[i] = &model.Inbound{
				Id:             i + 1,
				Tag:            fmt.Sprintf("in-%02d", i+1),
				Remark:         fmt.Sprintf("Edge VLESS %02d", i+1),
				Enable:         true,
				Port:           10000 + i,
				Protocol:       model.VLESS,
				Listen:         "0.0.0.0",
				Settings:       `{"clients":[],"decryption":"none"}`,
				StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"dest":"example.com:443"}}`,
				Sniffing:       `{"enabled":true,"destOverride":["http","tls"]}`,
				OriginNodeGuid: "node-guid-bench",
			}
		}
		for i := range uniqueClients {
			email := snap.Clients[i].Email
			for m := range membershipsPerClient {
				st.Attachments = append(st.Attachments, NodeSnapshotAttachment{
					InboundID: ((i + m) % inbounds) + 1,
					Email:     email,
				})
			}
		}
		snap.Structure = st
	}
	return snap
}

func gzipDefaultBytes(t testing.TB, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func BenchmarkNodeWireSnapshot(b *testing.B) {
	fixtures := []struct {
		name                 string
		inbounds             int
		uniqueClients        int
		membershipsPerClient int
		withStructure        bool
	}{
		{"small_50_counters", 1, 50, 1, false},
		{"small_50_full", 1, 50, 1, true},
		{"shared_48k_full", 8, 6000, 8, true},
		{"unique_50k_counters", 8, 50000, 1, false},
		{"unique_50k_full", 8, 50000, 1, true},
	}

	for _, fx := range fixtures {
		snap := buildBenchSnapshot(fx.inbounds, fx.uniqueClients, fx.membershipsPerClient, fx.withStructure)

		type jsonEnv struct {
			Success bool                   `json:"success"`
			Obj     *NodeTrafficSnapshotV1 `json:"obj"`
		}
		rawJSON, err := json.Marshal(jsonEnv{Success: true, Obj: snap})
		if err != nil {
			b.Fatal(err)
		}
		gzJSON := gzipDefaultBytes(b, rawJSON)

		rawPB, err := proto.Marshal(&nodepb.Envelope{
			Success: true,
			Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(snap)},
		})
		if err != nil {
			b.Fatal(err)
		}
		gzPB := gzipDefaultBytes(b, rawPB)

		b.Run(fx.name+"/json_encode", func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(rawJSON)), "raw_bytes/op")
			b.ReportMetric(float64(len(gzJSON)), "gzip_bytes/op")
			for range b.N {
				out, err := json.Marshal(jsonEnv{Success: true, Obj: snap})
				if err != nil || len(out) == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(fx.name+"/proto_encode", func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(rawPB)), "raw_bytes/op")
			b.ReportMetric(float64(len(gzPB)), "gzip_bytes/op")
			for range b.N {
				out, err := proto.Marshal(&nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(snap)},
				})
				if err != nil || len(out) == 0 {
					b.Fatal(err)
				}
			}
		})
		b.Run(fx.name+"/json_encode_gzip", func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(rawJSON)), "raw_bytes/op")
			b.ReportMetric(float64(len(gzJSON)), "gzip_bytes/op")
			for range b.N {
				raw, err := json.Marshal(jsonEnv{Success: true, Obj: snap})
				if err != nil {
					b.Fatal(err)
				}
				_ = gzipDefaultBytes(b, raw)
			}
		})
		b.Run(fx.name+"/proto_encode_gzip", func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(rawPB)), "raw_bytes/op")
			b.ReportMetric(float64(len(gzPB)), "gzip_bytes/op")
			for range b.N {
				raw, err := proto.Marshal(&nodepb.Envelope{
					Success: true,
					Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(snap)},
				})
				if err != nil {
					b.Fatal(err)
				}
				_ = gzipDefaultBytes(b, raw)
			}
		})
		b.Run(fx.name+"/json_decode", func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				var env envelope
				if err := json.Unmarshal(rawJSON, &env); err != nil {
					b.Fatal(err)
				}
				if _, err := decodeNodeTrafficSnapshot(env.Obj); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fx.name+"/proto_decode", func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				pbEnv, err := nodepb.UnmarshalEnvelopeBounded(rawPB, nodepb.DefaultEnvelopeLimits)
				if err != nil {
					b.Fatal(err)
				}
				got := TrafficSnapshotFromProto(pbEnv.GetTrafficSnapshot())
				if len(got.Clients) != len(snap.Clients) {
					b.Fatalf("decoded %d clients", len(got.Clients))
				}
			}
		})
	}
}

func BenchmarkNodeWirePushGlobalTraffics(b *testing.B) {
	for _, count := range []int{50, 48000} {
		traffics := make([]*xray.ClientTraffic, count)
		for i := range count {
			traffics[i] = &xray.ClientTraffic{
				Id:           i + 1,
				InboundId:    (i % 8) + 1,
				Enable:       true,
				Email:        fmt.Sprintf("user-%06d@example.test", i),
				UUID:         fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
				SubId:        fmt.Sprintf("sub-%06d", i),
				Up:           int64(i+1) * 4096,
				Down:         int64(i+1) * 16384,
				Total:        50 * 1024 * 1024 * 1024,
				ExpiryTime:   1893456000000,
				Reset:        30,
				LastOnline:   1700000000000,
				LastSubFetch: 1700000001000,
			}
		}
		jsonBody, err := json.Marshal(map[string]any{"masterGuid": "master-guid-1", "traffics": traffics})
		if err != nil {
			b.Fatal(err)
		}
		zstdJSON := wirecodec.Compress(jsonBody)

		pbItems := make([]*nodepb.ClientTraffic, len(traffics))
		for i, ct := range traffics {
			pbItems[i] = ClientTrafficToProto(*ct)
		}
		pbBody, err := proto.Marshal(&nodepb.PushClientTrafficsRequest{MasterGuid: "master-guid-1", Traffics: pbItems})
		if err != nil {
			b.Fatal(err)
		}
		zstdPB := wirecodec.Compress(pbBody)

		b.Run(fmt.Sprintf("n=%d/json_zstd_roundtrip", count), func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(jsonBody)), "raw_bytes/op")
			b.ReportMetric(float64(len(zstdJSON)), "zstd_bytes/op")
			for range b.N {
				raw, err := json.Marshal(map[string]any{"masterGuid": "master-guid-1", "traffics": traffics})
				if err != nil {
					b.Fatal(err)
				}
				comp := wirecodec.Compress(raw)
				dec, err := wirecodec.Decompress(comp, wirecodec.MaxDecodedConfigBytes*2)
				if err != nil {
					b.Fatal(err)
				}
				var dst struct {
					MasterGuid string                `json:"masterGuid"`
					Traffics   []*xray.ClientTraffic `json:"traffics"`
				}
				if err := json.Unmarshal(dec, &dst); err != nil || len(dst.Traffics) != count {
					b.Fatalf("decode failed: %v len=%d", err, len(dst.Traffics))
				}
			}
		})
		b.Run(fmt.Sprintf("n=%d/proto_zstd_roundtrip", count), func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(pbBody)), "raw_bytes/op")
			b.ReportMetric(float64(len(zstdPB)), "zstd_bytes/op")
			for range b.N {
				items := make([]*nodepb.ClientTraffic, len(traffics))
				for i, ct := range traffics {
					items[i] = ClientTrafficToProto(*ct)
				}
				raw, err := proto.Marshal(&nodepb.PushClientTrafficsRequest{MasterGuid: "master-guid-1", Traffics: items})
				if err != nil {
					b.Fatal(err)
				}
				comp := wirecodec.Compress(raw)
				dec, err := wirecodec.Decompress(comp, wirecodec.MaxDecodedConfigBytes*2)
				if err != nil {
					b.Fatal(err)
				}
				if err := nodepb.ValidateRepeatedCount(dec, 2, 1<<18); err != nil {
					b.Fatal(err)
				}
				var dst nodepb.PushClientTrafficsRequest
				if err := proto.Unmarshal(dec, &dst); err != nil || len(dst.Traffics) != count {
					b.Fatalf("decode failed: %v len=%d", err, len(dst.Traffics))
				}
			}
		})
	}
}

func BenchmarkNodeWireInboundConfigPush(b *testing.B) {
	clients := make([]map[string]any, 4000)
	for i := range clients {
		clients[i] = map[string]any{
			"id":     fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
			"email":  fmt.Sprintf("user-%06d@example.test", i),
			"enable": true,
			"subId":  fmt.Sprintf("sub-%06d", i),
		}
	}
	settingsJSON, err := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	if err != nil {
		b.Fatal(err)
	}
	ib := &model.Inbound{
		Tag: "n1-vless-443", Remark: "VLESS 443", Enable: true, Port: 443,
		Protocol: model.VLESS, Listen: "0.0.0.0",
		Settings:       string(settingsJSON),
		StreamSettings: `{"network":"tcp","security":"reality"}`,
		Sniffing:       `{"enabled":true}`,
	}
	formRaw := []byte(wireInbound(ib, 1).Encode())
	formZstd := wirecodec.Compress(formRaw)
	pbRaw, err := proto.Marshal(InboundConfigPushToProto(ib, 1))
	if err != nil {
		b.Fatal(err)
	}
	pbZstd := wirecodec.Compress(pbRaw)

	b.Run("4k_clients/form_zstd", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(formRaw)), "raw_bytes/op")
		b.ReportMetric(float64(len(formZstd)), "zstd_bytes/op")
		for range b.N {
			raw := []byte(wireInbound(ib, 1).Encode())
			comp := wirecodec.Compress(raw)
			dec, err := wirecodec.Decompress(comp, wirecodec.MaxDecodedConfigBytes)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := url.ParseQuery(string(dec)); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("4k_clients/proto_zstd", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(float64(len(pbRaw)), "raw_bytes/op")
		b.ReportMetric(float64(len(pbZstd)), "zstd_bytes/op")
		for range b.N {
			raw, err := proto.Marshal(InboundConfigPushToProto(ib, 1))
			if err != nil {
				b.Fatal(err)
			}
			comp := wirecodec.Compress(raw)
			dec, err := wirecodec.Decompress(comp, wirecodec.MaxDecodedConfigBytes)
			if err != nil {
				b.Fatal(err)
			}
			var dst nodepb.InboundConfigPushRequest
			if err := proto.Unmarshal(dec, &dst); err != nil {
				b.Fatal(err)
			}
			var out model.Inbound
			InboundConfigPushFromProto(&dst, &out)
		}
	})
}

func buildRepresentativeVLESSInbound(tb testing.TB, count int) *model.Inbound {
	tb.Helper()
	clients := make([]map[string]any, count)
	for i := range count {
		disabled := i%11 == 0
		clients[i] = map[string]any{
			"id":         fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1),
			"email":      fmt.Sprintf("member-%06d.edge@synthetic.test", i+1),
			"enable":     !disabled,
			"flow":       "xtls-rprx-vision",
			"limitIp":    (i % 5) + 1,
			"totalGB":    int64(107_374_182_400) + int64(i)*1_048_576,
			"expiryTime": int64(1_893_456_000_000) + int64(i)*1000,
			"subId":      fmt.Sprintf("sub-synth-%06d-abcd", i+1),
			"tgId":       int64(9_007_199_254_740_000) + int64(i),
			"comment":    fmt.Sprintf("synthetic tier-%02d region-eu-central", i%16),
			"reset":      30,
			"created_at": int64(1_730_000_000_000) + int64(i)*100,
			"updated_at": int64(1_735_000_000_000) + int64(i)*100,
			"customMeta": fmt.Sprintf("opaque-%04d", i%1024),
		}
	}
	settingsJSON, err := json.Marshal(map[string]any{
		"clients":    clients,
		"decryption": "none",
		"fallbacks":  []any{},
	})
	if err != nil {
		tb.Fatal(err)
	}
	return &model.Inbound{
		Tag:            "n1-vless-443",
		Remark:         "VLESS Scale Fixture",
		Enable:         true,
		Port:           443,
		Protocol:       model.VLESS,
		Listen:         "0.0.0.0",
		Settings:       string(settingsJSON),
		StreamSettings: `{"network":"tcp","security":"reality","realitySettings":{"dest":"example.com:443","serverNames":["example.com"],"shortIds":["a1b2c3d4"]}}`,
		Sniffing:       `{"enabled":true,"destOverride":["http","tls","quic"]}`,
	}
}

func BenchmarkNodeWireInboundConfigScaleFixtures(b *testing.B) {
	for _, count := range []int{7349, 10000, 20000, 54000} {
		ib := buildRepresentativeVLESSInbound(b, count)
		formRaw := []byte(wireInbound(ib, 1).Encode())
		formZstd := wirecodec.Compress(formRaw)
		pbRaw, err := proto.Marshal(InboundConfigPushToProto(ib, 1))
		if err != nil {
			b.Fatal(err)
		}
		pbZstd := wirecodec.Compress(pbRaw)
		b.Run(fmt.Sprintf("n=%d/proto_marshal", count), func(b *testing.B) {
			b.ReportAllocs()
			b.ReportMetric(float64(len(formRaw)), "form_raw_bytes")
			b.ReportMetric(float64(len(formZstd)), "form_zstd_bytes")
			b.ReportMetric(float64(len(pbRaw)), "pb_raw_bytes")
			b.ReportMetric(float64(len(pbZstd)), "pb_zstd_bytes")
			for range b.N {
				raw, err := proto.Marshal(InboundConfigPushToProto(ib, 1))
				if err != nil || len(raw) != len(pbRaw) {
					b.Fatalf("marshal err=%v len=%d", err, len(raw))
				}
			}
		})
	}
}

type benchmarkPayloadWriter struct {
	io.Writer
	bytes *atomic.Int64
}

func (w benchmarkPayloadWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.bytes.Add(int64(n))
	return n, err
}

func BenchmarkNodeWireHTTPGzipSnapshotEndToEnd(b *testing.B) {
	for _, fx := range []struct {
		name                 string
		inbounds             int
		uniqueClients        int
		membershipsPerClient int
		withStructure        bool
	}{
		{"small_50_counters", 1, 50, 1, false},
		{"unique_50k_counters", 8, 50000, 1, false},
		{"shared_48k_full", 8, 6000, 8, true},
	} {
		snap := buildBenchSnapshot(fx.inbounds, fx.uniqueClients, fx.membershipsPerClient, fx.withStructure)
		for _, useProto := range []bool{false, true} {
			mode := "json"
			if useProto {
				mode = "protobuf"
			}
			b.Run(fx.name+"/"+mode, func(b *testing.B) {
				var rawBytes, httpBodyBytes atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					caps := wirecodec.CapTrafficSnapshot
					if useProto {
						caps += "," + wirecodec.CapProtobuf
					}
					w.Header().Set(wirecodec.CapsHeader, caps)
					var raw []byte
					var err error
					if useProto && wirecodec.AcceptsProtobuf(r.Header.Get("Accept")) {
						w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
						raw, err = proto.Marshal(&nodepb.Envelope{
							Success: true,
							Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(snap)},
						})
					} else {
						w.Header().Set("Content-Type", "application/json")
						raw, err = json.Marshal(struct {
							Success bool                   `json:"success"`
							Obj     *NodeTrafficSnapshotV1 `json:"obj"`
						}{true, snap})
					}
					if err != nil {
						http.Error(w, err.Error(), http.StatusInternalServerError)
						return
					}
					rawBytes.Add(int64(len(raw)))
					payload := benchmarkPayloadWriter{Writer: w, bytes: &httpBodyBytes}
					if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
						w.Header().Set("Content-Encoding", "gzip")
						zw, _ := gzip.NewWriterLevel(payload, gzip.DefaultCompression)
						_, _ = zw.Write(raw)
						_ = zw.Close()
						return
					}
					_, _ = payload.Write(raw)
				}))
				defer srv.Close()

				host, portStr, _ := net.SplitHostPort(srv.Listener.Addr().String())
				port, _ := strconv.Atoi(portStr)
				remote := NewRemote(&model.Node{
					Id: 1, Name: "bench", Scheme: "http", Address: host, Port: port,
					BasePath: "/", ApiToken: "tok", Enable: true, AllowPrivateAddress: true,
				}, nil)
				// Warm capability discovery once before timing.
				if _, err := remote.do(b.Context(), http.MethodGet, "panel/api/inbounds/trafficSnapshot", nil); err != nil {
					b.Fatal(err)
				}
				runtime.GC()
				var afterMem runtime.MemStats
				rawBytes.Store(0)
				httpBodyBytes.Store(0)
				b.ResetTimer()
				b.ReportAllocs()
				for range b.N {
					env, err := remote.do(b.Context(), http.MethodGet, "panel/api/inbounds/trafficSnapshot", nil)
					if err != nil {
						b.Fatal(err)
					}
					if env.pb != nil {
						got := TrafficSnapshotFromProto(env.pb.GetTrafficSnapshot())
						if len(got.Clients) != fx.uniqueClients {
							b.Fatalf("clients=%d", len(got.Clients))
						}
					} else {
						got, err := decodeNodeTrafficSnapshot(env.Obj)
						if err != nil || len(got.Clients) != fx.uniqueClients {
							b.Fatalf("decode err=%v clients=%d", err, len(got.Clients))
						}
					}
				}
				b.StopTimer()
				runtime.ReadMemStats(&afterMem)
				b.ReportMetric(float64(afterMem.HeapInuse), "heap_inuse_bytes")
				runtime.GC()
				runtime.ReadMemStats(&afterMem)
				b.ReportMetric(float64(afterMem.HeapAlloc), "post_gc_process_heap_bytes")
				b.ReportMetric(float64(rawBytes.Load())/float64(b.N), "raw_bytes/op")
				b.ReportMetric(float64(httpBodyBytes.Load())/float64(b.N), "gzip_http_body_bytes/op")
			})
		}
	}
}
