package maskcompat

import (
	"maps"
	"slices"
	"strings"
)

// UpgradeLegacyUDPHop moves the quicParams.udpHop xray-core 26.9.9 ignores into an intervalRemote
// "udphop" mask, rewriting only finalmask's own keys: a merged finalmask shares quicParams and udp.
func UpgradeLegacyUDPHop(finalmask any) bool {
	fm, _ := finalmask.(map[string]any)
	quicParams, _ := fm["quicParams"].(map[string]any)
	legacy, found := quicParams["udpHop"]
	if !found {
		return false
	}
	restQuic := maps.Clone(quicParams)
	delete(restQuic, "udpHop")
	if len(restQuic) == 0 {
		delete(fm, "quicParams")
	} else {
		fm["quicParams"] = restQuic
	}

	hop, _ := legacy.(map[string]any)
	ports := hop["ports"]
	if isEmptyHopValue(ports) || hasUDPHopMask(fm) {
		return true
	}
	settings := map[string]any{"mode": "intervalRemote", "remotePorts": ports}
	if interval := hop["interval"]; !isEmptyHopValue(interval) {
		settings["interval"] = interval
	}
	masks, _ := fm["udp"].([]any)
	fm["udp"] = append(slices.Clip(masks), map[string]any{"type": "udphop", "settings": settings})
	return true
}

// NormalizeSocketMask keeps one socket-dialing mask (xicmp or turn, else udphop) alone at the end of
// udp: the core reverses the list and refuses ("incorrect index") any other placement.
func NormalizeSocketMask(finalmask any) bool {
	fm, _ := finalmask.(map[string]any)
	masks, _ := fm["udp"].([]any)
	xicmp, turn := lastMaskIndex(masks, isXicmpMask), lastMaskIndex(masks, isTurnMask)
	// The server needs xicmp, and without the relay the traffic would leave directly: the core has to
	// refuse the two together, as no choice between them is safe.
	if xicmp >= 0 && turn >= 0 {
		return false
	}
	keep := max(xicmp, turn) // either outranks a hop range, which would bypass it
	if keep < 0 {
		keep = lastMaskIndex(masks, isUDPHopMask)
	}
	if keep < 0 {
		return false
	}
	rest := make([]any, 0, len(masks)) // masks[keep] is left out, so it still fits
	for _, mask := range masks {
		if !isSocketMask(mask) {
			rest = append(rest, mask)
		}
	}
	if keep == len(masks)-1 && len(rest) == len(masks)-1 {
		return false
	}
	fm["udp"] = append(rest, masks[keep])
	return true
}

func lastMaskIndex(masks []any, match func(any) bool) int {
	for i, mask := range slices.Backward(masks) {
		if match(mask) {
			return i
		}
	}
	return -1
}

// WithoutUDPHop returns finalmask minus its udphop masks, for a default that yields to a hop
// range already set; finalmask itself is left untouched.
func WithoutUDPHop(finalmask map[string]any) map[string]any {
	masks, _ := finalmask["udp"].([]any)
	if !slices.ContainsFunc(masks, isUDPHopMask) {
		return finalmask
	}
	out := maps.Clone(finalmask)
	out["udp"] = slices.DeleteFunc(slices.Clone(masks), isUDPHopMask)
	return out
}

// HasUDPHopMask reports whether finalmask already dials through a udphop mask.
func HasUDPHopMask(finalmask any) bool {
	fm, _ := finalmask.(map[string]any)
	return hasUDPHopMask(fm)
}

func hasUDPHopMask(fm map[string]any) bool {
	masks, _ := fm["udp"].([]any)
	return slices.ContainsFunc(masks, isUDPHopMask)
}

func isXicmpMask(entry any) bool { return isMaskType(entry, "xicmp") }

func isUDPHopMask(entry any) bool { return isMaskType(entry, "udphop") }

func isTurnMask(entry any) bool { return isMaskType(entry, "turn") }

func isSocketMask(entry any) bool {
	return isXicmpMask(entry) || isTurnMask(entry) || isUDPHopMask(entry)
}

func isMaskType(entry any, want string) bool {
	mask, _ := entry.(map[string]any)
	maskType, _ := mask["type"].(string)
	return strings.EqualFold(maskType, want)
}

func isEmptyHopValue(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case float64:
		return v == 0
	}
	return false
}
