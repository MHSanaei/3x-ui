package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The core builds each of these and refuses it only when it creates or starts the inbound. Saved, the
// config was held back or Xray did not come up again. The verdicts are those of a running core.
func TestInboundCoreBuildErrorKnowsWhatTheCoreRefusesAtStart(t *testing.T) {
	const (
		vless = `{"clients":[],"decryption":"none"}`
		ss    = `{"clients":[],"method":"aes-256-gcm","password":"p","network":"udp"}`
		wg    = `{"secretKey":"GOqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ=","peers":[]}`
		hyst  = `{"version":2,"clients":[]}`
		h3    = `{"network":"xhttp","security":"tls","tlsSettings":{"alpn":["h3"]},"xhttpSettings":{"path":"/"}}`
		masq  = `{"network":"masque","security":"tls","tlsSettings":{"alpn":["h3"]},"masqueSettings":{}}`
	)
	mask := func(network, udp string) string {
		return `{"network":"` + network + `","finalmask":{"udp":[` + udp + `]}}`
	}
	pool := func(address string) string { return `{"clients":[],"address":["` + address + `"]}` }
	masquerade := func(security, masquerade string) string {
		return `{"network":"hysteria","security":"` + security + `","tlsSettings":{"alpn":["h3"]},"hysteriaSettings":{"version":2,"masquerade":` + masquerade + `}}`
	}
	keepAlive := func(network string) string {
		return `{"network":"` + network + `","sockopt":{"tcpKeepAliveIdle":-1,"tcpKeepAliveInterval":30}}`
	}
	const (
		emptyXdns  = `{"type":"xdns","settings":{"domains":[]}}`
		legacyMkcp = `{"type":"mkcp-legacy","settings":{"header":"","value":""}}`
	)

	for name, tc := range map[string]struct {
		inbound model.Inbound
		want    string
	}{
		"MASQUE pool as a network":     {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.0/24"), StreamSettings: masq}, "10.20.0.1/24"},
		"MASQUE pool as a v6 network":  {model.Inbound{Protocol: model.MASQUE, Settings: pool("fd20::/64"), StreamSettings: masq}, "fd20::1/64"},
		"MASQUE pool at the broadcast": {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.255/24"), StreamSettings: masq}, "10.20.0.1/24"},
		"MASQUE pool of one address":   {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.1/32"), StreamSettings: masq}, "no address to lease"},
		"MASQUE pool as a host":        {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.1/24"), StreamSettings: masq}, ""},

		"xDNS without a domain":          {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", emptyXdns)}, "empty domains"},
		"xDNS under native UDP":          {model.Inbound{Protocol: model.Shadowsocks, Settings: ss, StreamSettings: mask("tcp", emptyXdns)}, "empty domains"},
		"xDNS on a transport over TCP":   {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("tcp", emptyXdns)}, ""},
		"Sudoku with a short table":      {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", `{"type":"sudoku","settings":{"password":"a","customTable":"x"}}`)}, "customTable must be 8 chars"},
		"header item from an unset name": {model.Inbound{Protocol: model.WireGuard, Settings: wg, StreamSettings: `{"finalmask":{"udp":[{"type":"header-custom","settings":{"client":[{"reuse":"x"}],"server":[]}}]}}`}, "unknown variable: x"},
		"a client-only mask":             {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", `{"type":"udphop","settings":{"mode":"intervalRemote","remotePorts":"1-2"}}`)}, "client only"},
		"XICMP after another mask":       {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", legacyMkcp+`,{"type":"xicmp","settings":{}}`)}, ""},
		"XICMP before another mask":      {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", `{"type":"xicmp","settings":{}},`+legacyMkcp)}, "has to be the last"},
		"a mask that works":              {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: mask("kcp", `{"type":"salamander","settings":{"password":"abcd"}}`)}, ""},

		"keep-alive half off on TCP": {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: keepAlive("tcp")}, "TcpKeepAliveIdle"},
		"keep-alive half off on UDP": {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: keepAlive("kcp")}, ""},

		"mKCP on a socket path":            {model.Inbound{Protocol: model.VLESS, Listen: "/tmp/x.sock", Settings: vless, StreamSettings: `{"network":"kcp"}`}, "/tmp/x.sock"},
		"HTTP/3 on a socket path":          {model.Inbound{Protocol: model.VLESS, Listen: "@abs", Settings: vless, StreamSettings: h3}, "@abs"},
		"RAW on a socket path":             {model.Inbound{Protocol: model.VLESS, Listen: "/tmp/x.sock,0666", Settings: vless, StreamSettings: `{"network":"tcp"}`}, ""},
		"a socket mode that is not one":    {model.Inbound{Protocol: model.VLESS, Listen: "/tmp/x.sock,rw", Settings: vless, StreamSettings: `{"network":"tcp"}`}, `"rw"`},
		"WireGuard address without digits": {model.Inbound{Protocol: model.WireGuard, Settings: strings.Replace(wg, `"peers"`, `"address":["x"],"peers"`, 1)}, `"x"`},
		"WireGuard on localhost":           {model.Inbound{Protocol: model.WireGuard, Listen: "localhost", Settings: wg}, "localhost"},
		"mKCP on localhost":                {model.Inbound{Protocol: model.VLESS, Listen: "localhost", Settings: vless, StreamSettings: `{"network":"kcp"}`}, ""},

		"Hysteria masquerade without a scheme": {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"proxy","url":"127.0.0.1:8080"}`)}, `"127.0.0.1:8080"`},
		"Hysteria masquerade at a host name":   {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"proxy","url":"localhost:8080"}`)}, `"localhost:8080"`},
		"Hysteria masquerade at a URL":         {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"proxy","url":"http://127.0.0.1:8080"}`)}, ""},
		"Hysteria masquerade at a socket":      {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"proxy","url":"unix:///run/web.sock"}`)}, ""},
		"Hysteria masquerade left at a URL":    {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"","url":"127.0.0.1:8080"}`)}, ""},
		"Hysteria masquerade of no known type": {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("tls", `{"type":"page"}`)}, `"page"`},
		"Hysteria without TLS":                 {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: masquerade("none", `{}`)}, "TLS"},
		"Hysteria over another transport":      {model.Inbound{Protocol: model.Hysteria, Settings: hyst, StreamSettings: `{"network":"tcp"}`}, "transport"},
		"MASQUE without TLS":                   {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.1/24"), StreamSettings: strings.Replace(masq, `"tls"`, `"none"`, 1)}, "TLS"},
		"VLESS over Hysteria for nobody":       {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: masquerade("tls", `{}`)}, "auth"},
		"VLESS over Hysteria":                  {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: strings.Replace(masquerade("tls", `{}`), `"version":2`, `"version":2,"auth":"a"`, 1)}, ""},
		"MASQUE at a path with a bad escape":   {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.1/24"), StreamSettings: strings.Replace(masq, `"masqueSettings":{}`, `"masqueSettings":{"path":"/a%zz"}`, 1)}, `"/a%zz"`},
		"MASQUE at a path with a query":        {model.Inbound{Protocol: model.MASQUE, Settings: pool("10.20.0.1/24"), StreamSettings: strings.Replace(masq, `"masqueSettings":{}`, `"masqueSettings":{"path":"/a?b=1"}`, 1)}, ""},
		"a WireGuard key cut short":            {model.Inbound{Protocol: model.WireGuard, Settings: `{"secretKey":"GOqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu","peers":[]}`}, "32"},
		"a Tunnel for no network":              {model.Inbound{Protocol: model.Tunnel, Settings: `{"rewriteAddress":"1.1.1.1","rewritePort":53,"allowedNetwork":[]}`}, "network"},

		"a broken expression in the sniffing exclusions": {model.Inbound{Protocol: model.VLESS, Settings: vless, StreamSettings: `{"network":"tcp"}`, Sniffing: `{"enabled":true,"destOverride":["http"],"domainsExcluded":["regexp:("]}`}, "error parsing regexp"},
		"a padding the core refuses":                     {model.Inbound{Protocol: model.VLESS, Settings: `{"clients":[],"decryption":"mlkem768x25519plus.native.600s.0-0-0.AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"}`, StreamSettings: `{"network":"tcp"}`}, "first padding length"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.inbound.Port = 46150
			err := inboundCoreBuildError(&tc.inbound)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("the core runs it, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want one that names %q", err, tc.want)
			}
		})
	}
}

// The build check leaves certificates out, so a value the core cannot decode in one is caught here.
func TestInboundCertificateOptionsAreDecodedAsTheCoreDoes(t *testing.T) {
	stream := func(option string) string {
		return `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/c.pem","keyFile":"/k.pem",` + option + `}]}}`
	}
	for _, option := range []string{`"ocspStapling":-1`, `"oneTimeLoading":"yes"`, `"buildChain":1`} {
		if err := validateInboundTLSCertificates(stream(option), false); err == nil || strings.TrimSpace(err.Error()) != "Invalid inbound TLS settings" {
			t.Errorf("%s: got error %v", option, err)
		}
	}
	if err := validateInboundTLSCertificates(stream(`"ocspStapling":3600,"oneTimeLoading":true,"buildChain":false`), false); err != nil {
		t.Errorf("options the core takes: %v", err)
	}
}
