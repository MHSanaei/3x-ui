package outboundcompat

import (
	"bytes"
	"encoding/json"

	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
)

// Upgrade applies every rewrite one outbound needs before the pinned core may load it.
func Upgrade(outbound map[string]any) bool {
	changed := SpellOutProtocol(outbound)
	changed = FlattenServer(outbound) || changed
	changed = LiftMux(outbound) || changed
	return ReplaceRefusedStreamValues(outbound) || changed
}

// ReplaceRefusedStreamValues runs streamcompat's rewrite on an outbound's streamSettings.
func ReplaceRefusedStreamValues(outbound map[string]any) bool {
	stream, ok := outbound["streamSettings"].(map[string]any)
	return ok && streamcompat.ReplaceRefusedValues(stream)
}

// UpgradeAll runs upgrade on every outbound object of a decoded list.
func UpgradeAll(outbounds []any, upgrade func(map[string]any) bool) bool {
	changed := false
	for _, entry := range outbounds {
		if outbound, ok := entry.(map[string]any); ok && upgrade(outbound) {
			changed = true
		}
	}
	return changed
}

// UpgradeList rewrites a JSON outbounds array, returning raw itself when nothing changed.
func UpgradeList(raw []byte, upgrade func(map[string]any) bool) ([]byte, bool) {
	var outbounds []any
	if decodeExact(raw, &outbounds) != nil || !UpgradeAll(outbounds, upgrade) {
		return raw, false
	}
	out, err := json.Marshal(outbounds)
	if err != nil {
		return raw, false
	}
	return out, true
}

// UpgradeTemplate rewrites the outbounds of a whole xray template, keeping raw when nothing changed.
func UpgradeTemplate(raw string, upgrade func(map[string]any) bool) (string, bool) {
	var template map[string]any
	if decodeExact([]byte(raw), &template) != nil {
		return raw, false
	}
	outbounds, _ := template["outbounds"].([]any)
	if !UpgradeAll(outbounds, upgrade) {
		return raw, false
	}
	out, err := json.MarshalIndent(template, "", "  ")
	if err != nil {
		return raw, false
	}
	return string(out), true
}

// decodeExact keeps number tokens as written: a VLESS testseed is validated on them (#7693).
func decodeExact(raw []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}
