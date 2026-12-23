package service

import (
	"errors"
	"net"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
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
		{"tcp acceptProxyProtocol", `{"network":"tcp","sockopt":{"v6only":true,"acceptProxyProtocol":true}}`, `{"network":"tcp"}`, "::", transportTCP},
		{"tcp form acceptProxyProtocol", `{"network":"tcp","sockopt":{"V6Only":true,"acceptProxyProtocol":true}}`, `{"network":"tcp"}`, "0.0.0.0", transportTCP},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ipv6WildcardAvailable(tc.transport) {
				t.Skipf("host has no usable IPv6 %s wildcard support", transportName(tc.transport))
			}
			if err := effectiveV6Only([]byte(tc.v6Stream), tc.v6Listen, tc.transport); err != nil {
				t.Skipf("core cannot make sockopt.v6only effective on this host: %v", err)
			}
			inbounds := `{"tag":"v6","listen":` + strconv.Quote(tc.v6Listen) + `,"port":65101,"protocol":"vless","streamSettings":` + tc.v6Stream + `},` +
				`{"tag":"v4","listen":"127.0.0.1","port":65101,"protocol":"vless","streamSettings":` + tc.v4Stream + `}`
			if got := v6OnlyPairConflicts(configFromInbounds(t, inbounds), nil); len(got) != 0 {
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
			if !ipv6WildcardAvailable(tc.bits) {
				t.Skipf("host has no usable IPv6 %s wildcard support", transportName(tc.bits))
			}
			if err := effectiveV6Only([]byte(tc.v6Stream), tc.v6Listen, tc.bits); err == nil {
				t.Skipf("core makes sockopt.v6only effective despite the failing option on %s", runtime.GOOS)
			}
			v4Stream := `{"network":"tcp"}`
			if tc.bits == transportUDP {
				v4Stream = `{"network":"kcp"}`
			}
			inbounds := `{"tag":"v6","listen":` + strconv.Quote(tc.v6Listen) + `,"port":65102,"protocol":"vless","streamSettings":` + tc.v6Stream + `},` +
				`{"tag":"v4","listen":"127.0.0.1","port":65102,"protocol":"vless","streamSettings":` + v4Stream + `}`
			got := v6OnlyPairConflicts(configFromInbounds(t, inbounds), nil)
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
			if got := v6OnlyPairConflicts(configFromInbounds(t, tc.inbounds), nil); len(got) != 0 {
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
			"supported tcp v6only with acceptProxyProtocol beside a fresh ipv4 holder",
			`{"network":"tcp","sockopt":{"v6only":true,"acceptProxyProtocol":true}}`, "::", transportTCP, "", true, false,
		},
		{
			"supported tcp form v6only with acceptProxyProtocol beside a fresh ipv4 holder",
			`{"network":"tcp","sockopt":{"V6Only":true,"acceptProxyProtocol":true}}`, "0.0.0.0", transportTCP, "", true, false,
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
			"sockopt.v6only is not effective: another process holds it", false, true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !ipv6WildcardAvailable(tc.bits) {
				t.Skipf("host has no usable IPv6 %s wildcard support", transportName(tc.bits))
			}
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
				// Newer kernels refuse the dual-stack bind itself here, which is as good a refusal.
				release, _, err := openSocket(t, net.ListenConfig{Control: coreListenControl}, "tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
				if errors.Is(err, syscall.EADDRINUSE) {
					tc.want = "another process holds it"
				} else if err != nil {
					t.Fatal(err)
				} else {
					release()
				}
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

// effectiveV6Only asks the probe about bare stream settings.
func effectiveV6Only(streamSettings []byte, listen string, transport transportBits) error {
	return probeV6Only(&xray.InboundConfig{
		Listen: []byte(strconv.Quote(listen)), StreamSettings: streamSettings,
	}, 0, transport)
}

func ipv6WildcardAvailable(transport transportBits) bool {
	if transport == transportUDP {
		conn, err := net.ListenPacket("udp6", "[::]:0")
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
	ln, err := net.Listen("tcp6", "[::]:0")
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

func TestCoreInboundSocketConfigRejectsMalformedAndNullCustomSockopt(t *testing.T) {
	for _, tc := range []struct {
		name, stream, wantErr string
	}{
		{"malformed json", `{"network":"tcp","sockopt":`, "unexpected end"},
		{"null custom sockopt entry", `{"network":"tcp","sockopt":{"v6only":true,"customSockopt":[null]}}`, "null entry"},
		{"null among custom sockopt entries", `{"network":"tcp","sockopt":{"V6Only":true,"customSockopt":[{},null]}}`, "null entry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sockopt, err := coreInboundSocketConfig([]byte(tc.stream))
			if err == nil || sockopt != nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("coreInboundSocketConfig = (%v, %v), want nil and error containing %q", sockopt, err, tc.wantErr)
			}
		})
	}
	sockopt, err := coreInboundSocketConfig([]byte(`{"network":"tcp","sockopt":{"V6Only":true,"acceptProxyProtocol":true}}`))
	if err != nil || sockopt == nil || !sockopt.V6Only || !sockopt.AcceptProxyProtocol {
		t.Fatalf("valid sockopt = (%v, %v), want V6Only and AcceptProxyProtocol retained", sockopt, err)
	}
}

func TestMalformedV6OnlySockoptRefusesWithoutPanic(t *testing.T) {
	malformed := `{"network":"tcp","sockopt":{"v6only":true,"customSockopt":[null]}}`
	isolated := configFromInbounds(t, `{"tag":"v6","listen":"::","port":65121,"protocol":"vless","streamSettings":`+malformed+`}`)
	conflicts := unbindableSockets(isolated, nil)
	if len(conflicts) != 1 || !strings.Contains(conflicts[0].String(), "sockopt.v6only") ||
		!strings.Contains(conflicts[0].String(), "cannot be built") {
		t.Fatalf("unbindableSockets = %v, want one sockopt build refusal", conflicts)
	}
	pair := configFromInbounds(t, `{"tag":"v6","listen":"::","port":65122,"protocol":"vless","streamSettings":`+malformed+`},`+
		`{"tag":"v4","listen":"127.0.0.1","port":65122,"protocol":"vless","streamSettings":{"network":"tcp"}}`)
	pairConflicts := v6OnlyPairConflicts(pair, nil)
	if len(pairConflicts) != 1 || !strings.Contains(pairConflicts[0].String(), "sockopt.v6only") {
		t.Fatalf("v6OnlyPairConflicts = %v, want one sockopt refusal", pairConflicts)
	}
}

func TestUnbindableSocketsV6OnlyRunningExemptionChecksChangedOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SO_REUSEPORT sharing semantics")
	}
	if !ipv6WildcardAvailable(transportTCP) {
		t.Skip("host has no usable IPv6 wildcard support")
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "::", transportTCP); err == nil {
		t.Skip("unavailable congestion option is effective on this host")
	}
	port := heldBeside(t, "tcp4", "tcp6", "::")
	healthy := `{"network":"tcp","sockopt":{"v6only":true}}`
	inbound := func(stream string) string {
		return `{"tag":"v6","listen":"::","port":` + strconv.Itoa(port) + `,"protocol":"vless","streamSettings":` + stream + `}`
	}
	running := configFromInbounds(t, inbound(healthy))
	changed := configFromInbounds(t, inbound(unavailableCongestionStream))
	got := unbindableSockets(changed, running)
	if len(got) != 1 || !strings.Contains(got[0].String(), "sockopt.v6only") ||
		!strings.Contains(got[0].String(), "not effective") || !strings.Contains(got[0].String(), strconv.Itoa(port)) {
		t.Fatalf("changed running V6Only options conflict = %v, want refusal naming sockopt.v6only and port %d", got, port)
	}
	if same := unbindableSockets(running, running); len(same) != 0 {
		t.Fatalf("identical running V6Only socket exemption = %v, want none", same)
	}
}

func TestUnbindableSocketsToleratesIneffectiveV6OnlyOnIsolatedPort(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SO_REUSEPORT sharing semantics")
	}
	if !ipv6WildcardAvailable(transportTCP) {
		t.Skip("host has no usable IPv6 wildcard support")
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "::", transportTCP); err == nil {
		t.Skip("unavailable congestion option is effective on this host")
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	for _, listen := range []string{"::", "0.0.0.0"} {
		t.Run("listen="+listen, func(t *testing.T) {
			cfg := configFromInbounds(t, `{"tag":"v6","listen":"`+listen+`","port":`+strconv.Itoa(port)+
				`,"protocol":"vless","streamSettings":`+unavailableCongestionStream+`}`)
			if got := unbindableSockets(cfg, nil); len(got) != 0 {
				t.Fatalf("isolated ineffective v6only conflicts = %v, want tolerated", got)
			}
		})
	}
}

func TestRestartKeepsHealthyCoreWhenV6OnlySockoptMalformed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake core is a shell script")
	}
	inbound, before := setupDepletionCoreFixture(t, "v6only-malformed@fixture")
	malformed := `{"network":"tcp","sockopt":{"v6only":true,"customSockopt":[null]}}`
	if err := database.GetDB().Model(inbound).Updates(map[string]any{
		"listen":          "::",
		"stream_settings": malformed,
	}).Error; err != nil {
		t.Fatal(err)
	}
	err := new(XrayService).RestartXray(false)
	if err == nil || !strings.Contains(err.Error(), "config refused") ||
		!strings.Contains(err.Error(), "sockopt.v6only") || !strings.Contains(err.Error(), strconv.Itoa(inbound.Port)) {
		t.Fatalf("restart error = %v, want a safe sockopt refusal naming port %d", err, inbound.Port)
	}
	if XrayProcess() != before || !before.IsRunning() {
		t.Fatal("the healthy previous core was replaced by a malformed sockopt candidate")
	}
}

func TestAcceptProxyProtocolProbePreservesConfiguredOption(t *testing.T) {
	if !ipv6WildcardAvailable(transportTCP) {
		t.Skip("host has no usable IPv6 wildcard support")
	}
	stream := []byte(`{"network":"tcp","sockopt":{"v6only":true,"acceptProxyProtocol":true}}`)
	if err := effectiveV6Only(stream, "::", transportTCP); err != nil {
		t.Skipf("pinned core cannot make sockopt.v6only effective on %s: %v", runtime.GOOS, err)
	}
	sockopt, err := coreInboundSocketConfig(stream)
	if err != nil || sockopt == nil || !sockopt.AcceptProxyProtocol {
		t.Fatalf("built sockopt = (%v, %v), want AcceptProxyProtocol retained", sockopt, err)
	}
	socket, err := openCoreProbeSocket(t.Context(), "::", 0, transportTCP, sockopt)
	if err != nil {
		t.Fatalf("openCoreProbeSocket with AcceptProxyProtocol: %v", err)
	}
	_ = socket.Close()
	if !sockopt.AcceptProxyProtocol {
		t.Fatal("probe socket mutated the configured AcceptProxyProtocol option")
	}
}

func TestUnbindableSocketsV6OnlyIneffectiveExcludesDepartingRunningSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SO_REUSEPORT sharing semantics")
	}
	if !ipv6WildcardAvailable(transportTCP) {
		t.Skip("host has no usable IPv6 wildcard support")
	}
	if err := effectiveV6Only([]byte(unavailableCongestionStream), "::", transportTCP); err == nil {
		t.Skip("unavailable congestion option is effective on this host")
	}
	ln, err := (&net.ListenConfig{Control: coreListenControl}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("cannot hold departing loopback socket: %v", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	inbound := func(tag, listen, stream string) string {
		return `{"tag":"` + tag + `","listen":"` + listen + `","port":` + strconv.Itoa(port) +
			`,"protocol":"vless","streamSettings":` + stream + `}`
	}
	running := configFromInbounds(t, inbound("old", "127.0.0.1", `{"network":"tcp"}`))
	wanted := configFromInbounds(t, inbound("v6", "::", unavailableCongestionStream))
	if got := unbindableSockets(wanted, running); len(got) != 0 {
		t.Fatalf("departing running socket counted as IPv4 occupancy: %v", got)
	}
}

func requireFailingSockopt(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("only the Linux core applies these options before sockopt.v6only")
	}
	if !ipv6WildcardAvailable(transportTCP) {
		t.Skip("host has no usable IPv6 wildcard support")
	}
}

// What the running core's sockets really hold decides, not whether an option changed.
func TestUnbindableSocketsJudgesTheFamiliesReallyHeld(t *testing.T) {
	requireFailingSockopt(t)
	hold := func(config net.ListenConfig, network string) int {
		release, port, err := openSocket(t, config, network, "0.0.0.0:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		return port
	}
	held4, heldDual := hold(net.ListenConfig{}, "tcp4"), hold(net.ListenConfig{}, "tcp")
	heldShared := hold(net.ListenConfig{Control: coreListenControl}, "tcp4")
	free := freeLoopbackPort(t)
	inbound := func(listen string, port int, sockopt string) string {
		return `{"tag":"in","listen":"` + listen + `","port":` + strconv.Itoa(port) +
			`,"protocol":"vless","settings":{},"streamSettings":{"network":"tcp","sockopt":{` + sockopt + `}}}`
	}
	const (
		applied = `"V6Only":true`
		lost    = `"V6Only":true,"tcpCongestion":"xui-no-such-congestion"`
	)
	for _, tc := range []struct{ name, running, wanted, refusal string }{
		{"loses v6only with nobody on IPv4", inbound("::", free, applied), inbound("::", free, lost), ""},
		{"loses v6only beside a holder that shares its port", inbound("::", heldShared, applied), inbound("::", heldShared, lost), ""},
		{"new and without v6only beside a holder that shares its port", "", inbound("::", heldShared, lost), ""},
		{
			"loses v6only beside an IPv4 holder", inbound("::", held4, applied), inbound("::", held4, lost),
			"sockopt.v6only is not effective: another process holds it",
		},
		{"switches v6only off beside an IPv4 holder", inbound("::", held4, applied), inbound("::", held4, ``), "another process holds it"},
		// heldDual stands for the core's own socket: probing beside it would take its connections.
		{"moves to an IPv4 address the core holds without v6only", inbound("::", heldDual, lost), inbound("127.0.0.1", heldDual, ``), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ""
			for _, conflict := range unbindableSockets(configFromInbounds(t, tc.wanted), configFromInbounds(t, tc.running)) {
				got += conflict.refusal
			}
			if got != tc.refusal {
				t.Fatalf("refusal = %q, want %q", got, tc.refusal)
			}
		})
	}
}

func TestV6OnlyPairConflictsAgainstTheRunningCore(t *testing.T) {
	requireFailingSockopt(t)
	const (
		v4      = `,{"tag":"v4","listen":"127.0.0.1","port":65107,"protocol":"vless","streamSettings":{"network":"tcp"}}`
		applied = `{"tag":"v6","listen":"::","port":65107,"protocol":"vless","streamSettings":{"network":"tcp","sockopt":{"V6Only":true}}}` + v4
		lost    = `{"tag":"v6","listen":"::","port":65107,"protocol":"vless","streamSettings":` + unavailableCongestionStream + `}` + v4
	)
	for _, tc := range []struct{ name, wanted, running, refusal string }{
		{"already served without v6only", strings.Replace(lost, `"network":"tcp"`, `"network":"ws"`, 1), lost, ""},
		{"served with v6only until now", lost, applied, "sockopt.v6only is not effective"},
		{
			"unreadable option where v6only was already lost",
			strings.Replace(applied, `"V6Only"`, `"customSockopt":[null],"V6Only"`, 1), lost, "contains a null entry",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := v6OnlyPairConflicts(configFromInbounds(t, tc.wanted), configFromInbounds(t, tc.running))
			if tc.refusal == "" {
				if len(got) != 0 {
					t.Fatalf("conflicts = %v, want none", got)
				}
				return
			}
			if len(got) != 1 || !strings.Contains(got[0].refusal, tc.refusal) {
				t.Fatalf("conflicts = %v, want one that says %q", got, tc.refusal)
			}
		})
	}
}
