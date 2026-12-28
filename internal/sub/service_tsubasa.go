package sub

import (
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// The running roster comes from normalized records. Never reissue an embedded
// password after rotation, detachment or a change of subscription owner.
func (s *SubService) genTsubasaLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Tsubasa || email == "" || !inbound.Enable || inbound.NodeID != nil ||
		(inbound.TrafficReset != "" && inbound.TrafficReset != "never") {
		return ""
	}
	roster := inbound
	var authorized model.Client
	if inbound.Id > 0 {
		if !service.TsubasaAvailable() || s.db() == nil {
			return ""
		}
		client, ok := s.clientForLink(inbound, email)
		if !ok || !client.Enable {
			return ""
		}
		authorized = client
		if s.tsubasaRoster == nil || s.tsubasaRoster.Id != inbound.Id {
			current, err := service.TsubasaNormalizedInbound(s.db(), inbound)
			if err != nil {
				return ""
			}
			s.tsubasaRoster = current
		}
		roster = s.tsubasaRoster
	}
	peer, bits, ok := tsubasa.ActivePeer(tsubasa.InboundDraft{
		Enable: inbound.Enable, NodeID: inbound.NodeID, ExpiryTime: inbound.ExpiryTime, Total: inbound.Total,
		ListenIP: inbound.Listen, Port: inbound.Port, Settings: roster.Settings,
	}, time.Now(), email)
	if !ok {
		return ""
	}
	if inbound.Id > 0 {
		if authorized.Password != peer.Password || !s.tsubasaClientStillAuthorized(inbound.Id, authorized, peer) {
			return ""
		}
	}
	// Xray externalProxy overrides cannot describe the independent UDP endpoint.
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	if eps, _ := stream["externalProxy"].([]any); len(eps) > 0 {
		return ""
	}
	host := strings.Trim(s.resolveInboundAddress(inbound), "[]")
	if host == "" || !isRoutableHost(host) || strings.ContainsAny(host, " \t\r\n/@?#%") {
		return ""
	}
	if _, err := netip.ParseAddr(host); err != nil {
		for _, label := range strings.Split(host, ".") {
			if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") ||
				strings.IndexFunc(label, func(r rune) bool {
					return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-'
				}) >= 0 {
				return ""
			}
		}
	}

	var settings tsubasa.InboundSettings
	if err := json.Unmarshal([]byte(roster.Settings), &settings); err != nil {
		return ""
	}
	transport := ""
	if settings.Server != nil {
		transport = settings.Server.Transport
	}
	params, err := settings.Link.QueryValuesForTransport(transport)
	if err != nil {
		return ""
	}
	// A persisted advanced profile is only safe to advertise once its
	// matching runtime (including the pinned fallback) is ready. A stale
	// request cache must never advertise a previously configured profile.
	advancedRange := settings.Server != nil && settings.Server.PortEnd != nil && *settings.Server.PortEnd != inbound.Port
	if inbound.Id > 0 && (!settings.Link.IsDefault() || transport != "" && transport != "udp" ||
		settings.TunnelAddressV6 != "" || advancedRange) && !s.tsubasaAdvancedProfileStillReady(roster) {
		return ""
	}
	params.Set("ip", peer.AddressQuery(bits))
	// The upstream URI uses only a username (the password), not a
	// conventional user:password pair; encode reserved symbols accordingly.
	return "tsubasa://" + encodeUserinfo(peer.Password) + "@" + net.JoinHostPort(host, strconv.Itoa(inbound.Port)) +
		"?" + params.Encode() + "#" + url.PathEscape(s.genRemark(inbound, email, "", ""))
}

// Recheck the persisted desired profile as well as the running one. An
// already-primed subscription might have cached a previously valid advanced
// profile while a newer DB configuration is waiting for reconciliation.
func (s *SubService) tsubasaAdvancedProfileStillReady(roster *model.Inbound) bool {
	var current model.Inbound
	if err := s.db().First(&current, roster.Id).Error; err != nil ||
		current.Protocol != model.Tsubasa || !current.Enable || current.NodeID != nil ||
		current.Port != roster.Port || current.Listen != roster.Listen ||
		current.ExpiryTime != roster.ExpiryTime || current.Total != roster.Total ||
		current.TrafficReset != roster.TrafficReset || current.StreamSettings != roster.StreamSettings ||
		current.ShareAddr != roster.ShareAddr || current.ShareAddrStrategy != roster.ShareAddrStrategy {
		return false
	}
	fresh, err := service.TsubasaNormalizedInbound(s.db(), &current)
	return err == nil && fresh.Settings == roster.Settings && service.TsubasaLinkProfileReady(fresh)
}

// A request may have cached its authorized clients before a concurrent roster
// update. Confirm the current normalized subscription membership and identity
// before emitting a credential; never fall back to settings JSON.
func (s *SubService) tsubasaClientStillAuthorized(inboundID int, authorized model.Client, peer tsubasa.Client) bool {
	clients, err := (&service.ClientService{}).ListForInboundBySubId(s.db(), inboundID, authorized.SubID, nil)
	if err != nil {
		return false
	}
	now := time.Now().UnixMilli()
	for _, current := range clients {
		if current.Email != authorized.Email {
			continue
		}
		if current.Password != peer.Password || !current.Enable || current.ExpiryTime < 0 ||
			(current.ExpiryTime > 0 && current.ExpiryTime <= now) || current.TotalGB != 0 ||
			current.LimitIP != 0 || current.Reset != 0 || current.ResetDay != 0 ||
			current.ResetWeekday != 0 || current.ResetMax != 0 ||
			(current.TrafficReset != "" && current.TrafficReset != "never") {
			return false
		}
		ipv4, ipv6, err := tsubasa.ParseClientAddresses(current.AllowedIPs, peer.IPv6 != "")
		return err == nil && ipv4 == peer.IP && ipv6 == peer.IPv6
	}
	return false
}
