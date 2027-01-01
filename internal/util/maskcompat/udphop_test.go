package maskcompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/finalmask/udphop"
)

// coreUDPHop builds a finalmask's UDP masks through conf.Mask, the loader the core
// calls at startup, and returns the udphop config the client would hop with, if any.
func coreUDPHop(t *testing.T, finalmask map[string]any) *udphop.Config {
	t.Helper()
	raw, err := json.Marshal(finalmask)
	if err != nil {
		t.Fatalf("marshal finalmask: %v", err)
	}
	var fm conf.FinalMask
	if err := json.Unmarshal(raw, &fm); err != nil {
		t.Fatalf("decode finalmask: %v", err)
	}
	for _, mask := range fm.Udp {
		built, err := mask.Build(false)
		if err != nil {
			t.Fatalf("the core refuses UDP mask %q: %v", mask.Type, err)
		}
		if hop, ok := built.(*udphop.Config); ok {
			return hop
		}
	}
	return nil
}

func decodeFinalmask(t *testing.T, s string) map[string]any {
	t.Helper()
	var fm map[string]any
	if err := json.Unmarshal([]byte(s), &fm); err != nil {
		t.Fatalf("decode finalmask: %v", err)
	}
	return fm
}

func TestUpgradeLegacyUDPHop(t *testing.T) {
	fm := decodeFinalmask(t, `{"udp":[{"type":"salamander","settings":{"password":"p"}}],
		"quicParams":{"congestion":"bbr","udpHop":{"ports":"20000-20003","interval":"5-10"}}}`)
	if hop := coreUDPHop(t, fm); hop != nil {
		t.Fatal("the core hops on quicParams.udpHop again; the upgrade is no longer needed")
	}

	if !UpgradeLegacyUDPHop(fm) {
		t.Fatal("UpgradeLegacyUDPHop reported no change for a legacy hop")
	}
	got, _ := json.Marshal(fm)
	const want = `{"quicParams":{"congestion":"bbr"},"udp":[{"settings":{"password":"p"},"type":"salamander"},{"settings":{"interval":"5-10","mode":"intervalRemote","remotePorts":"20000-20003"},"type":"udphop"}]}`
	if string(got) != want {
		t.Fatalf("upgraded finalmask\n got: %s\nwant: %s", got, want)
	}
	hop := coreUDPHop(t, fm)
	if hop == nil || !hop.Remote || hop.Local || hop.IntervalMin != 5 || hop.IntervalMax != 10 ||
		len(hop.RemotePorts) != 4 || hop.RemotePorts[0] != 20000 || hop.RemotePorts[3] != 20003 {
		t.Fatalf("the core hops with %+v, want remote ports 20000-20003 every 5-10s", hop)
	}
}

func TestUpgradeLegacyUDPHopEdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "an explicit udphop mask wins over the dead key",
			input: `{"udp":[{"type":"udphop","settings":{"mode":"perConnRemote","remotePorts":"443"}}],"quicParams":{"udpHop":{"ports":"20000-30000"}}}`,
			want:  `{"udp":[{"settings":{"mode":"perConnRemote","remotePorts":"443"},"type":"udphop"}]}`,
		},
		{
			name:  "a hop without ports only loses the dead key",
			input: `{"quicParams":{"udpHop":{"interval":"5-10"}}}`,
			want:  `{}`,
		},
		{
			name:  "no interval keeps the core's 30s default",
			input: `{"quicParams":{"udpHop":{"ports":"443,8443"}}}`,
			want:  `{"udp":[{"settings":{"mode":"intervalRemote","remotePorts":"443,8443"},"type":"udphop"}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fm := decodeFinalmask(t, tc.input)
			if !UpgradeLegacyUDPHop(fm) {
				t.Fatal("UpgradeLegacyUDPHop reported no change")
			}
			got, _ := json.Marshal(fm)
			if string(got) != tc.want {
				t.Fatalf("upgraded finalmask\n got: %s\nwant: %s", got, tc.want)
			}
			coreUDPHop(t, fm)
		})
	}

	current := decodeFinalmask(t, `{"udp":[{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"443"}}],"quicParams":{"congestion":"bbr"}}`)
	if UpgradeLegacyUDPHop(current) {
		t.Fatal("UpgradeLegacyUDPHop rewrote a finalmask without the legacy key")
	}
}

// dialUDPMasks dials 127.0.0.1 through finalmask's UDP masks the way an outbound does.
func dialUDPMasks(t *testing.T, finalmask map[string]any) error {
	t.Helper()
	return dialUDPMasksTo(t, finalmask, net.UDPDestination(net.LocalHostIP, 9))
}

func dialUDPMasksTo(t *testing.T, finalmask map[string]any, dest net.Destination) error {
	t.Helper()
	raw, err := json.Marshal(finalmask)
	if err != nil {
		t.Fatalf("marshal finalmask: %v", err)
	}
	var fm conf.FinalMask
	if err := json.Unmarshal(raw, &fm); err != nil {
		t.Fatalf("decode finalmask: %v", err)
	}
	var masks []internet.UDPMask
	for _, mask := range fm.Udp {
		built, err := mask.Build(false)
		if err != nil {
			t.Fatalf("the core refuses UDP mask %q: %v", mask.Type, err)
		}
		masks = append(masks, built.(internet.UDPMask))
	}
	conn, err := internet.NewFinalMask(nil, masks, nil).DialUDP(t.Context(), dest)
	if err == nil {
		_ = conn.Close()
	}
	return err
}

// turn (#7532) dials its own socket like udphop, so the core refuses every dial while another
// mask follows it; the PR text says "first entry", but the loader reads the list from its end.
func TestNormalizeSocketMaskLetsTheCoreDialTurn(t *testing.T) {
	const turn = `{"type":"turn","settings":{"timeout":1,"servers":[{"server":"127.0.0.1:1","username":"u","password":"p"}]}}`
	const salamander = `{"type":"salamander","settings":{"password":"s3cr3t"}}`
	const refused = "incorrect index: 1 *turn.Config"

	fm := decodeFinalmask(t, `{"udp":[`+turn+`,`+salamander+`]}`)
	if err := dialUDPMasks(t, fm); err == nil || err.Error() != refused {
		t.Fatalf("dial with turn first = %v, want %q", err, refused)
	}
	if !NormalizeSocketMask(fm) {
		t.Fatal("NormalizeSocketMask reported no change for turn listed first")
	}
	if err := dialUDPMasks(t, fm); err == nil || strings.Contains(err.Error(), "incorrect index") {
		t.Fatalf("dial after the heal = %v, want the unreachable relay's own error", err)
	}
	if NormalizeSocketMask(fm) {
		t.Fatal("NormalizeSocketMask changed a finalmask that already dials")
	}
}

// xicmp dials its own ICMP socket like turn and udphop, so the core refuses every dial while
// another mask follows it or another socket mask sits beside it.
func TestNormalizeSocketMaskLetsTheCoreDialXicmp(t *testing.T) {
	const (
		xicmp      = `{"type":"xicmp","settings":{}}`
		mkcpLegacy = `{"type":"mkcp-legacy","settings":{"header":"dtls","value":""}}`
		udphop     = `{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"20000-30000"}}`
		refused    = "incorrect index: 1 *xicmp.Config"
	)
	dest := net.UDPDestination(net.DomainAddress("example.com"), 9)

	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "xicmp before mkcp-legacy",
			input: `{"udp":[` + xicmp + `,` + mkcpLegacy + `]}`,
			want:  `{"udp":[{"settings":{"header":"dtls","value":""},"type":"mkcp-legacy"},{"settings":{},"type":"xicmp"}]}`,
		},
		{
			name:  "xicmp outranks udphop",
			input: `{"udp":[` + xicmp + `,` + udphop + `]}`,
			want:  `{"udp":[{"settings":{},"type":"xicmp"}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fm := decodeFinalmask(t, tc.input)
			if err := dialUDPMasksTo(t, fm, dest); err == nil || err.Error() != refused {
				t.Fatalf("dial before heal = %v, want %q", err, refused)
			}
			if !NormalizeSocketMask(fm) {
				t.Fatal("NormalizeSocketMask reported no change")
			}
			got, _ := json.Marshal(fm)
			if string(got) != tc.want {
				t.Fatalf("normalized finalmask\n got: %s\nwant: %s", got, tc.want)
			}
			if err := dialUDPMasksTo(t, fm, dest); err == nil || err.Error() != "empty ip addresses" {
				t.Fatalf("dial after heal = %v, want xicmp's own %q", err, "empty ip addresses")
			}
			if NormalizeSocketMask(fm) {
				t.Fatal("NormalizeSocketMask changed a finalmask that already dials")
			}
		})
	}
}

// Keeping xicmp alone would send the traffic past the relay, turn alone to a server that wants ICMP:
// the core has to go on refusing the pair, whatever its order.
func TestNormalizeSocketMaskLeavesARelayBesideXicmpRefused(t *testing.T) {
	const (
		xicmp  = `{"settings":{},"type":"xicmp"}`
		turn   = `{"settings":{"servers":[{"password":"p","server":"127.0.0.1:1","username":"u"}],"timeout":1},"type":"turn"}`
		udphop = `{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}`
	)
	for _, masks := range []string{xicmp + "," + turn, turn + "," + xicmp, turn + "," + udphop + "," + xicmp} {
		fm := decodeFinalmask(t, `{"udp":[`+masks+`]}`)
		if NormalizeSocketMask(fm) {
			t.Error("NormalizeSocketMask reported a change")
		}
		if got, _ := json.Marshal(fm); string(got) != `{"udp":[`+masks+`]}` {
			t.Errorf("finalmask = %s, want it as it was", got)
		}
		if err := dialUDPMasksTo(t, fm, net.UDPDestination(net.DomainAddress("example.com"), 9)); err == nil || !strings.Contains(err.Error(), "incorrect index") {
			t.Errorf("dial = %v, want the core to refuse the pair", err)
		}
	}
}
