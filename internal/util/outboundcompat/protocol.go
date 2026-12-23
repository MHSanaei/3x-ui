package outboundcompat

import "strings"

// protocolAliases are the core's second names for two outbounds (infra/conf outboundConfigLoader).
var protocolAliases = map[string]string{"direct": "freedom", "block": "blackhole"}

// SpellOutProtocol replaces a protocol alias with the name the rest of the panel looks for.
func SpellOutProtocol(outbound map[string]any) bool {
	protocol, _ := outbound["protocol"].(string)
	name, aliased := protocolAliases[strings.ToLower(protocol)]
	if aliased {
		outbound["protocol"] = name
	}
	return aliased
}
