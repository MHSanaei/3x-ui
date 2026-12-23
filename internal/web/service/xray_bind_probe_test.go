package service

import (
	"net"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	unavailableCongestionStream = `{"network":"tcp","sockopt":{"v6only":true,"tcpCongestion":"xui-no-such-congestion"}}`
	unavailableUDPOptionStream  = `{"network":"kcp","sockopt":{"v6only":true,"customSockopt":[{"network":"udp","level":"9999","opt":"9999","type":"int","value":"1"}]}}`
)

func TestV6OnlyPairConflictsSupported(t *testing.T) {
	cases := []struct {
		name, v6Stream, v4Stream, v6Listen string
		transport                          transportBits
	}{
		{"tcp ipv6 wildcard", `{"network":"tcp","sockopt":{"v6only":true}}`, `{"network":"tcp"}`, "::", transportTCP},
		{"tcp form spelling", `{"network":"tcp","sockopt":{"V6Only":true}}`, `{"network":"tcp"}`, "0.0.0.0", transportTCP},
		{"tcp absent listen", `{"network":"tcp","sockopt":{"v6only":true}}`, `{"network":"tcp"}`, "", transportTCP},
		{"udp ipv6 wildcard", `{"network":"kcp","sockopt":{"v6only":true}}`, `{"network":"kcp"}`, "::", transportUDP},
		{"udp form spelling", `{"network":"kcp","sockopt":{"V6Only":true}}`, `{"network":"kcp"}`, "0.0.0.0", transportUDP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := effectiveV6Only([]byte(tc.v6Stream), tc.v6Listen, tc.transport); err != nil {
				t.Skipf("core cannot make sockopt.v6only effective on this host: %v", err)
			}
			inbounds := `{"tag":"v6","listen":` + strconv.Quote(tc.v6Listen) + `,"port":65101,"protocol":"vless","streamSettings":` + tc.v6Stream + `},` +
				`{"tag":"v4","listen":"127.0.0.1","port":65101,"protocol":"vless","streamSettings":` + tc.v4Stream + `}`
			if got := v6OnlyPairConflicts(configFromInbounds(t, inbounds)); len(got) != 0 {
				t.Fatalf("pair conflicts = %v, want none", got)
			}
		})
	}
}

func TestV6OnlyPairConflictsRefusesIneffective(t *testing.T) {
	cases := []struct {
		name, v6Stream, v6Listen, transport string
		bits                                transportBits
	}{
		{"tcp unavailable congestion", unavailableCongestionStream, "::", "tcp", transportTCP},
		{"tcp unavailable congestion form spelling", strings.ReplaceAll(unavailableCongestionStream, "v6only", "V6Only"), "0.0.0.0", "tcp", transportTCP},
		{"udp unavailable custom option", unavailableUDPOptionStream, "::", "udp", transportUDP},
		{"udp unavailable custom option form spelling", strings.ReplaceAll(unavailableUDPOptionStream, "v6only", "V6Only"), "0.0.0.0", "udp", transportUDP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := effectiveV6Only([]byte(tc.v6Stream), tc.v6Listen, tc.bits); err == nil {
				t.Skipf("core makes sockopt.v6only effective despite the failing option on %s", runtime.GOOS)
			}
			v4Stream := `{"network":"tcp"}`
			if tc.bits == transportUDP {
				v4Stream = `{"network":"kcp"}`
			}
			inbounds := `{"tag":"v6","listen":` + strconv.Quote(tc.v6Listen) + `,"port":65102,"protocol":"vless","streamSettings":` + tc.v6Stream + `},` +
				`{"tag":"v4","listen":"127.0.0.1","port":65102,"protocol":"vless","streamSettings":` + v4Stream + `}`
			got := v6OnlyPairConflicts(configFromInbounds(t, inbounds))
			if len(got) != 1 {
				t.Fatalf("pair conflicts = %v, want one refusal", got)
			}
			msg := got[0].String()
			for _, want := range []string{`inbound "v6"`, `"v4"`, "65102", "(" + tc.transport + ")", "sockopt.v6only", "not effective"} {
				if !strings.Contains(msg, want) {
					t.Fatalf("conflict message %q missing %q", msg, want)
				}
			}
		})
	}
}

func TestV6OnlyPairConflictsLeavesIsolatedAndUnrelatedAlone(t *testing.T) {
	cases := []struct {
		name     string
		inbounds string
	}{
		{
			"isolated ineffective v6only inbound",
			`{"tag":"v6","listen":"::","port":65103,"protocol":"vless","streamSettings":` + unavailableCongestionStream + `}`,
		},
		{
			"same port but different transports",
			`{"tag":"v6","listen":"::","port":65104,"protocol":"vless","streamSettings":` + unavailableCongestionStream + `},
			 {"tag":"v4","listen":"127.0.0.1","port":65104,"protocol":"vless","streamSettings":{"network":"kcp"}}`,
		},
		{
			"same transports but different ports",
			`{"tag":"v6","listen":"::","port":65105,"protocol":"vless","streamSettings":` + unavailableCongestionStream + `},
			 {"tag":"v4","listen":"127.0.0.1","port":65106,"protocol":"vless","streamSettings":{"network":"tcp"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := v6OnlyPairConflicts(configFromInbounds(t, tc.inbounds)); len(got) != 0 {
				t.Fatalf("pair conflicts = %v, want none", got)
			}
		})
	}
}

func TestUnbindableSocketsUsesCoreSocketOptionsForV6Only(t *testing.T) {
	holder := func(t *testing.T, bits transportBits) int {
		t.Helper()
		if bits == transportUDP {
			conn, err := net.ListenPacket("udp4", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			return conn.LocalAddr().(*net.UDPAddr).Port
		}
		ln, err := net.Listen("tcp4", "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln.Addr().(*net.TCPAddr).Port
	}
	inbound := func(tag, listen string, port int, stream string) string {
		return `{"tag":"` + tag + `","listen":"` + listen + `","port":` + strconv.Itoa(port) +
			`,"protocol":"vless","settings":{"clients":[]},"streamSettings":` + stream + `}`
	}
	cases := []struct {
		name, stream, listen string
		bits                 transportBits
		want                 string
		supported            bool
		sharingV6Only        bool
	}{
		{
			"supported tcp v6only beside a fresh ipv4 holder",
			`{"network":"tcp","sockopt":{"v6only":true}}`, "::", transportTCP, "", true, false,
		},
		{
			"supported tcp form v6only beside a fresh ipv4 holder",
			`{"network":"tcp","sockopt":{"V6Only":true}}`, "0.0.0.0", transportTCP, "", true, false,
		},
		{
			"supported udp v6only beside a fresh ipv4 holder",
			`{"network":"kcp","sockopt":{"v6only":true}}`, "::", transportUDP, "", true, false,
		},
		{
			"supported udp form v6only beside a fresh ipv4 holder",
			`{"network":"kcp","sockopt":{"V6Only":true}}`, "", transportUDP, "", true, false,
		},
		{
			"unavailable congestion cannot hide the ipv4 holder",
			unavailableCongestionStream, "::", transportTCP,
			"another process holds it", false, false,
		},
		{
			"unavailable congestion form spelling cannot hide the ipv4 holder",
			strings.ReplaceAll(unavailableCongestionStream, "v6only", "V6Only"), "0.0.0.0", transportTCP,
			"another process holds it", false, false,
		},
		{
			"unavailable udp option cannot hide the ipv4 holder",
			unavailableUDPOptionStream, "::", transportUDP,
			"another process holds it", false, false,
		},
		{
			"unavailable udp option form spelling cannot hide the ipv4 holder",
			strings.ReplaceAll(unavailableUDPOptionStream, "v6only", "V6Only"), "0.0.0.0", transportUDP,
			"another process holds it", false, false,
		},
		{
			"bind success beside a v6only socket still requires the effective flag",
			unavailableCongestionStream, "0.0.0.0", transportTCP,
			"sockopt.v6only is not effective", false, true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			effectiveErr := effectiveV6Only([]byte(tc.stream), tc.listen, tc.bits)
			if tc.supported && effectiveErr != nil {
				t.Skipf("host core cannot make sockopt.v6only effective: %v", effectiveErr)
			}
			if !tc.supported && effectiveErr == nil {
				t.Skipf("host core makes sockopt.v6only effective despite the failing option on %s", runtime.GOOS)
			}
			port := holder(t, tc.bits)
			if tc.sharingV6Only {
				sockopt, err := coreInboundSocketConfig([]byte(`{"network":"tcp","sockopt":{"v6only":true}}`))
				if err != nil {
					t.Fatal(err)
				}
				socket, err := openCoreProbeSocket(t.Context(), "::", port, transportTCP, sockopt)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = socket.Close() })
			}
			wanted := configFromInbounds(t, inbound("v6", tc.listen, port, tc.stream))
			var got string
			for _, conflict := range unbindableSockets(wanted, nil) {
				got += conflict.String()
			}
			want := ""
			if tc.want != "" {
				want = `inbound "v6" cannot bind *:` + strconv.Itoa(port) + ` (` + transportName(tc.bits) + `): ` + tc.want
			}
			if got != want {
				t.Fatalf("conflicts = %q, want %q", got, want)
			}
		})
	}
}

func transportName(bits transportBits) string {
	if bits == transportUDP {
		return "udp"
	}
	return "tcp"
}

func TestRestartKeepsTheCoreWhenV6OnlyPairCannotTakeEffect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "::", transportTCP); err == nil {
		t.Skipf("host core makes sockopt.v6only effective despite the failing option on %s", runtime.GOOS)
	}
	inbound, before := setupDepletionCoreFixture(t, "v6only-pair@fixture")
	db := database.GetDB()
	if err := db.Model(inbound).Updates(map[string]any{
		"listen":          "::",
		"stream_settings": unavailableCongestionStream,
	}).Error; err != nil {
		t.Fatal(err)
	}
	seedInboundConflict(t, "v4-pair", "127.0.0.1", inbound.Port, model.VLESS,
		`{"network":"tcp"}`, `{"clients":[],"decryption":"none"}`)

	err := new(XrayService).RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") ||
		!strings.Contains(err.Error(), "sockopt.v6only") || !strings.Contains(err.Error(), strconv.Itoa(inbound.Port)) {
		t.Fatalf("restart error = %v, want a v6only refusal naming port %d", err, inbound.Port)
	}
	if XrayProcess() != before || !before.IsRunning() {
		t.Fatal("the healthy previous core was replaced by a sharing config without effective v6only")
	}
}
