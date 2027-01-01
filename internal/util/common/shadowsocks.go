package common

import "strings"

// shadowsocksMethodAliases are names the core takes for a method that clients know by another one.
var shadowsocksMethodAliases = map[string]string{
	"aead_aes_128_gcm":        "aes-128-gcm",
	"aead_aes_256_gcm":        "aes-256-gcm",
	"aead_chacha20_poly1305":  "chacha20-ietf-poly1305",
	"aead_xchacha20_poly1305": "xchacha20-ietf-poly1305",
	"xchacha20-poly1305":      "xchacha20-ietf-poly1305",
}

// CanonicalShadowsocksMethod returns the panel's name for a method, which xray-core reads
// under several names and in any letter case.
func CanonicalShadowsocksMethod(method string) string {
	method = strings.ToLower(method)
	if alias, ok := shadowsocksMethodAliases[method]; ok {
		return alias
	}
	return method
}

// ShadowsocksClientMethod names a method for client apps. "chacha20-poly1305" is stored as the
// panel's form offers it, but mihomo and sing-box know only the ietf name.
func ShadowsocksClientMethod(method string) string {
	method = CanonicalShadowsocksMethod(method)
	if method == "chacha20-poly1305" {
		return "chacha20-ietf-poly1305"
	}
	return method
}
