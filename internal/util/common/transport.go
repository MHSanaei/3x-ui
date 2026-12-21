package common

import "strings"

// IsTCPTransport matches xray-core's two names for raw TCP transport,
// case-insensitively: "tcp" and "raw".
func IsTCPTransport(network string) bool {
	return strings.EqualFold(network, "tcp") || strings.EqualFold(network, "raw")
}
