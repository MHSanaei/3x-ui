package common

import "strings"

// transportAliases are the core's other names for the transports the panel stores as tcp, xhttp, kcp and ws.
var transportAliases = map[string]string{"raw": "tcp", "splithttp": "xhttp", "mkcp": "kcp", "websocket": "ws"}

// CanonicalTransport returns the panel's name for a transport, which xray-core reads
// under several names and in any letter case.
func CanonicalTransport(network string) string {
	network = strings.ToLower(network)
	if alias, ok := transportAliases[network]; ok {
		return alias
	}
	return network
}

// IsTCPTransport matches xray-core's two names for raw TCP transport,
// case-insensitively: "tcp" and "raw".
func IsTCPTransport(network string) bool {
	return strings.EqualFold(network, "tcp") || strings.EqualFold(network, "raw")
}
