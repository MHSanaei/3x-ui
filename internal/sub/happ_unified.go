package sub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// serveUnifiedHapp answers the client's normal subscription URL with complete
// Xray profiles: each panel link becomes a one-outbound client config and the
// client's whitelist profiles ride along unchanged.
func (a *SUBController) serveUnifiedHapp(c *gin.Context, subID, host string) bool {
	subReq := a.subService.ForRequest(host)
	subReq.subscriptionBody = true
	links, _, _, traffic, err := subReq.getSubs(subID)
	if err != nil {
		return false
	}
	if mode := subReq.lastInfoNodeMode; mode == infoNodeExpired || mode == infoNodeDepleted || mode == infoNodeDisabled {
		a.serveHappStatusJSON(c, subID, host, traffic, subReq.lastInfoNodeRemark)
		return true
	}
	whitelist, err := a.happProfileService.GetWhitelistProfilesForSubID(subID)
	if err != nil {
		logger.Warningf("Happ unified subscription read failed: %v", err)
		return false
	}
	profiles := happProfilesFromLinks(links)
	for _, profile := range whitelist {
		profiles = append(profiles, a.applyClientRouting(c, sanitizeHappWhitelist(profile)))
	}
	if len(profiles) == 0 {
		return false
	}
	body, err := json.Marshal(profiles)
	if err != nil {
		return false
	}
	scheme, requestHost, hostWithPort, _ := a.subService.ResolveRequest(c)
	subReq = a.subService.ForRequest(requestHost)
	metadata := a.metadataForSubRequest(func() *SubService { return subReq }, subID, builtinProfileURL(c, scheme, hostWithPort))
	a.ApplyCommonHeaders(c, subReq.subscriptionUserinfo(traffic), a.updateInterval,
		metadata.Title, metadata.SupportURL, metadata.ProfileURL, metadata.Announce,
		a.subEnableRouting, a.subRoutingRules, a.subHideSettings)
	if IsIncyClient(c.GetHeader("User-Agent")) && a.subIncyEnableRouting && a.subIncyRoutingRules != "" {
		if rules, _, err := resolveIncyRoutingSource(a.subIncyRoutingRules); err == nil && strings.TrimSpace(rules) != "" {
			c.Header("Routing", rules)
			c.Header("Routing-Enable", "true")
		}
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="happ-subscription.json"`)
	c.Data(http.StatusOK, "application/json; charset=utf-8", body)
	a.recordSubscriptionFetch(c, nil)
	return true
}

func (a *SUBController) serveHappStatusJSON(c *gin.Context, subID, host string, traffic xray.ClientTraffic, remark string) {
	body := string(a.subJsonService.genStatusNodeConfig(statusNode{remark: remark}))
	body = "[" + body + "]"
	scheme, requestHost, hostWithPort, _ := a.subService.ResolveRequest(c)
	subReq := a.subService.ForRequest(requestHost)
	metadata := a.metadataForSubRequest(func() *SubService { return subReq }, subID, builtinProfileURL(c, scheme, hostWithPort))
	a.ApplyCommonHeaders(c, subReq.subscriptionUserinfo(traffic), a.updateInterval,
		metadata.Title, metadata.SupportURL, metadata.ProfileURL, metadata.Announce,
		a.subEnableRouting, a.subRoutingRules, a.subHideSettings)
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="happ-subscription.json"`)
	c.Data(http.StatusOK, "application/json; charset=utf-8", []byte(body))
	a.recordSubscriptionFetch(c, nil)
}

func happProfilesFromLinks(links []string) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(links))
	seen := make(map[string]int, len(links))
	for _, raw := range links {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parsed, err := link.ParseLink(raw)
		if err != nil || parsed.Outbound == nil {
			continue
		}
		outbound := parsed.Outbound
		if fmt.Sprint(outbound["protocol"]) == "vless" {
			// ParseLink returns the panel's normalized VLESS shape; Happ desktop
			// needs Xray's native vnext object in a complete config.
			if settings, ok := outbound["settings"].(map[string]any); ok {
				outbound["settings"] = map[string]any{
					"vnext": []any{map[string]any{
						"address": settings["address"],
						"port":    settings["port"],
						"users": []any{map[string]any{
							"id":         settings["id"],
							"flow":       settings["flow"],
							"encryption": settings["encryption"],
						}},
					}},
				}
			}
		}
		remark := strings.TrimSpace(fmt.Sprint(outbound["tag"]))
		if remark == "" {
			remark = "Panel"
		}
		seen[remark]++
		if n := seen[remark]; n > 1 {
			remark = fmt.Sprintf("%s #%d", remark, n)
		}
		outbound["tag"] = "proxy"
		sniffing := map[string]any{
			"enabled": true, "routeOnly": true, "destOverride": []any{"http", "tls", "quic"},
		}
		profile := map[string]any{
			"remarks": remark,
			"inbounds": []any{
				map[string]any{
					"tag": "socks", "listen": "127.0.0.1", "port": 10808, "protocol": "socks",
					"settings": map[string]any{"udp": true, "auth": "noauth", "userLevel": 8},
					"sniffing": sniffing,
				},
				map[string]any{
					"tag": "http", "listen": "127.0.0.1", "port": 10809, "protocol": "http",
					"settings": map[string]any{"userLevel": 8, "allowTransparent": false},
					"sniffing": sniffing,
				},
			},
			"outbounds": []any{
				outbound,
				map[string]any{"tag": "DIRECT", "protocol": "freedom", "settings": map[string]any{}},
				map[string]any{"tag": "BLOCK", "protocol": "blackhole"},
			},
			"dns": map[string]any{
				"servers":       []any{"https://8.8.8.8/dns-query", "https://77.88.8.8/dns-query"},
				"queryStrategy": "UseIPv4",
			},
			"routing": map[string]any{
				"domainStrategy": "IPIfNonMatch",
				"rules": []any{map[string]any{
					"type": "field", "inboundTag": []any{"socks", "http"}, "outboundTag": "proxy",
				}},
			},
		}
		encoded, err := json.Marshal(profile)
		if err != nil {
			continue
		}
		out = append(out, encoded)
	}
	return out
}
