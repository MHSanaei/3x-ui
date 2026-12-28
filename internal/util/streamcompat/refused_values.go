// Package streamcompat rewrites streamSettings values that a newer xray-core refuses to load.
package streamcompat

import (
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
)

// ReplaceRefusedValues rewrites what xray-core 26.12.22 (#7564) began to refuse: the Hysteria-only
// "brutal" congestion on XHTTP and XDNS, and an XHTTP scMaxEachPostBytes range that starts below 1.
func ReplaceRefusedValues(stream map[string]any) bool {
	finalmask, _ := stream["finalmask"].(map[string]any)
	changed := replaceXdnsBrutal(finalmask)
	if isXhttp(stream) && replaceBrutal(finalmask, "quicParams") {
		changed = true
	}
	for _, key := range []string{"xhttpSettings", "splithttpSettings"} {
		xhttp, _ := stream[key].(map[string]any)
		extra, _ := xhttp["extra"].(map[string]any)
		for _, settings := range []map[string]any{xhttp, extra} {
			if raiseEmptyPostRange(settings) {
				changed = true
			}
			download, _ := settings["downloadSettings"].(map[string]any)
			if download != nil && ReplaceRefusedValues(download) {
				changed = true
			}
		}
	}
	return changed
}

// isXhttp reads "method" over "network", the precedence the core uses.
func isXhttp(stream map[string]any) bool {
	network, _ := stream["method"].(string)
	if network == "" {
		network, _ = stream["network"].(string)
	}
	return strings.EqualFold(network, "xhttp") || strings.EqualFold(network, "splithttp")
}

func replaceXdnsBrutal(finalmask map[string]any) bool {
	masks, _ := finalmask["udp"].([]any)
	changed := false
	for _, entry := range masks {
		mask, _ := entry.(map[string]any)
		if maskType, _ := mask["type"].(string); !strings.EqualFold(maskType, "xdns") {
			continue
		}
		settings, _ := mask["settings"].(map[string]any)
		resolvers, _ := settings["resolvers"].([]any)
		for _, entry := range resolvers {
			if resolver, ok := entry.(map[string]any); ok && replaceBrutal(resolver, "quicConfig") {
				changed = true
			}
		}
	}
	return changed
}

// replaceBrutal picks bbr: the older core never ran "brutal" here, it panicked on the first QUIC
// connection. The object is cloned because merged finalmasks share it.
func replaceBrutal(parent map[string]any, key string) bool {
	quicParams, _ := parent[key].(map[string]any)
	if congestion, _ := quicParams["congestion"].(string); !strings.EqualFold(congestion, "brutal") {
		return false
	}
	replaced := maps.Clone(quicParams)
	replaced["congestion"] = "bbr"
	parent[key] = replaced
	return true
}

func raiseEmptyPostRange(xhttp map[string]any) bool {
	const key = "scMaxEachPostBytes"
	from, to, ok := parseRange(xhttp[key])
	if !ok || from > 0 || (from == 0 && to == 0) {
		return false
	}
	if to <= 0 {
		delete(xhttp, key)
	} else {
		xhttp[key] = fmt.Sprintf("1-%d", to)
	}
	return true
}

// parseRange reads the core's Int32Range, a number or "from-to", with its ends in order.
func parseRange(value any) (from, to int, ok bool) {
	var text string
	switch v := value.(type) {
	case string:
		text = v
	case json.Number:
		text = v.String()
	case float64:
		text = strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return 0, 0, false
	}
	if n, err := strconv.Atoi(text); err == nil {
		return n, n, true
	}
	// A leading minus belongs to the first number, so the separator is looked for after it.
	if len(text) < 2 {
		return 0, 0, false
	}
	at := strings.IndexByte(text[1:], '-') + 1
	if at == 0 {
		return 0, 0, false
	}
	from, errFrom := strconv.Atoi(text[:at])
	to, errTo := strconv.Atoi(text[at+1:])
	return min(from, to), max(from, to), errFrom == nil && errTo == nil
}
