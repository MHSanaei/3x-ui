// Package streamcompat rewrites streamSettings values that a newer xray-core refuses to load.
package streamcompat

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ReplaceRefusedValues rewrites values xray-core refuses to load: "brutal" off Hysteria and an XHTTP
// post range from 0 (#7564), a mask's allowInsecure, a REALITY client without uTLS.
func ReplaceRefusedValues(stream map[string]any) bool {
	finalmask, _ := stream["finalmask"].(map[string]any)
	changed := replaceMaskValues(finalmask)
	if replaceRealityWithoutUTLS(stream) {
		changed = true
	}
	switch network := networkOf(stream); {
	case network == "xhttp" || network == "splithttp":
		changed = replaceCongestion(finalmask, "quicParams", "brutal") || changed
	case network == "xdrive" && isH3Only(stream):
		changed = replaceCongestion(finalmask, "quicParams", "brutal", "force-brutal") || changed
		changed = dropMasksGoogleDriveRefuses(stream, finalmask) || changed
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

// networkOf reads "method" over "network", the precedence the core uses.
func networkOf(stream map[string]any) string {
	network, _ := stream["method"].(string)
	if network == "" {
		network, _ = stream["network"].(string)
	}
	return strings.ToLower(network)
}

// isH3Only is the core's test for an XDRIVE stream over QUIC.
func isH3Only(stream map[string]any) bool {
	security, _ := stream["security"].(string)
	tls, _ := stream["tlsSettings"].(map[string]any)
	alpn, _ := tls["alpn"].([]any)
	return strings.EqualFold(security, "tls") && len(alpn) == 1 && alpn[0] == "h3"
}

// dropMasksGoogleDriveRefuses keeps noise, the one mask that leaves the QUIC packets readable.
func dropMasksGoogleDriveRefuses(stream, finalmask map[string]any) bool {
	xdrive, _ := stream["xdriveSettings"].(map[string]any)
	if service := xdrive["service"]; service != "google-drive" && service != "Google Drive" {
		return false
	}
	masks, _ := finalmask["udp"].([]any)
	kept := slices.DeleteFunc(slices.Clone(masks), func(entry any) bool {
		mask, _ := entry.(map[string]any)
		maskType, _ := mask["type"].(string)
		return !strings.EqualFold(maskType, "noise")
	})
	if len(kept) == len(masks) {
		return false
	}
	finalmask["udp"] = kept
	return true
}

// replaceRealityWithoutUTLS picks chrome, what the core runs for an empty fingerprint. An inbound
// keeps its clients' half one level down, in "settings".
func replaceRealityWithoutUTLS(stream map[string]any) bool {
	if security, _ := stream["security"].(string); !strings.EqualFold(security, "reality") {
		return false
	}
	reality, _ := stream["realitySettings"].(map[string]any)
	client, _ := reality["settings"].(map[string]any)
	changed := false
	for _, settings := range []map[string]any{reality, client} {
		switch name, _ := settings["fingerprint"].(string); strings.ToLower(name) {
		case "unsafe", "hellogolang":
			settings["fingerprint"] = "chrome"
			changed = true
		}
	}
	return changed
}

func replaceMaskValues(finalmask map[string]any) bool {
	masks, _ := finalmask["udp"].([]any)
	changed := false
	for _, entry := range masks {
		mask, _ := entry.(map[string]any)
		settings, _ := mask["settings"].(map[string]any)
		switch maskType, _ := mask["type"].(string); strings.ToLower(maskType) {
		case "realm":
			changed = dropAllowInsecure(settings) || changed
		case "xdns":
			resolvers, _ := settings["resolvers"].([]any)
			for _, entry := range resolvers {
				resolver, _ := entry.(map[string]any)
				changed = replaceCongestion(resolver, "quicConfig", "brutal") || changed
				changed = dropAllowInsecure(resolver) || changed
			}
		}
	}
	return changed
}

// dropAllowInsecure leaves verification on: the core has no insecure mode left, only certificate pins.
func dropAllowInsecure(parent map[string]any) bool {
	tlsConfig, _ := parent["tlsConfig"].(map[string]any)
	if insecure, _ := tlsConfig["allowInsecure"].(bool); !insecure {
		return false
	}
	verified := maps.Clone(tlsConfig)
	delete(verified, "allowInsecure")
	parent["tlsConfig"] = verified
	return true
}

// replaceCongestion picks bbr: the older core never ran "brutal" here, it panicked on the first QUIC
// connection. The object is cloned because merged finalmasks share it.
func replaceCongestion(parent map[string]any, key string, refused ...string) bool {
	quicParams, _ := parent[key].(map[string]any)
	congestion, _ := quicParams["congestion"].(string)
	if !slices.Contains(refused, strings.ToLower(congestion)) {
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
