package sub

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
)

// streamTransport is one xray-core transport in this package's spelling, with the
// settings blocks the core reads for it in the order they win.
type streamTransport struct {
	network, block string
	accepted       []string
}

var (
	rawTransport   = streamTransport{"tcp", "tcpSettings", []string{"rawSettings", "tcpSettings"}}
	xhttpTransport = streamTransport{"xhttp", "xhttpSettings", []string{"xhttpSettings", "splithttpSettings"}}
	kcpTransport   = streamTransport{"kcp", "kcpSettings", []string{"kcpSettings"}}
	wsTransport    = streamTransport{"ws", "wsSettings", []string{"wsSettings"}}

	streamTransports = map[string]streamTransport{
		"":            {"", rawTransport.block, rawTransport.accepted},
		"tcp":         rawTransport,
		"raw":         rawTransport,
		"xhttp":       xhttpTransport,
		"splithttp":   xhttpTransport,
		"kcp":         kcpTransport,
		"mkcp":        kcpTransport,
		"ws":          wsTransport,
		"websocket":   wsTransport,
		"grpc":        {"grpc", "grpcSettings", []string{"grpcSettings"}},
		"httpupgrade": {"httpupgrade", "httpupgradeSettings", []string{"httpupgradeSettings"}},
		"hysteria":    {"hysteria", "hysteriaSettings", []string{"hysteriaSettings"}},
		"masque":      {"masque", "masqueSettings", []string{"masqueSettings"}},
		"xdrive":      {"xdrive", "xdriveSettings", []string{"xdriveSettings"}},
	}
)

// activeStream copies what the inbound really runs with: its transport and security, each
// with its one block. A leftover block of another one can hold keys no client may see.
func activeStream(stream map[string]any) map[string]any {
	active := map[string]any{}
	network, ok := streamValue(stream, "method").(string)
	if !ok {
		network, _ = streamValue(stream, "network").(string)
	}
	network = strings.ToLower(network)
	transport, known := streamTransports[network]
	if !known {
		transport.network = network
	}
	if transport.network != "" {
		active["network"] = transport.network
	}
	for _, name := range transport.accepted {
		if settings := streamValue(stream, name); settings != nil {
			active[transport.block] = settings
			break
		}
	}

	if security, ok := streamValue(stream, "security").(string); ok {
		security = strings.ToLower(security)
		active["security"] = security
		if security == "tls" || security == "reality" {
			if settings := streamValue(stream, security+"Settings"); settings != nil {
				active[security+"Settings"] = settings
			}
		}
	}
	for _, key := range []string{"finalmask", "externalProxy"} {
		if value := streamValue(stream, key); value != nil {
			active[key] = value
		}
	}
	return active
}

// streamValue reads a stream key as xray-core's JSON decoder does, in any letter case.
func streamValue(stream map[string]any, key string) any {
	if value, ok := stream[key]; ok {
		return value
	}
	for _, name := range slices.Sorted(maps.Keys(stream)) {
		if strings.EqualFold(name, key) {
			return stream[name]
		}
	}
	return nil
}

// clientFinalMask is an inbound's own finalmask as its clients run it: without the masks only a
// listener applies, and with the QUIC rates seen from the other end.
func clientFinalMask(finalmask map[string]any) map[string]any {
	dropServerOnlyFinalMasks(finalmask)
	quicParams, ok := finalmask["quicParams"].(map[string]any)
	if !ok {
		return finalmask
	}
	client := maps.Clone(finalmask)
	client["quicParams"] = dialerQuicParams(quicParams)
	return client
}

// dialerQuicParams trades the two Brutal rates: each end sends at its brutalUp and tells the other
// its brutalDown, so what a listener uploads is what its client downloads.
func dialerQuicParams(listener map[string]any) map[string]any {
	dialer := make(map[string]any, len(listener))
	congestionKey := ""
	for key, value := range listener {
		switch strings.ToLower(key) {
		case "brutalup":
			dialer["brutalDown"] = value
		case "brutaldown":
			dialer["brutalUp"] = value
		case "congestion":
			congestionKey = key
			dialer[key] = value
		default:
			dialer[key] = value
		}
	}
	// A listener may force its rate and cap nothing it receives; the core refuses a client like that.
	if congestion, _ := dialer[congestionKey].(string); strings.EqualFold(congestion, "force-brutal") && !isBrutalRate(dialer["brutalUp"]) {
		delete(dialer, congestionKey)
	}
	return dialer
}

// isBrutalRate reads a rate as xray-core's Bandwidth does: a number, then an optional unit.
func isBrutalRate(value any) bool {
	rate, _ := value.(string)
	rate = strings.TrimSpace(rate)
	if unit := strings.IndexFunc(rate, func(r rune) bool { return (r < '0' || r > '9') && r != '.' }); unit >= 0 {
		rate = rate[:unit]
	}
	number, err := strconv.ParseFloat(rate, 64)
	return err == nil && number > 0
}

// peerMasks are the finalmask types whose other end has to undo them. The rest work against a
// plain client: fragment, noise, udphop, turn and realm act on one side or pass plain packets.
var peerMasks = map[string][]string{
	"tcp": {"header-custom", "sudoku", "xmc"},
	"udp": {"header-custom", "mkcp-legacy", "salamander", "sudoku", "xdns", "xicmp"},
}

// needsPeerMask reports whether a client without finalmask support cannot talk to a stream
// that runs over layer ("tcp" or "udp"). understood names masks the client does have.
func needsPeerMask(finalmask any, layer string, understood ...string) bool {
	fm, _ := finalmask.(map[string]any)
	masks, _ := fm[layer].([]any)
	return slices.ContainsFunc(masks, func(entry any) bool {
		mask, _ := entry.(map[string]any)
		maskType, _ := mask["type"].(string)
		maskType = strings.ToLower(maskType)
		return slices.Contains(peerMasks[layer], maskType) && !slices.Contains(understood, maskType)
	})
}

// hysteriaEndpointStream lays one endpoint's certificate fields and finalMask over the inbound's
// stream, in the panel's shape. A hop range of the endpoint replaces the inbound's own.
func hysteriaEndpointStream(stream, ep map[string]any) map[string]any {
	out := cloneStreamForExternalProxy(stream)
	if out == nil {
		out = map[string]any{}
	}
	applyExternalProxyTLSToStream(ep, out, "tls")
	if fp, _ := ep["fingerprint"].(string); fp != "" {
		tls := out["tlsSettings"].(map[string]any)
		settings, _ := tls["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			tls["settings"] = settings
		}
		settings["fingerprint"] = fp
	}

	masks := hostFinalMask(ep)
	if masks == nil {
		return out
	}
	base, _ := out["finalmask"].(map[string]any)
	maskcompat.UpgradeLegacyUDPHop(base)
	maskcompat.UpgradeLegacyUDPHop(masks)
	if maskcompat.HasUDPHopMask(masks) {
		base = maskcompat.WithoutUDPHop(base)
	}
	out["finalmask"] = mergeHostFinalMask(base, masks)
	return out
}
