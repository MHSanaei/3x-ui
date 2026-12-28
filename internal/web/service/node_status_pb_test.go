package service

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
)

func TestServerStatusProtoRoundTripAndTelemetryParity(t *testing.T) {
	avail := uint64(4 << 30)
	age := int64(250)
	full := &Status{
		NetworkInterface: &NetworkTrafficSelection{
			Mode:      "manual",
			Name:      "eth0",
			Available: true,
			Error:     "",
		},
		ResourceScope:      "",
		UnavailableMetrics: []string{"udpCount"},
		SampleAgeMillis:    &age,
		Cpu:                37.5,
		CpuCores:           4,
		LogicalPro:         8,
		CpuSpeedMhz:        2400.25,
		PanelVersion:       "3.9.0",
		PanelGuid:          "node-guid-123",
		Uptime:             86400,
		Loads:              []float64{0.5, 1.25, 2.0},
		TcpCount:           42,
		UdpCount:           7,
	}
	full.Mem.Current = 2 << 30
	full.Mem.Total = 8 << 30
	full.Mem.Available = &avail
	full.Swap.Current = 128 << 20
	full.Swap.Total = 1 << 30
	full.Disk.Current = 10 << 30
	full.Disk.Total = 100 << 30
	full.DiskIO.Read = 1000
	full.DiskIO.Write = 2000
	full.DiskTraffic.Read = 3000
	full.DiskTraffic.Write = 4000
	full.Xray.State = Running
	full.Xray.ErrorMsg = ""
	full.Xray.Version = "25.10.31"
	full.AmneziaWG.Configured = true
	full.AmneziaWG.Running = true
	full.NetIO.Up = 123456
	full.NetIO.Down = 654321
	full.NetIO.PktUp = 100
	full.NetIO.PktDown = 200
	full.NetTraffic.Sent = 999999
	full.NetTraffic.Recv = 888888
	full.NetTraffic.PktSent = 300
	full.NetTraffic.PktRecv = 400
	full.PublicIP.IPv4 = "203.0.113.10"
	full.PublicIP.IPv6 = "2001:db8::1"
	full.AppStats.Threads = 16
	full.AppStats.Mem = 64 << 20
	full.AppStats.Uptime = 3600

	pb := ServerStatusToProto(full)
	wire, err := proto.Marshal(pb)
	if err != nil {
		t.Fatal(err)
	}
	var decoded nodepb.ServerStatus
	if err := proto.Unmarshal(wire, &decoded); err != nil {
		t.Fatal(err)
	}
	roundTripped := ServerStatusFromProto(&decoded)
	if !reflect.DeepEqual(roundTripped, full) {
		t.Fatalf("ServerStatus round-trip mismatch:\ngot:  %+v\nwant: %+v", roundTripped, full)
	}

	now := time.Unix(1700000000, 0)
	cases := []struct {
		name   string
		mutate func(*Status)
	}{
		{"normal full status", func(*Status) {}},
		{"container scope hides physical cores", func(s *Status) { s.ResourceScope = "cgroup" }},
		{"speeds of counters that went back", func(s *Status) { s.NetIO.Up, s.NetIO.Down = math.MaxUint64, maxNodeReading }},
		{"unavailable cpu and net", func(s *Status) { s.UnavailableMetrics = []string{"cpu", "netUp", "loads"} }},
		{"cpu over 100 clamped to nil", func(s *Status) { s.Cpu = 140 }},
		{"mem used exceeds total clears mem", func(s *Status) { s.Mem.Current = s.Mem.Total + 1 }},
		{"mem available exceeds total clears available only", func(s *Status) { v := s.Mem.Total + 1; s.Mem.Available = &v }},
		{"huge sample age clamped", func(s *Status) { v := int64(999999); s.SampleAgeMillis = &v }},
		{"negative sample age clamped", func(s *Status) { v := int64(-50); s.SampleAgeMillis = &v }},
		{"nil sample age and short loads", func(s *Status) { s.SampleAgeMillis = nil; s.Loads = []float64{0.4} }},
		{"zero cores and negative tcp", func(s *Status) { s.CpuCores = 0; s.LogicalPro = 0; s.TcpCount = -1 }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := *full
			if full.Mem.Available != nil {
				v := *full.Mem.Available
				st.Mem.Available = &v
			}
			if full.SampleAgeMillis != nil {
				v := *full.SampleAgeMillis
				st.SampleAgeMillis = &v
			}
			st.UnavailableMetrics = append([]string(nil), full.UnavailableMetrics...)
			st.Loads = append([]float64(nil), full.Loads...)
			tc.mutate(&st)

			rawJSON, err := json.Marshal(&st)
			if err != nil {
				t.Fatal(err)
			}
			var jsonMetrics nodeStatusMetrics
			if err := json.Unmarshal(rawJSON, &jsonMetrics); err != nil {
				t.Fatal(err)
			}
			wantTelemetry := jsonMetrics.telemetry(now)
			gotTelemetry := serverStatusTelemetryFromProto(ServerStatusToProto(&st), now)
			if !reflect.DeepEqual(gotTelemetry, wantTelemetry) {
				t.Fatalf("telemetry mismatch:\ngot:  %+v\nwant: %+v", gotTelemetry, wantTelemetry)
			}
		})
	}

	// Protobuf must also reject non-finite floats (NaN/Inf) that JSON cannot represent.
	bad := ServerStatusToProto(full)
	bad.Cpu = math.NaN()
	bad.Loads = []float64{math.Inf(1), math.Inf(-1), 0.25}
	gotBad := serverStatusTelemetryFromProto(bad, now)
	if gotBad.CpuPct != nil || gotBad.Load1 != nil || gotBad.Load5 != nil || gotBad.Load15 == nil || *gotBad.Load15 != 0.25 {
		t.Fatalf("non-finite metrics not filtered cleanly: %+v", gotBad)
	}
}
