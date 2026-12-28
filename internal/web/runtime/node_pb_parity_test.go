package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func roundTripEnvelope(t *testing.T, env *nodepb.Envelope) *nodepb.Envelope {
	t.Helper()
	wire, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("proto.Marshal: %v", err)
	}
	got, err := nodepb.UnmarshalEnvelopeBounded(wire, nodepb.DefaultEnvelopeLimits)
	if err != nil {
		t.Fatalf("UnmarshalEnvelopeBounded: %v", err)
	}
	return got
}

func TestNodePBInboundAndConfigPushParity(t *testing.T) {
	nodeID := 7
	preserveTrue := true
	preserveFalse := false
	opaqueSettings := `{ "clients": [ { "email": "a@example.com", "big": 9007199254740993 } ] }`
	opaqueStream := `{"tlsSettings":{"certificates":[{"certificate":["inline"],"key":["inline"],"certificateFile":"/master.crt","keyFile":"/master.key"},{"certificateFile":"/node.crt","keyFile":"/node.key"}]},"counter":9007199254740993}`
	opaqueSniff := `{ "enabled": true, "destOverride": ["http", "tls"] }`

	sortIndex := -3
	if strconv.IntSize == 64 {
		wide := int64(-4294967297)
		sortIndex = int(wide)
	}
	inbounds := []*model.Inbound{
		{
			Id:                    11,
			Up:                    1234567890123,
			Down:                  9876543210987,
			Total:                 5000000000000,
			Remark:                "VLESS Edge",
			SubSortIndex:          sortIndex,
			ExcludeFromSub:        true,
			Enable:                true,
			ExpiryTime:            1893456000000,
			TrafficReset:          "monthly",
			TrafficResetDay:       15,
			TrafficResetZone:      "Asia/Tehran",
			LastTrafficResetTime:  1700000000000,
			PreserveClientTraffic: &preserveTrue,
			Listen:                "0.0.0.0",
			Port:                  443,
			Protocol:              model.VLESS,
			Settings:              opaqueSettings,
			StreamSettings:        opaqueStream,
			Tag:                   "n7-vless-443",
			Sniffing:              opaqueSniff,
			NodeID:                &nodeID,
			ShareAddrStrategy:     "host",
			ShareAddr:             "edge.example.com",
			DisableFlow:           true,
			OriginNodeGuid:        "node-guid-7",
			FallbackParent:        &model.FallbackParentInfo{MasterId: 5, Path: "/ws"},
			ClientStats: []xray.ClientTraffic{
				{
					Id: 101, InboundId: 11, Enable: true, Email: "a@example.com",
					UUID: "11111111-1111-4111-8111-111111111111", SubId: "sub-a",
					Up: 111, Down: 222, ExpiryTime: 1893456000000, Total: 9999,
					Reset: 30, ResetDay: 5, ResetWeekday: 2, ResetMax: 10, ResetCount: 3,
					LastOnline: 1700000123000, LastSubFetch: 1700000456000,
				},
			},
		},
		{
			Id:                    12,
			Remark:                "Empty stats vs nil",
			Enable:                false,
			PreserveClientTraffic: &preserveFalse,
			Tag:                   "trojan-8443",
			Protocol:              model.Trojan,
			ClientStats:           []xray.ClientTraffic{},
		},
		{
			Id:          13,
			Tag:         "nil-stats",
			Protocol:    model.VMESS,
			ClientStats: nil,
		},
	}

	gotEnv := roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_Inbounds{Inbounds: InboundListToProto(inbounds)},
	})
	got := InboundListFromProto(gotEnv.GetInbounds())
	rawJSON, err := json.Marshal(inbounds)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json_util.DecodeCappedList[*model.Inbound](rawJSON, maxNodeInbounds)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy JSON and Protobuf inbound configuration differ: got settings=%q, want %q", got[0].Settings, want[0].Settings)
	}

	// Verify InboundConfigPush matches wireInbound + inboundForm normalization.
	pbPush := InboundConfigPushToProto(inbounds[0], nodeID)
	rawPush, err := proto.Marshal(pbPush)
	if err != nil {
		t.Fatal(err)
	}
	var decodedPush nodepb.InboundConfigPushRequest
	if err := proto.Unmarshal(rawPush, &decodedPush); err != nil {
		t.Fatal(err)
	}
	var pushInbound model.Inbound
	InboundConfigPushFromProto(&decodedPush, &pushInbound)
	wantForm := wireInbound(inbounds[0], nodeID)
	if pushInbound.Tag != wantForm.Get("tag") || pushInbound.Settings != wantForm.Get("settings") ||
		pushInbound.StreamSettings != wantForm.Get("streamSettings") || pushInbound.Sniffing != wantForm.Get("sniffing") ||
		pushInbound.TrafficReset != wantForm.Get("trafficReset") ||
		pushInbound.TrafficResetZone != "Asia/Tehran" || wantForm.Get("trafficResetZone") != "Asia/Tehran" ||
		pushInbound.PreserveClientTraffic == nil || !*pushInbound.PreserveClientTraffic ||
		wantForm.Get("preserveClientTraffic") != "true" ||
		pushInbound.SubSortIndex != inbounds[0].SubSortIndex ||
		pushInbound.ExcludeFromSub != inbounds[0].ExcludeFromSub ||
		pushInbound.DisableFlow != inbounds[0].DisableFlow ||
		pushInbound.ShareAddr != wantForm.Get("shareAddr") {
		t.Fatalf("InboundConfigPush mismatch:\ngot:  %+v\nform: %v", pushInbound, wantForm)
	}
}

func TestNodePBTrafficSnapshotParity(t *testing.T) {
	full := &NodeTrafficSnapshotV1{
		Version:           1,
		Revision:          "rev-42",
		StructureRevision: "struct-7",
		Structure: &NodeSnapshotStructure{
			Inbounds: []*model.Inbound{
				{Id: 1, Tag: "in-1", Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true},
			},
			Attachments: []NodeSnapshotAttachment{
				{InboundID: 1, Email: "u1@example.com"},
				{InboundID: 1, Email: "u2@example.com"},
			},
		},
		InboundTraffic: []NodeInboundTraffic{
			{ID: 1, Up: 1000, Down: 2000, CounterEpoch: 4},
		},
		Clients: []NodeClientTraffic{
			{
				ID: 10, InboundID: 1, Email: "u1@example.com", Enable: true,
				Up: 300, Down: 700, Total: 10000, ExpiryTime: 1800000000000,
				Reset: 30, ResetDay: 1, ResetWeekday: 0, ResetMax: 5, ResetCount: 2, CounterEpoch: 3,
				LastOnline: 1700000000000,
			},
		},
		OnlineEmails:      []string{"u1@example.com"},
		ConfigSequence:    42,
		ConfigRun:         "data/run/7",
		OnlineTree:        map[string][]string{"guid-1": {"u1@example.com"}, "guid-2": {}},
		ActiveInboundTree: map[string][]string{"guid-1": {"in-1"}},
		LastOnlineMap:     map[string]int64{"u1@example.com": 1700000000000},
	}

	gotEnv := roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(full)},
	})
	got := TrafficSnapshotFromProto(gotEnv.GetTrafficSnapshot())
	if !reflect.DeepEqual(&got, full) {
		t.Fatalf("TrafficSnapshot parity mismatch:\ngot:  %+v\nwant: %+v", &got, full)
	}

	// Empty vs nil distinctions for unchanged snapshot responses.
	unchanged := &NodeTrafficSnapshotV1{
		Version:           1,
		Revision:          "rev-42",
		StructureRevision: "struct-7",
		OnlineEmails:      []string{},
		OnlineTree:        map[string][]string{},
		ActiveInboundTree: nil,
		LastOnlineMap:     nil,
	}
	gotUnchangedEnv := roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(unchanged)},
	})
	gotUnchanged := TrafficSnapshotFromProto(gotUnchangedEnv.GetTrafficSnapshot())
	if !reflect.DeepEqual(&gotUnchanged, unchanged) {
		t.Fatalf("Unchanged TrafficSnapshot parity mismatch:\ngot:  %+v\nwant: %+v", &gotUnchanged, unchanged)
	}

	// Split manifest (InboundRefs without Inbounds) round-trips identically in Protobuf and JSON.
	manifest := &NodeTrafficSnapshotV1{
		Version:           1,
		Revision:          "rev-42",
		StructureRevision: "0000000000000000000000000000000000000000000000000000000000000007",
		Structure: &NodeSnapshotStructure{
			InboundRefs: []NodeSnapshotInboundRef{
				{ID: 1, Token: "0000000000000000000000000000000000000000000000000000000000000001"},
				{ID: 2, Token: "0000000000000000000000000000000000000000000000000000000000000002"},
			},
			Attachments: []NodeSnapshotAttachment{{InboundID: 1, Email: "u1@example.com"}},
		},
		InboundTraffic: []NodeInboundTraffic{{ID: 1, Up: 10}, {ID: 2, Down: 20}},
		Clients:        []NodeClientTraffic{{ID: 10, InboundID: 1, Email: "u1@example.com"}},
	}
	gotManifestEnv := roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: TrafficSnapshotToProto(manifest)},
	})
	gotManifest := TrafficSnapshotFromProto(gotManifestEnv.GetTrafficSnapshot())
	if !reflect.DeepEqual(&gotManifest, manifest) {
		t.Fatalf("Split manifest Protobuf parity mismatch:\ngot:  %+v\nwant: %+v", &gotManifest, manifest)
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	gotJSONManifest, err := decodeNodeTrafficSnapshot(rawManifest)
	if err != nil {
		t.Fatalf("decode JSON split manifest: %v", err)
	}
	if !reflect.DeepEqual(&gotJSONManifest, manifest) {
		t.Fatalf("Split manifest JSON parity mismatch:\ngot:  %+v\nwant: %+v", &gotJSONManifest, manifest)
	}

	// Ordinary V1 serializer preserves non-null empty inbounds and omits inboundRefs.
	emptyV1 := &NodeTrafficSnapshotV1{
		Version: 1, Revision: "rev-empty", StructureRevision: "srev-empty",
		Structure:      &NodeSnapshotStructure{Inbounds: []*model.Inbound{}, Attachments: []NodeSnapshotAttachment{}},
		InboundTraffic: []NodeInboundTraffic{},
		Clients:        []NodeClientTraffic{},
	}
	rawEmptyV1, err := json.Marshal(emptyV1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEmptyV1), `"inbounds":[]`) || strings.Contains(string(rawEmptyV1), `"inboundRefs"`) {
		t.Fatalf("empty V1 JSON = %s, want explicit inbounds:[] without inboundRefs", rawEmptyV1)
	}
	gotEmptyV1, err := decodeNodeTrafficSnapshot(rawEmptyV1)
	if err != nil || gotEmptyV1.Structure == nil || gotEmptyV1.Structure.Inbounds == nil || len(gotEmptyV1.Structure.Inbounds) != 0 || gotEmptyV1.Structure.InboundRefs != nil {
		t.Fatalf("decoded empty V1 = %+v (%v)", gotEmptyV1.Structure, err)
	}
	if !strings.Contains(string(rawManifest), `"inbounds":null`) || !strings.Contains(string(rawManifest), `"inboundRefs":[`) {
		t.Fatalf("split manifest JSON = %s, want inbounds:null and inboundRefs", rawManifest)
	}
	// Mixed non-null inbounds and inboundRefs remain rejected.
	mixed := `{"version":1,"revision":"r","structure":{"inbounds":[],"inboundRefs":[{"id":1,"token":"` + strings.Repeat("a", 64) + `"}],"attachments":[]},"inboundTraffic":[],"clients":[]}`
	if _, err := decodeNodeTrafficSnapshot([]byte(mixed)); err == nil {
		t.Fatal("expected mixed inbounds + inboundRefs JSON to be rejected")
	}
}

func TestNodePBSnapshotConfigMatchesLegacyDecode(t *testing.T) {
	for _, config := range []string{
		"", " \t\n", " null ", "unparsed <input>",
		"   { \"a\": 9007199254740993, \"a\": -0, \"nested\": [1.20e+4, \"<&>\"] } ",
		`"wrapped JSON text"`, `["\u003c", 9223372036854775807, 1.25]`,
	} {
		raw := NodeTrafficSnapshotV1{
			Version: 1, Revision: "revision",
			Structure: &NodeSnapshotStructure{Inbounds: []*model.Inbound{
				{Id: 1, Settings: config, StreamSettings: config, Sniffing: config, ClientStats: []xray.ClientTraffic{{Email: "legacy@example.test"}}},
			}, Attachments: []NodeSnapshotAttachment{}},
			Clients: []NodeClientTraffic{}, InboundTraffic: []NodeInboundTraffic{},
		}
		body, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		want, err := decodeNodeTrafficSnapshot(body)
		if err != nil {
			t.Fatal(err)
		}
		p := TrafficSnapshotToProto(&raw)
		got := TrafficSnapshotFromProto(roundTripEnvelope(t, &nodepb.Envelope{
			Success: true, Obj: &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: p},
		}).GetTrafficSnapshot())
		if !reflect.DeepEqual(got, want) {
			t.Errorf("config %q: got settings %q and stats %v, want settings %q and stats %v", config,
				got.Structure.Inbounds[0].Settings, got.Structure.Inbounds[0].ClientStats,
				want.Structure.Inbounds[0].Settings, want.Structure.Inbounds[0].ClientStats)
		}
		if raw.Structure.Inbounds[0].Settings != config {
			t.Fatal("encoding mutated the source configuration")
		}
	}
}

func TestNodePBClientFullAndPartialUpdateParity(t *testing.T) {
	full := model.Client{
		ID:           "11111111-1111-4111-8111-111111111111",
		Security:     "auto",
		Password:     "secret",
		Flow:         "xtls-rprx-vision",
		Email:        "alice@example.com",
		Auth:         "auth-tok",
		Secret:       "mt-secret",
		PrivateKey:   "priv",
		PublicKey:    "pub",
		PreSharedKey: "psk",
		AllowedIPs:   []string{"10.0.0.2/32", "fd00::2/128"},
		AllowedIPsByInbound: map[int][]string{
			1: {"10.0.0.2/32"},
			2: {},
		},
		WireguardDevices: []model.WireguardDevice{
			{
				Id: "dev-1", Name: "phone", Enable: true,
				PrivateKey: "dpk", PublicKey: "dpub", PreSharedKey: "dpsk",
				AllowedIPs: []string{"10.0.0.3/32"},
			},
		},
		Reverse:         &model.ClientReverse{Tag: "rev-tag"},
		AdTag:           "ad-1",
		LimitIP:         3,
		TotalGB:         1024 * 1024 * 1024,
		ExpiryTime:      -86400000,
		Enable:          false,
		TgID:            int64(9876543210),
		SubID:           "sub-alice",
		Group:           "vip",
		Comment:         "note",
		Reset:           30,
		ResetDay:        10,
		ResetWeekday:    3,
		ResetMax:        12,
		TrafficReset:    "monthly",
		TrafficResetDay: 10,
		CreatedAt:       1700000000000,
		UpdatedAt:       1700000500000,
	}

	pb := ClientToProto(full)
	wire, err := proto.Marshal(&nodepb.ClientUpdateRequest{Client: pb})
	if err != nil {
		t.Fatal(err)
	}
	var decoded nodepb.ClientUpdateRequest
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	got, limitHwid, keys := ClientFromProto(decoded.Client)
	if limitHwid != 0 {
		t.Fatalf("limitHwid = %d, want 0", limitHwid)
	}
	if !reflect.DeepEqual(got, full) {
		t.Fatalf("Client full round-trip mismatch:\ngot:  %+v\nwant: %+v", got, full)
	}
	if !slices.Contains(keys, "enable") || !slices.Contains(keys, "tgId") || !slices.Contains(keys, "reverse") {
		t.Fatalf("missing expected present keys: %v", keys)
	}

	// Partial JSON update: explicit false/0/""/null and snake_case timestamps must be marked present while omitted keys stay absent.
	rawPartial := json.RawMessage(`{"email":"alice@example.com","enable":false,"limitIp":0,"comment":"","limitHwid":2,"tgId":42,"reverse":null,"created_at":1700000000123,"updated_at":1700000000456}`)
	pbPartial, err := ClientJSONToProto(rawPartial)
	if err != nil {
		t.Fatalf("ClientJSONToProto: %v", err)
	}
	gotPartial, gotLimitHwid, partialKeys := ClientFromProto(pbPartial)
	if gotPartial.Email != "alice@example.com" || gotPartial.Enable != false || gotPartial.LimitIP != 0 ||
		gotPartial.Comment != "" || gotLimitHwid != 2 || gotPartial.TgID != int64(42) || gotPartial.Reverse != nil ||
		gotPartial.CreatedAt != 1700000000123 || gotPartial.UpdatedAt != 1700000000456 {
		t.Fatalf("partial client values mismatch: %+v limitHwid=%d", gotPartial, gotLimitHwid)
	}
	for _, wantKey := range []string{"email", "enable", "limitIp", "comment", "limitHwid", "tgId", "reverse", "created_at", "updated_at"} {
		if !slices.Contains(partialKeys, wantKey) {
			t.Errorf("expected key %q in present keys %v", wantKey, partialKeys)
		}
	}
	for _, omitKey := range []string{"flow", "totalGB", "expiryTime", "group", "security"} {
		if slices.Contains(partialKeys, omitKey) {
			t.Errorf("unexpected omitted key %q in present keys %v", omitKey, partialKeys)
		}
	}
}

func TestNodePBClientPartialMatchesJSONDecode(t *testing.T) {
	for _, raw := range []string{
		`{"enable":false,"totalGB":9223372036854775807,"reverse":null,"allowedIPs":[],"allowedIPsByInbound":{},"wireguardDevices":[],"clientHostRuleIds":[],"limitHwid":0}`,
		`{"comment":"","expiryTime":9007199254740993,"limitIp":0}`,
		`{"totalGB":9223372036854775808}`,
	} {
		var legacy struct {
			model.Client
			LimitHwid int `json:"limitHwid"`
		}
		jsonErr := json.Unmarshal([]byte(raw), &legacy)
		typed, protoErr := ClientJSONToProto(json.RawMessage(raw))
		if jsonErr != nil || protoErr != nil {
			if jsonErr == nil || protoErr == nil {
				t.Errorf("%s: JSON error=%v, Protobuf conversion error=%v", raw, jsonErr, protoErr)
			}
			continue
		}
		wire, err := proto.Marshal(&nodepb.ClientUpdateRequest{Client: typed})
		if err != nil {
			t.Fatal(err)
		}
		var decoded nodepb.ClientUpdateRequest
		if err := proto.Unmarshal(wire, &decoded); err != nil {
			t.Fatal(err)
		}
		got, limit, keys := ClientFromProto(decoded.Client)
		if !reflect.DeepEqual(got, legacy.Client) || limit != legacy.LimitHwid {
			t.Fatalf("%s: decoded Protobuf differs from legacy JSON", raw)
		}
		var legacyKeys map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &legacyKeys); err != nil {
			t.Fatal(err)
		}
		expected := make([]string, 0, len(legacyKeys))
		for key := range legacyKeys {
			expected = append(expected, key)
		}
		slices.Sort(keys)
		slices.Sort(expected)
		if !slices.Equal(keys, expected) {
			t.Fatalf("partial keys %v, JSON keys %v", keys, expected)
		}
	}
}

func TestNodePBRemainingContractsParity(t *testing.T) {
	// RemoteInboundOptions
	opts := []RemoteInboundOption{
		{Id: 1, Tag: "in-443", Remark: "VLESS", Listen: "0.0.0.0", Protocol: model.VLESS, Port: 443},
	}
	if got := RemoteInboundOptionsFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_InboundCatalog{InboundCatalog: RemoteInboundOptionsToProto(opts)},
	}).GetInboundCatalog()); !reflect.DeepEqual(got, opts) {
		t.Fatalf("RemoteInboundOptions mismatch: %+v", got)
	}

	// InboundClientIps (opaque JSON string preserved verbatim)
	clientIPs := []model.InboundClientIps{
		{Id: 3, ClientEmail: "a@example.com", Ips: `["203.0.113.1","2001:db8::1"]`},
	}
	if got := InboundClientIPsFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_InboundClientIps{InboundClientIps: InboundClientIPsToProto(clientIPs)},
	}).GetInboundClientIps()); !reflect.DeepEqual(got, clientIPs) {
		t.Fatalf("InboundClientIps mismatch: %+v", got)
	}

	// ClientIpsByGuid
	ipsByGuid := map[string]map[string][]model.ClientIpEntry{
		"guid-1": {
			"a@example.com": {{IP: "203.0.113.1", Timestamp: 1700000000}, {IP: "198.51.100.2", Timestamp: 1700000050}},
		},
	}
	if got := ClientIPsByGuidFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_ClientIpsByGuid{ClientIpsByGuid: ClientIPsByGuidToProto(ipsByGuid)},
	}).GetClientIpsByGuid()); !reflect.DeepEqual(got, ipsByGuid) {
		t.Fatalf("ClientIpsByGuid mismatch: %+v", got)
	}

	// Descendants + NodeTelemetry
	enabled := true
	age := int64(150)
	cpu := 22.5
	cores := 4
	memUsed := uint64(1 << 30)
	memTotal := uint64(4 << 30)
	uptime := uint64(9000)
	descendants := []model.NodeSummary{
		{
			Guid: "child-1", ParentGuid: "parent-1", Name: "sub-node", Address: "10.0.0.2",
			Scheme: "https", Port: 2053, Status: "online", LastHeartbeat: 1700000000, LatencyMs: 12,
			PanelVersion: "3.9.0", XrayVersion: "25.10.31", XrayState: "running", Enabled: &enabled, BasePath: "/panel/",
			Telemetry: &model.NodeTelemetry{
				SampledAt: 1700000000000, SampleAgeMillis: &age, ResourceScope: "host",
				CpuPct: &cpu, PhysicalCores: &cores, MemUsedBytes: &memUsed, MemTotalBytes: &memTotal, UptimeSecs: &uptime,
			},
			Key: "node:3", Instance: "process-1", Below: []model.ServerRef{{Guid: "grandchild-1", Instance: "process-2"}, {Guid: "grandchild-2"}},
		},
	}
	if got := NodeSummaryListFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_Descendants{Descendants: NodeSummaryListToProto(descendants)},
	}).GetDescendants()); !reflect.DeepEqual(got, descendants) {
		t.Fatalf("NodeSummaryList mismatch:\ngot:  %+v\nwant: %+v", got, descendants)
	}

	// HostGroupList (including opaque MuxParams/SockoptParams/FinalMask)
	hosts := []*entity.HostGroup{
		{
			GroupId: "grp-1", InboundIds: []int{1, 2}, Hosts: []string{"a.example.com", "b.example.com"},
			SortOrder: 1, Remark: "edge", ServerDescription: "EU", Port: 443, Security: "tls",
			Sni: "sni.example.com", Snis: []string{"s1.example.com"}, SniSharedRandom: true,
			HostHeader: "h.example.com", Path: "/ws", Alpn: []string{"h2", "http/1.1"},
			Fingerprint: "chrome", CipherSuites: "TLS_AES_128_GCM_SHA256",
			PinnedPeerCertSha256: []string{"abc123"}, VerifyPeerCertByName: "sni.example.com",
			AllowInsecure: false, EchConfigList: "ech", MuxParams: `{"enabled":true,"concurrency":8}`,
			SockoptParams: `{"tcpFastOpen":true}`, FinalMask: `{"type":"none"}`,
			VlessRoute: "route", ExcludeFromSubTypes: []string{"clash"}, NodeGuids: []string{"guid-1"},
			MihomoIpVersion: "ipv4", MihomoX25519: true, ShuffleHost: true, RandomCount: 2,
		},
	}
	if got := HostGroupListFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_HostGroups{HostGroups: HostGroupListToProto(hosts)},
	}).GetHostGroups()); !reflect.DeepEqual(got, hosts) {
		t.Fatalf("HostGroupList mismatch:\ngot:  %+v\nwant: %+v", got, hosts)
	}

	// NodeOnlineReport (preserving nil vs empty slices/maps)
	report := &xray.NodeOnlineReport{
		Hosts: map[string]xray.NodeOnlineHost{
			"guid-1": {AgeMs: 42, Emails: []string{"a@example.com"}, Active: []string{"in-1"}, Coverage: true},
			"guid-2": {AgeMs: 99, Emails: []string{}, Active: nil, Coverage: false},
		},
	}
	if got := NodeOnlineReportFromProto(roundTripEnvelope(t, &nodepb.Envelope{
		Success: true,
		Obj: &nodepb.Envelope_ServerStatus{
			ServerStatus: &nodepb.ServerStatusResponse{NodeOnline: NodeOnlineReportToProto(report)},
		},
	}).GetServerStatus().GetNodeOnline()); !reflect.DeepEqual(got, report) {
		t.Fatalf("NodeOnlineReport mismatch:\ngot:  %+v\nwant: %+v", got, report)
	}

	// InboundMovePeer messages including verbatim Stage raw JSON bytes and SHA-256 digest
	stageJSON := json.RawMessage(`{"inbound":{"tag":"move-1","port":443},"clients":[{"email":"u@example.com"}]}`)
	sum := sha256.Sum256(stageJSON)
	moveReq := InboundMovePeerRequest{
		Peer:                   InboundMovePeerIdentity{Version: 1, GUID: "peer-1", Incarnation: "inc-1"},
		CoordinatorGUID:        "coord-1",
		CoordinatorIncarnation: "cinc-1",
		OperationID:            "op-1",
		Epoch:                  3,
		InboundID:              9,
		Role:                   "destination",
		Resource:               "tag:move-1",
		SnapshotDigest:         "snap-digest",
		KeepDisabled:           true,
		Step:                   "stage_destination",
		RequestDigest:          hex.EncodeToString(sum[:]),
		Stage:                  stageJSON,
		ExpectedLocalID:        14,
		RecoverRuntime:         true,
		Rebind: &inboundmove.RebindProof{
			PreviousCoordinator: "old-c", PreviousParticipant: "old-p",
			Reserved: true, Required: []inboundmove.Step{inboundmove.StageDestination, inboundmove.Step("disable_source")}, Pending: inboundmove.Step("disable_source"),
			Aborting: false, SourceDigest: "sd", DestinationDigest: "dd", Unstarted: true,
		},
	}
	rawMove, err := proto.Marshal(MovePeerRequestToProto(moveReq))
	if err != nil {
		t.Fatal(err)
	}
	var pbMove nodepb.InboundMovePeerRequest
	if err := proto.Unmarshal(rawMove, &pbMove); err != nil {
		t.Fatal(err)
	}
	gotMove := MovePeerRequestFromProto(&pbMove)
	if !reflect.DeepEqual(gotMove, moveReq) {
		t.Fatalf("InboundMovePeerRequest mismatch:\ngot:  %+v\nwant: %+v", gotMove, moveReq)
	}
	gotSum := sha256.Sum256(gotMove.Stage)
	if hex.EncodeToString(gotSum[:]) != moveReq.RequestDigest {
		t.Fatalf("Stage SHA-256 changed across Protobuf round-trip")
	}
}
