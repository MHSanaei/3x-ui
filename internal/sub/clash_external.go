package sub

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
)

// clashProxyFromExternal converts a pasted share link into a mihomo/Clash proxy
// entry, or nil when Clash can't represent it — the same gate getProxies runs.
func (s *SubClashService) clashProxyFromExternal(rawLink, name string) map[string]any {
	ob := parseExternalLink(rawLink)
	if ob == nil {
		return nil
	}
	protocol, _ := ob["protocol"].(string)
	settings, _ := ob["settings"].(map[string]any)
	stream, _ := ob["streamSettings"].(map[string]any)
	if stream == nil {
		stream = map[string]any{}
	}
	if settings == nil {
		return nil
	}

	proxy := map[string]any{"name": name, "udp": true}

	switch protocol {
	case "vmess":
		proxy["type"] = "vmess"
		proxy["server"] = fmt.Sprint(settings["address"])
		proxy["port"] = clashInt(settings["port"])
		proxy["uuid"] = fmt.Sprint(settings["id"])
		proxy["alterId"] = 0
		cipher, _ := settings["security"].(string)
		if cipher == "" {
			cipher = "auto"
		}
		proxy["cipher"] = cipher
	case "vless":
		proxy["type"] = "vless"
		proxy["server"] = fmt.Sprint(settings["address"])
		proxy["port"] = clashInt(settings["port"])
		proxy["uuid"] = fmt.Sprint(settings["id"])
		if flow, _ := settings["flow"].(string); flow != "" {
			proxy["flow"] = flow
		}
		if encryption, ok := settings["encryption"].(string); ok {
			encryption = strings.TrimSpace(encryption)
			if encryption != "" && encryption != "none" {
				proxy["encryption"] = encryption
			}
		}
	case "trojan":
		proxy["type"] = "trojan"
		proxy["server"] = fmt.Sprint(settings["address"])
		proxy["port"] = clashInt(settings["port"])
		proxy["password"] = fmt.Sprint(settings["password"])
	case "shadowsocks":
		method, _ := settings["method"].(string)
		if method == "" {
			return nil
		}
		proxy["type"] = "ss"
		proxy["server"] = fmt.Sprint(settings["address"])
		proxy["port"] = clashInt(settings["port"])
		proxy["cipher"] = common.ShadowsocksClientMethod(method)
		proxy["password"] = fmt.Sprint(settings["password"])
		// No early return: the shared transport/security tail is what drops an
		// obfs node Clash cannot express, exactly as buildProxy does for inbounds.
	case "hysteria":
		proxy := clashHysteriaFromExternal(settings, stream, name)
		if proxy != nil && proxy["ports"] == nil {
			if ports := link.Hysteria2HopPorts(rawLink); ports != "" {
				proxy["ports"] = ports
			}
		}
		return proxy
	case "wireguard":
		if needsPeerMask(stream["finalmask"], "udp") {
			return nil
		}
		return clashWireguardFromExternal(settings, name)
	default:
		return nil
	}

	if !s.applyStream(proxy, stream, false) {
		return nil
	}
	return proxy
}

func clashHysteriaFromExternal(settings, stream map[string]any, name string) map[string]any {
	hy, _ := stream["hysteriaSettings"].(map[string]any)
	auth := ""
	if hy != nil {
		auth, _ = hy["auth"].(string)
	}
	if auth == "" || needsPeerMask(stream["finalmask"], "udp", "salamander") {
		return nil
	}
	proxy := map[string]any{
		"name":     name,
		"type":     "hysteria2",
		"server":   fmt.Sprint(settings["address"]),
		"port":     clashInt(settings["port"]),
		"password": auth,
		"udp":      true,
	}
	tls, _ := stream["tlsSettings"].(map[string]any)
	applyHysteriaTLS(proxy, tls, tls)
	applyHysteriaFinalMask(proxy, stream)
	return proxy
}

func clashWireguardFromExternal(settings map[string]any, name string) map[string]any {
	peers, _ := settings["peers"].([]any)
	if len(peers) == 0 {
		return nil
	}
	peer, _ := peers[0].(map[string]any)
	if peer == nil {
		return nil
	}
	host, port := splitClashHostPort(fmt.Sprint(peer["endpoint"]))
	if host == "" || port == 0 {
		return nil
	}
	proxy := map[string]any{
		"name":   name,
		"type":   "wireguard",
		"server": host,
		"port":   port,
		"udp":    true,
	}
	if sk, _ := settings["secretKey"].(string); sk != "" {
		proxy["private-key"] = sk
	}
	if pk, _ := peer["publicKey"].(string); pk != "" {
		proxy["public-key"] = pk
	}
	if psk, _ := peer["preSharedKey"].(string); psk != "" {
		proxy["pre-shared-key"] = psk
	}
	for _, addr := range clashStringList(settings["address"]) {
		ip := stripCIDR(addr)
		if strings.Contains(ip, ":") {
			proxy["ipv6"] = ip
		} else {
			proxy["ip"] = ip
		}
	}
	if reserved := clashReserved(settings["reserved"]); reserved != nil {
		proxy["reserved"] = reserved
	}
	if mtu := clashInt(settings["mtu"]); mtu > 0 {
		proxy["mtu"] = clashWireguardMTU(proxy, mtu)
	}
	if ka := clashInt(peer["keepAlive"]); ka > 0 {
		proxy["persistent-keepalive"] = ka
	}
	// The link parser keeps only bare IPs here, which remote-dns-resolve needs.
	if dns := clashStringList(settings["remoteDNS"]); len(dns) > 0 {
		proxy["dns"] = dns
		proxy["remote-dns-resolve"] = true
	}
	return proxy
}

// clashWireguardMTU raises mtu to IPv6's minimum for a node with an IPv6 address:
// mihomo's default stack never starts such a node below it.
func clashWireguardMTU(proxy map[string]any, mtu int) int {
	if proxy["ipv6"] == nil {
		return mtu
	}
	return max(mtu, 1280)
}

// clashReserved returns nil unless v is three bytes: mihomo refuses the whole
// config over any other length.
func clashReserved(v any) []int {
	reserved, _ := v.([]int)
	if len(reserved) != 3 {
		return nil
	}
	for _, b := range reserved {
		if b < 0 || b > 255 {
			return nil
		}
	}
	return reserved
}

func clashInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(x)
		return n
	default:
		return 0
	}
}

func clashStringList(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return x
	case string:
		if x == "" {
			return nil
		}
		return strings.Split(x, ",")
	default:
		return nil
	}
}

func stripCIDR(addr string) string {
	if before, _, ok := strings.Cut(addr, "/"); ok {
		return before
	}
	return addr
}

func splitClashHostPort(endpoint string) (string, int) {
	endpoint = strings.TrimSpace(endpoint)
	i := strings.LastIndex(endpoint, ":")
	if i < 0 {
		return endpoint, 0
	}
	host := strings.Trim(endpoint[:i], "[]")
	port, _ := strconv.Atoi(endpoint[i+1:])
	return host, port
}
