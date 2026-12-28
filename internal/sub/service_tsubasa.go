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
	now := time.Now()
	if inbound.Id > 0 {
		if !service.TsubasaAvailable() || s.db() == nil {
			return ""
		}
		client, ok := s.clientForLink(inbound, email)
		if !ok || !client.Enable {
			return ""
		}
		authorized = client
		// Re-read local quota and exact normalized membership for each
		// persisted link, regardless of cached subscription/render settings.
		projection, err := service.TsubasaQuotaProjectionSnapshot(s.db(), inbound.Id, now)
		if err != nil {
			return ""
		}
		if _, ok := projection.AuthorizedPeer(email, authorized.SubID); !ok {
			return ""
		}
		roster = projection.EffectiveInbound
		inbound = roster
	}
	peer, bits, ok := tsubasa.ActivePeer(tsubasa.InboundDraft{
		Enable: roster.Enable, NodeID: roster.NodeID, ExpiryTime: roster.ExpiryTime, Total: roster.Total,
		ListenIP: roster.Listen, Port: roster.Port, Settings: roster.Settings,
	}, now, email)
	if !ok {
		return ""
	}
	if inbound.Id > 0 && !matchesTsubasaAuthorizedPeer(authorized, peer) {
		return ""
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
	// Advertise persisted advanced profiles only when their exact runtime, including pinned fallback, is ready.
	// Never publish stale cached profile configuration.
	advancedRange := settings.Server != nil && settings.Server.PortEnd != nil && *settings.Server.PortEnd != inbound.Port
	profileReady := inbound.Id == 0
	if inbound.Id > 0 && (!settings.Link.IsDefault() || transport != "" && transport != "udp" ||
		settings.TunnelAddressV6 != "" || advancedRange) {
		profileReady = s.tsubasaAdvancedProfileStillReady(roster)
		if !profileReady {
			return ""
		}
	}
	params.Set("ip", peer.AddressQuery(bits))
	// The upstream URI uses only a username (the password), not a
	// conventional user:password pair; encode reserved symbols accordingly.
	remark := s.genRemark(inbound, email, "", "")
	link := "tsubasa://" + encodeUserinfo(peer.Password) + "@" + net.JoinHostPort(host, strconv.Itoa(inbound.Port)) +
		"?" + params.Encode() + "#" + url.PathEscape(remark)
	if settings.Carry == nil || !settings.Carry.Enabled || !settings.Relay.Assigned(email) {
		return link
	}
	// Carried links contain the explicitly assigned first-hop credential,
	// not the final carry PSK. Wait for exact current runtime readiness.
	if !profileReady && !s.tsubasaAdvancedProfileStillReady(roster) {
		return link
	}
	authority, relayParams, err := settings.Relay.LinkProfile(email)
	if err != nil {
		return link
	}
	relayParams.Set("ip", peer.AddressQuery(bits))
	carried := "tsubasa://" + encodeUserinfo(peer.Password) + "@" + authority +
		"?" + relayParams.Encode() + "#" + url.PathEscape(remark+" - Relay")
	return link + "\n" + carried
}

// Recheck both persisted and running profiles; a primed cache may predate a pending DB configuration.
func (s *SubService) tsubasaAdvancedProfileStillReady(roster *model.Inbound) bool {
	projection, err := service.TsubasaQuotaProjectionSnapshot(s.db(), roster.Id, time.Now())
	if err != nil || !projection.InboundState.Eligible() {
		return false
	}
	current := projection.EffectiveInbound
	if current == nil || current.Port != roster.Port || current.Listen != roster.Listen ||
		current.ExpiryTime != roster.ExpiryTime || current.TrafficReset != roster.TrafficReset ||
		current.StreamSettings != roster.StreamSettings || current.ShareAddr != roster.ShareAddr ||
		current.ShareAddrStrategy != roster.ShareAddrStrategy || current.Settings != roster.Settings {
		return false
	}
	return service.TsubasaLinkProfileReady(current)
}

func matchesTsubasaAuthorizedPeer(authorized model.Client, peer tsubasa.Client) bool {
	if authorized.Password != peer.Password || !authorized.Enable {
		return false
	}
	ipv4, ipv6, err := tsubasa.ParseClientAddresses(authorized.AllowedIPs, peer.IPv6 != "")
	return err == nil && ipv4 == peer.IP && ipv6 == peer.IPv6
}

// A request may have cached its authorized clients before a concurrent roster
// update. Confirm the current normalized subscription membership and identity
// before emitting a credential; never fall back to settings JSON.
func (s *SubService) tsubasaClientStillAuthorized(inboundID int, authorized model.Client, peer tsubasa.Client) bool {
	now := time.Now()
	projection, err := service.TsubasaQuotaProjectionSnapshot(s.db(), inboundID, now)
	if err != nil {
		return false
	}
	if _, ok := projection.AuthorizedPeer(authorized.Email, authorized.SubID); !ok {
		return false
	}
	fresh := projection.EffectiveInbound
	current, _, ok := tsubasa.ActivePeer(tsubasa.InboundDraft{
		Enable: fresh.Enable, NodeID: fresh.NodeID, ExpiryTime: fresh.ExpiryTime, Total: fresh.Total,
		ListenIP: fresh.Listen, Port: fresh.Port, Settings: fresh.Settings,
	}, now, authorized.Email)
	return ok && current.Password == peer.Password && current.IP == peer.IP && current.IPv6 == peer.IPv6 &&
		matchesTsubasaAuthorizedPeer(authorized, current)
}
