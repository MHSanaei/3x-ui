package sub

import (
	"cmp"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

type LinkProvider struct {
	settingService service.SettingService
}

func NewLinkProvider() *LinkProvider {
	return &LinkProvider{}
}

func (p *LinkProvider) build(host string) *SubService {
	remarkTemplate, _ := p.settingService.GetRemarkTemplate()
	svc := NewSubService(remarkTemplate)
	svc.PrepareForRequest(host)
	return svc
}

func (p *LinkProvider) SubLinksForSubId(host, subId string) ([]string, error) {
	return subLinks(p.build(host), subId)
}

// HandImportSubLinksForSubId lists only what the device-limited sub page lists when opted in.
func (p *LinkProvider) HandImportSubLinksForSubId(host, subId string) ([]string, error) {
	svc := p.build(host)
	svc.linkFilter = handImportLinkFilter()
	return subLinks(svc, subId)
}

// subLinks reads a prepared service directly: GetSubs would prepare it again and drop the filter.
func subLinks(svc *SubService, subId string) ([]string, error) {
	links, _, _, _, err := svc.getSubs(subId)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(links))
	for _, l := range links {
		out = append(out, splitLinkLines(l)...)
	}
	return out, nil
}

func (p *LinkProvider) LinksForClient(host string, inbound *model.Inbound, email string) []string {
	svc := p.build(host)
	return p.linksForClientWithService(svc, inbound, email)
}

func (p *LinkProvider) LinksForClientInbounds(host string, inbounds []*model.Inbound, rec *model.ClientRecord, memberships map[int]model.ClientInbound) []string {
	if len(inbounds) == 0 || rec == nil {
		return nil
	}
	svc := p.build(host)
	if err := svc.loadSubscriptionHosts(inbounds); err != nil {
		logger.Warning("LinkProvider - LinksForClientInbounds:", err)
		return nil
	}
	baseClient := rec.ToClient()
	for _, inbound := range inbounds {
		if inbound.Protocol != model.WireGuard && inbound.Protocol != model.AmneziaWG && inbound.Protocol != model.TUIC {
			c := *baseClient
			c.Flow = memberships[inbound.Id].FlowOverride
			c.Password = cmp.Or(memberships[inbound.Id].Password, c.Password)
			svc.primeLinkClients(inbound.Id, []model.Client{c}, true)
		}
	}
	var out []string
	for _, inbound := range inbounds {
		out = append(out, p.linksForClientWithService(svc, inbound, rec.Email)...)
	}
	return out
}

// TunnelEndpointsForClient reads TUIC hosts as the Clash subscription does, the only config of it the
// panel builds.
func (p *LinkProvider) TunnelEndpointsForClient(host string, inbounds []*model.Inbound, rec *model.ClientRecord) (map[int][]service.TunnelEndpoint, error) {
	svc := p.build(host)
	if err := svc.loadSubscriptionHosts(inbounds); err != nil {
		return nil, err
	}
	client := *rec.ToClient()
	out := make(map[int][]service.TunnelEndpoint, len(inbounds))
	for _, inbound := range inbounds {
		format := "raw"
		if inbound.Protocol == model.TUIC {
			format = "clash"
		}
		eps, chosen := svc.hostEndpoints(inbound, format)
		if !chosen {
			eps, chosen = svc.selectHostEndpoints(inbound, client, format, eps)
		}
		if err := svc.requestErr(); err != nil {
			return nil, err
		}
		if len(eps) == 0 && !chosen {
			continue
		}
		out[inbound.Id] = tunnelEndpoints(eps)
	}
	return out, nil
}

// RuledPeerEndpoints reads the hosts as the raw subscription does, the one that carries these peers.
func (p *LinkProvider) RuledPeerEndpoints(host string, inbound *model.Inbound) func([]model.Client) (map[string][]service.TunnelEndpoint, error) {
	svc := p.build(host)
	return func(clients []model.Client) (map[string][]service.TunnelEndpoint, error) {
		out := make(map[string][]service.TunnelEndpoint)
		for _, client := range clients {
			eps, ruled := svc.selectHostEndpoints(inbound, client, "raw", nil)
			if err := svc.requestErr(); err != nil {
				return nil, err
			}
			if ruled {
				out[client.Email] = tunnelEndpoints(eps)
			}
		}
		return out, nil
	}
}

func tunnelEndpoints(eps []map[string]any) []service.TunnelEndpoint {
	out := make([]service.TunnelEndpoint, len(eps))
	for i, ep := range eps {
		out[i] = tunnelEndpoint(ep)
	}
	return out
}

func tunnelEndpoint(ep map[string]any) service.TunnelEndpoint {
	e := externalProxyToEndpoint(ep)
	out := service.TunnelEndpoint{Dest: strings.Trim(e.Address, "[]"), Port: e.Port, Remark: e.Remark, AllowInsecure: endpointAllowsInsecure(e)}
	out.Sni, _ = externalProxySNI(ep)
	out.KeepSniBlank, _ = ep["keepSniBlank"].(bool)
	out.FinalMask, _ = ep["finalMask"].(string)
	if alpn, ok := externalProxyALPN(ep["alpn"]); ok {
		out.Alpn = strings.Split(alpn, ",")
	}
	return out
}

func (p *LinkProvider) linksForClientWithService(svc *SubService, inbound *model.Inbound, email string) []string {
	svc.projectThroughFallbackMaster(inbound)
	baseEps, closed := svc.hostEndpoints(inbound, "raw")
	if closed {
		return nil
	}
	if client, ok := svc.clientForLink(inbound, email); ok {
		effectiveEps, bound := svc.selectHostEndpoints(inbound, client, "raw", baseEps)
		if bound && len(effectiveEps) == 0 {
			return nil
		}
		if len(effectiveEps) > 0 {
			if link := svc.linkFromHosts(inbound, client, effectiveEps); link != "" {
				return splitLinkLines(link)
			}
		}
	}
	return splitLinkLines(svc.GetLink(inbound, email))
}

func (p *LinkProvider) LinksForInbounds(host string, inbounds []*model.Inbound) []string {
	svc := p.build(host)
	var out []string
	for _, inbound := range inbounds {
		out = append(out, svc.inboundLinks(inbound)...)
	}
	return out
}

func splitLinkLines(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, "\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
