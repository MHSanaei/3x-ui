package outboundcompat

import (
	"encoding/json"
	"strings"
)

// defaultMuxConcurrency is what older cores ran a "concurrency" of 0 with.
const defaultMuxConcurrency = 8

// LiftMux moves an outbound-level "mux", which xray-core 26.12.22 (#7364) ignores, into the
// settings.multiplex it reads. Only VLESS and VMess have one; elsewhere mux is just dropped.
func LiftMux(outbound map[string]any) bool {
	found := false
	for key, value := range outbound {
		if !strings.EqualFold(key, "mux") {
			continue
		}
		delete(outbound, key)
		found = true
		settings, _ := outbound["settings"].(map[string]any)
		if settings == nil || settings["multiplex"] != nil || !HasMultiplex(outbound["protocol"]) {
			continue
		}
		mux, _ := value.(map[string]any)
		if multiplex := Multiplex(mux); multiplex != nil {
			settings["multiplex"] = multiplex
		}
	}
	return found
}

// HasMultiplex reports whether the core multiplexes this outbound protocol.
func HasMultiplex(protocol any) bool {
	name, _ := protocol.(string)
	return strings.EqualFold(name, "vless") || strings.EqualFold(name, "vmess")
}

// Multiplex translates a legacy mux object, returning nil when it switches nothing on.
// A negative count was "off"; the core now refuses one and reads an absent count as off.
func Multiplex(mux map[string]any) map[string]any {
	if enabled, _ := mux["enabled"].(bool); !enabled {
		return nil
	}
	multiplex := map[string]any{}
	concurrency := wholeNumber(mux["concurrency"])
	if concurrency == 0 {
		concurrency = defaultMuxConcurrency
	}
	if concurrency > 0 {
		multiplex["maxInnerConns"] = concurrency
	}
	if xudp := wholeNumber(mux["xudpConcurrency"]); xudp > 0 {
		multiplex["xudpMaxInnerConns"] = xudp
	}
	if len(multiplex) == 0 {
		return nil
	}
	if udp443, _ := mux["xudpProxyUDP443"].(string); udp443 != "" {
		multiplex["xudpProxyUDP443"] = udp443
	}
	return multiplex
}

func wholeNumber(value any) int64 {
	switch number := value.(type) {
	case json.Number:
		whole, _ := number.Int64()
		return whole
	case float64:
		return int64(number)
	}
	return 0
}
