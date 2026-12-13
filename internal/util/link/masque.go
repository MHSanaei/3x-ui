package link

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// warpDeviceAddress is the tunnel IPv4 Cloudflare gives every WARP device; v2rayNG
// falls back to it as well when a link names no address, and the core needs one.
const warpDeviceAddress = "172.16.0.2/32"

// parseMasque reads v2rayNG's masque:// form: the userinfo is a WARP private key, and
// a server login rides the headers param (the form 3x-ui writes for its own inbounds).
func parseMasque(link string) (*ParseResult, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "masque" {
		return nil, fmt.Errorf("not masque")
	}
	// v2rayNG reads a query "+" as a literal plus, and WARP keys are base64.
	params, err := url.ParseQuery(strings.ReplaceAll(u.RawQuery, "+", "%2B"))
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	port := defaultPort(u.Port(), 443)
	privateKey := u.User.Username()
	publicKey := params.Get("publickey")

	transport := map[string]any{}
	if requestHost := params.Get("host"); requestHost != "" {
		transport["host"] = requestHost
	}
	if path := params.Get("path"); path != "" {
		transport["path"] = path
	}
	if raw := params.Get("headers"); raw != "" {
		var headers map[string]string
		if err := json.Unmarshal([]byte(raw), &headers); err != nil || headers == nil {
			return nil, fmt.Errorf("masque headers are not a JSON object of strings")
		}
		wire := make(map[string]any, len(headers))
		for name, value := range headers {
			wire[name] = value
		}
		transport["headers"] = wire
	}
	if privateKey != "" || publicKey != "" {
		address := splitCommaOrDefault(params.Get("address"), []string{warpDeviceAddress})
		transport["warp"] = map[string]any{"privateKey": privateKey, "publicKey": publicKey, "address": address}
	}

	stream := map[string]any{
		"network":        "masque",
		"security":       "tls",
		"masqueSettings": transport,
		"tlsSettings": map[string]any{
			"serverName": "", "alpn": []string{"h3"}, "fingerprint": "",
			"echConfigList": "", "verifyPeerCertByName": "", "pinnedPeerCertSha256": "",
			"cipherSuites": "",
		},
	}
	applySecurity(stream, params)
	applyFinalMask(stream, params)

	settings := map[string]any{"address": host, "port": port}
	if remoteDNS := splitComma(params.Get("dns")); len(remoteDNS) > 0 {
		settings["remoteDNS"] = remoteDNS
	}

	identity := "masque:" + privateKey + "@" + host + ":" + strconv.Itoa(port) + "?" + canonicalQuery(params)

	ob := Outbound{
		"protocol":       "masque",
		"tag":            decodeHash(u.EscapedFragment()),
		"settings":       settings,
		"streamSettings": stream,
	}
	return &ParseResult{Outbound: ob, Identity: identity}, nil
}
