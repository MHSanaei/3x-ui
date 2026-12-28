package nodepb

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
)

func TestWirecodecProtobufMediaTypes(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"application/x-protobuf", true},
		{"application/x-protobuf; charset=utf-8", true},
		{"  APPLICATION/X-PROTOBUF ; version=1 ", true},
		{"application/json", false},
		{"application/octet-stream", false},
		{"application/protobuf", false},
		{"", false},
		{"invalid/type/extra", false},
	} {
		if got := wirecodec.IsProtobufMediaType(tc.header); got != tc.want {
			t.Errorf("IsProtobufMediaType(%q) = %t, want %t", tc.header, got, tc.want)
		}
	}

	for _, tc := range []struct {
		accept string
		want   bool
	}{
		{"application/x-protobuf", true},
		{"application/x-protobuf, application/json;q=0.5", true},
		{"application/json;q=0.5, application/x-protobuf;q=0.9", true},
		{"application/x-protobuf;q=1.0", true},
		{"application/x-protobuf;q=0", false},
		{"application/x-protobuf;q=0.000", false},
		{"application/x-protobuf;q=invalid", false},
		{"*/*", false},
		{"application/*", false},
		{"application/json, */*;q=0.8", false},
		{"application/json", false},
		{"", false},
	} {
		if got := wirecodec.AcceptsProtobuf(tc.accept); got != tc.want {
			t.Errorf("AcceptsProtobuf(%q) = %t, want %t", tc.accept, got, tc.want)
		}
	}
}

func TestUnmarshalEnvelopeBoundedRejectsOversizedBeforeDecode(t *testing.T) {
	limits := EnvelopeLimits{
		MaxInbounds:        2,
		MaxSnapshotClients: 3,
		MaxMapValues:       2,
		MaxClientIPs:       2,
		MaxDescendants:     2,
		MaxHostGroups:      2,
	}

	mustMarshal := func(msg proto.Message) []byte {
		t.Helper()
		raw, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	okCases := []struct {
		name string
		env  *Envelope
	}{
		{"inbounds at limit", &Envelope{Success: true, Obj: &Envelope_Inbounds{Inbounds: &InboundList{Items: []*Inbound{{Id: 1}, {Id: 2}}}}}},
		{"snapshot clients at limit", &Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
			Structure: &NodeSnapshotStructure{Inbounds: []*Inbound{{Id: 1}, {Id: 2}}, Attachments: []*NodeSnapshotAttachment{{InboundId: 1}, {InboundId: 2}, {InboundId: 3}}},
			Clients:   []*NodeClientTraffic{{Id: 1}, {Id: 2}, {Id: 3}},
		}}}},
		{"string list map at limit", &Envelope{Success: true, Obj: &Envelope_StringListMap{StringListMap: &StringListMap{
			Entries: map[string]*StringList{"a": {Values: []string{"1"}}, "b": {Values: []string{"2"}}},
		}}}},
		{"descendants at limit", &Envelope{Success: true, Obj: &Envelope_Descendants{Descendants: &NodeSummaryList{Items: []*NodeSummary{{Guid: "1"}, {Guid: "2"}}}}}},
		{"host groups at limit", &Envelope{Success: true, Obj: &Envelope_HostGroups{HostGroups: &HostGroupList{Items: []*HostGroup{{GroupId: "1"}, {GroupId: "2"}}}}}},
		{"client ips at limit", &Envelope{Success: true, Obj: &Envelope_InboundClientIps{InboundClientIps: &InboundClientIpsList{Items: []*InboundClientIps{{Id: 1}, {Id: 2}}}}}},
	}
	for _, tc := range okCases {
		t.Run("ok_"+tc.name, func(t *testing.T) {
			if _, err := UnmarshalEnvelopeBounded(mustMarshal(tc.env), limits); err != nil {
				t.Fatalf("unexpected error at exact limit: %v", err)
			}
		})
	}

	failCases := []struct {
		name string
		raw  []byte
	}{
		{"inbounds over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_Inbounds{Inbounds: &InboundList{Items: []*Inbound{{Id: 1}, {Id: 2}, {Id: 3}}}}})},
		{"catalog over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_InboundCatalog{InboundCatalog: &RemoteInboundOptionList{Items: []*RemoteInboundOption{{Id: 1}, {Id: 2}, {Id: 3}}}}})},
		{"snapshot clients over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{Clients: []*NodeClientTraffic{{Id: 1}, {Id: 2}, {Id: 3}, {Id: 4}}}}})},
		{"snapshot structure inbounds over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{Structure: &NodeSnapshotStructure{Inbounds: []*Inbound{{Id: 1}, {Id: 2}, {Id: 3}}}}}})},
		{"snapshot attachments over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{Structure: &NodeSnapshotStructure{Attachments: []*NodeSnapshotAttachment{{InboundId: 1}, {InboundId: 2}, {InboundId: 3}, {InboundId: 4}}}}}})},
		{"string list over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_StringList{StringList: &StringList{Values: []string{"a", "b", "c"}}}})},
		{"string list map keys over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_StringListMap{StringListMap: &StringListMap{Entries: map[string]*StringList{"a": {}, "b": {}, "c": {}}}}})},
		{"string list map values over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_StringListMap{StringListMap: &StringListMap{Entries: map[string]*StringList{"a": {Values: []string{"1", "2", "3"}}}}}})},
		{"last online map over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_LastOnlineMap{LastOnlineMap: &LastOnlineMap{Entries: map[string]int64{"a": 1, "b": 2, "c": 3}}}})},
		{"client ips over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_InboundClientIps{InboundClientIps: &InboundClientIpsList{Items: []*InboundClientIps{{Id: 1}, {Id: 2}, {Id: 3}}}}})},
		{"client ips by guid over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_ClientIpsByGuid{ClientIpsByGuid: &ClientIpsByGuidMap{ByGuid: map[string]*EmailClientIpsMap{"g1": {ByEmail: map[string]*ClientIpEntryList{"e1": {Entries: []*ClientIpEntry{{Ip: "1.1.1.1"}, {Ip: "2.2.2.2"}, {Ip: "3.3.3.3"}}}}}}}}})},
		{"descendants over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_Descendants{Descendants: &NodeSummaryList{Items: []*NodeSummary{{Guid: "1"}, {Guid: "2"}, {Guid: "3"}}}}})},
		{"host groups over limit", mustMarshal(&Envelope{Success: true, Obj: &Envelope_HostGroups{HostGroups: &HostGroupList{Items: []*HostGroup{{GroupId: "1"}, {GroupId: "2"}, {GroupId: "3"}}}}})},
		{"truncated frame", mustMarshal(&Envelope{Success: true, Msg: "truncated payload"})[:4]},
		{"malformed tag", []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}},
	}
	for _, tc := range failCases {
		t.Run("fail_"+tc.name, func(t *testing.T) {
			if _, err := UnmarshalEnvelopeBounded(tc.raw, limits); err == nil {
				t.Fatalf("expected bounded rejection for %s", tc.name)
			}
		})
	}
}

func TestValidateRepeatedAndPackedInt64Count(t *testing.T) {
	req := &BulkResetTrafficRequest{Emails: []string{"a", "b", "c"}}
	raw, err := proto.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateRepeatedCount(raw, 1, 3); err != nil {
		t.Fatalf("ValidateRepeatedCount at limit: %v", err)
	}
	if err := ValidateRepeatedCount(raw, 1, 2); err == nil {
		t.Fatal("ValidateRepeatedCount over limit should fail")
	}

	packed, err := proto.Marshal(&ClientDetachRequest{InboundIds: []int64{10, 20, 30}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePackedInt64Count(packed, 1, 3); err != nil {
		t.Fatalf("ValidatePackedInt64Count packed at limit: %v", err)
	}
	if err := ValidatePackedInt64Count(packed, 1, 2); err == nil {
		t.Fatal("ValidatePackedInt64Count packed over limit should fail")
	}

	var unpacked []byte
	for _, v := range []uint64{10, 20, 30} {
		unpacked = protowire.AppendTag(unpacked, 1, protowire.VarintType)
		unpacked = protowire.AppendVarint(unpacked, v)
	}
	if err := ValidatePackedInt64Count(unpacked, 1, 3); err != nil {
		t.Fatalf("ValidatePackedInt64Count unpacked at limit: %v", err)
	}
	if err := ValidatePackedInt64Count(unpacked, 1, 2); err == nil {
		t.Fatal("ValidatePackedInt64Count unpacked over limit should fail")
	}
}

func TestEnvelopeRejectsAggregateInboundStats(t *testing.T) {
	limits := DefaultEnvelopeLimits
	limits.MaxSnapshotClients = 3
	first := &Inbound{Id: 1, ClientStats: []*ClientTraffic{{}, {}}}
	second := &Inbound{Id: 2, ClientStats: []*ClientTraffic{{}, {}}}
	testCases := map[string]*Envelope{
		"list": {Obj: &Envelope_Inbounds{Inbounds: &InboundList{Items: []*Inbound{first, second}}}},
		"snapshot": {Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
			Structure: &NodeSnapshotStructure{Inbounds: []*Inbound{first, second}},
		}}},
		"singular": {Obj: &Envelope_Inbound{Inbound: &Inbound{ClientStats: []*ClientTraffic{{}, {}, {}, {}}}}},
	}
	for name, env := range testCases {
		t.Run(name, func(t *testing.T) {
			raw, err := proto.Marshal(env)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = UnmarshalEnvelopeBounded(raw, limits); !errors.Is(err, ErrListTooLong) {
				t.Fatalf("over-limit aggregate: %v", err)
			}
		})
	}
}

func TestEnvelopeSnapshotDiscardsNestedTrafficBeforeAllocation(t *testing.T) {
	limits := DefaultEnvelopeLimits
	limits.MaxSnapshotClients = 128
	rawWithStats := func(n int) []byte {
		t.Helper()
		stats := make([]*ClientTraffic, n)
		for i := range stats {
			stats[i] = &ClientTraffic{Email: "legacy@example.test"}
		}
		env := &Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
			Structure: &NodeSnapshotStructure{Inbounds: []*Inbound{
				{Id: 1, ClientStats: stats, ClientStatsPresent: true},
			}},
			Clients: []*NodeClientTraffic{{Id: 2, Up: 9007199254740993}},
		}}}
		raw, err := proto.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	measure := func(raw []byte) float64 {
		return testing.AllocsPerRun(5, func() {
			env, err := UnmarshalEnvelopeBounded(raw, limits)
			if err != nil {
				t.Fatal(err)
			}
			snapshot := env.GetTrafficSnapshot()
			if snapshot.Structure.Inbounds[0].Id != 1 || snapshot.Clients[0].Up != 9007199254740993 ||
				snapshot.Structure.Inbounds[0].ClientStats != nil || snapshot.Structure.Inbounds[0].ClientStatsPresent {
				t.Fatal("wire decoder materialized redundant statistics or lost canonical data")
			}
		})
	}
	small, large := measure(rawWithStats(1)), measure(rawWithStats(128))
	if large > small+2 {
		t.Fatalf("allocations grew with ignored statistics: small=%g large=%g", small, large)
	}
}

func TestEnvelopeNestedCollectionBudgets(t *testing.T) {
	limits := DefaultEnvelopeLimits
	limits.MaxMapValues = 3
	marshal := func(msg proto.Message) []byte {
		t.Helper()
		body, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	for name, obj := range map[string]*Envelope{
		"host groups": {Obj: &Envelope_HostGroups{HostGroups: &HostGroupList{Items: []*HostGroup{
			{Hosts: []string{"a", "b"}}, {InboundIds: []int64{1, 2}},
		}}}},
		"client apply": {Obj: &Envelope_ClientApply{ClientApply: &ClientNodeApplyResponse{
			NodeResults: []*ClientNodeApplyOutcome{{}, {}, {}, {}},
		}}},
		"status metrics": {Obj: &Envelope_ServerStatus{ServerStatus: &ServerStatusResponse{Status: &ServerStatus{
			UnavailableMetrics: []string{"a", "b"}, Loads: []float64{1, 2},
		}}}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := UnmarshalEnvelopeBounded(marshal(obj), limits); !errors.Is(err, ErrListTooLong) {
				t.Fatalf("aggregate collection error = %v", err)
			}
		})
	}
	client := &ClientUpdateRequest{Client: &Client{
		AllowedIps:        &StringList{Values: []string{"a"}},
		WireguardDevices:  &WireguardDeviceList{Items: []*WireguardDevice{{AllowedIps: []string{"b"}}}},
		ClientHostRuleIds: &Int64List{Values: []int64{1}},
	}}
	raw := marshal(client)
	if err := ValidateClientRequestBounds(raw, 4); err != nil {
		t.Fatalf("request at limit: %v", err)
	}
	if err := ValidateClientRequestBounds(raw, 3); !errors.Is(err, ErrListTooLong) {
		t.Fatalf("request over limit: %v", err)
	}
	proof := &InboundMovePeerRequest{
		Stage:  []byte("opaque stage bytes"),
		Rebind: &InboundMoveRebindProof{Required: []string{"first", "second"}},
	}
	if err := ValidateMoveRebindBounds(marshal(proof), 2); err != nil {
		t.Fatalf("move proof at limit: %v", err)
	}
	if err := ValidateMoveRebindBounds(marshal(proof), 1); !errors.Is(err, ErrListTooLong) {
		t.Fatalf("move proof over limit: %v", err)
	}
}

func TestEnvelopeRejectsDuplicateCollectionContainers(t *testing.T) {
	limits := DefaultEnvelopeLimits
	limits.MaxSnapshotClients = 1
	list, err := proto.Marshal(&Envelope{Obj: &Envelope_Inbounds{Inbounds: &InboundList{Items: []*Inbound{{Id: 1}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalEnvelopeBounded(append(list, list...), limits); !errors.Is(err, errDuplicateContainer) {
		t.Fatalf("duplicate envelope object: %v", err)
	}
	structure, err := proto.Marshal(&NodeSnapshotStructure{Attachments: []*NodeSnapshotAttachment{{InboundId: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	var snapshot []byte
	for range 2 {
		snapshot = protowire.AppendTag(snapshot, 4, protowire.BytesType)
		snapshot = protowire.AppendBytes(snapshot, structure)
	}
	envelope := protowire.AppendTag(nil, 10, protowire.BytesType)
	envelope = protowire.AppendBytes(envelope, snapshot)
	if _, err := UnmarshalEnvelopeBounded(envelope, limits); !errors.Is(err, errDuplicateContainer) {
		t.Fatalf("duplicate snapshot structure: %v", err)
	}
}

func TestUnmarshalEnvelopeBoundedSnapshotInboundRefsAndSingularStats(t *testing.T) {
	limits := DefaultEnvelopeLimits
	limits.MaxSnapshotInboundRefs = 2
	marshal := func(env *Envelope) []byte {
		t.Helper()
		b, err := proto.Marshal(env)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	atLimit := &Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
		Version: 1,
		Structure: &NodeSnapshotStructure{
			InboundRefsPresent: true,
			InboundRefs: []*NodeSnapshotInboundRef{
				{Id: 1, Token: "aa"},
				{Id: 2, Token: "bb"},
			},
		},
	}}}
	if _, err := UnmarshalEnvelopeBounded(marshal(atLimit), limits); err != nil {
		t.Fatalf("inboundRefs at limit rejected: %v", err)
	}
	overLimit := &Envelope{Success: true, Obj: &Envelope_TrafficSnapshot{TrafficSnapshot: &NodeTrafficSnapshotV1{
		Version: 1,
		Structure: &NodeSnapshotStructure{
			InboundRefsPresent: true,
			InboundRefs: []*NodeSnapshotInboundRef{
				{Id: 1, Token: "aa"},
				{Id: 2, Token: "bb"},
				{Id: 3, Token: "cc"},
			},
		},
	}}}
	if _, err := UnmarshalEnvelopeBounded(marshal(overLimit), limits); !errors.Is(err, ErrListTooLong) {
		t.Fatalf("inboundRefs over limit err = %v, want ErrListTooLong", err)
	}

	withoutStats := marshal(&Envelope{Success: true, Obj: &Envelope_Inbound{Inbound: &Inbound{Id: 7, Tag: "in-7"}}})
	if HasSingularInboundStats(withoutStats) {
		t.Fatal("HasSingularInboundStats reported true for inbound without client_stats")
	}
	withStats := marshal(&Envelope{Success: true, Obj: &Envelope_Inbound{Inbound: &Inbound{
		Id: 7, Tag: "in-7", ClientStatsPresent: true, ClientStats: []*ClientTraffic{{Id: 1, Email: "a@x"}},
	}}})
	if !HasSingularInboundStats(withStats) {
		t.Fatal("HasSingularInboundStats missed client_stats on singular inbound")
	}
}
