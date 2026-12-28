package sub

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// TunnelConfigsForClient renders the client's .conf files for the panel; disabled devices
// are included so the devices window can list them.
func (p *LinkProvider) TunnelConfigsForClient(host string, inbounds []*model.Inbound, rec *model.ClientRecord) ([]service.ClientTunnelConfig, error) {
	svc := p.build(host)
	if err := svc.loadSubscriptionHosts(inbounds); err != nil {
		return nil, err
	}
	target := []model.Client{*rec.ToClient()}
	var out []service.ClientTunnelConfig
	for _, inbound := range inbounds {
		peers, err := svc.overlayInboundTunnelIdentity(inbound, target)
		if err != nil {
			return nil, err
		}
		// The remark looks its client up by email, which would otherwise list the whole inbound.
		svc.primeLinkClients(inbound.Id, peers, true)
		for _, client := range peers {
			out = append(out, svc.tunnelConfigs(inbound, client)...)
		}
	}
	return out, nil
}

type tunnelIdentity struct {
	id, name string
	enabled  bool
	client   model.Client
}

// tunnelConfigs follows the client's links: the same host endpoints, bindings and remarks.
func (s *SubService) tunnelConfigs(inbound *model.Inbound, client model.Client) []service.ClientTunnelConfig {
	baseEps, closed := s.hostEndpoints(inbound, "raw")
	if closed {
		return nil
	}
	target := inbound
	if eps, bound := s.selectHostEndpoints(inbound, client, "raw", baseEps); len(eps) > 0 {
		target = s.inboundOverHosts(inbound, client, eps)
	} else if bound {
		return nil
	}

	identities := []tunnelIdentity{{id: "primary", enabled: client.Enable, client: client}}
	if inbound.Protocol == model.WireGuard {
		for _, device := range client.WireguardDevices {
			identities = append(identities, tunnelIdentity{device.Id, device.Name, device.Enable, wireguardDeviceClient(client, device)})
		}
	}
	endpoints := s.advertisedEndpoints(target)
	var out []service.ClientTunnelConfig
	for _, identity := range identities {
		for _, e := range endpoints {
			text := s.tunnelConfigText(target, identity.client, e.Address, e.Port, s.endpointRemark(target, client.Email, e.ep, ""))
			if text == "" {
				continue
			}
			label := ""
			if e.ep != nil {
				label = confEndpoint(e.Address, e.Port)
			}
			out = append(out, service.ClientTunnelConfig{
				InboundId:  inbound.Id,
				DeviceId:   identity.id,
				DeviceName: identity.name,
				Enabled:    identity.enabled,
				Endpoint:   label,
				Text:       text,
			})
		}
	}
	return out
}

// confEndpoint brackets an IPv6 host: wg-quick and the WireGuard apps reject a bare one in Endpoint.
func confEndpoint(host string, port int) string {
	return net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
}

func (s *SubService) tunnelConfigText(inbound *model.Inbound, client model.Client, host string, port int, remark string) string {
	if inbound.Protocol == model.AmneziaWG {
		server := s.amneziaWGServerForLink(inbound)
		if server == nil || client.PrivateKey == "" {
			return ""
		}
		return amneziaWGConfigText(server, &client, host, port, remark)
	}
	return wireguardConfigText(s.linkSettings(inbound), client, host, port, remark)
}

// wireguardConfigText is the wg-quick .conf of one client; "" when it has no key or a
// value would split its line, since a new line can re-open [Interface] and its PostUp.
func wireguardConfigText(settings map[string]any, client model.Client, host string, port int, remark string) string {
	privateKey := client.PrivateKey
	if privateKey == "" {
		privateKey = client.Password
	}
	if privateKey == "" {
		return ""
	}
	address := strings.Join(client.AllowedIPs, ", ")
	if address == "" {
		address = "10.0.0.2/32"
	}
	dns, _ := settings["dns"].(string)
	if dns == "" {
		dns = "1.1.1.1, 1.0.0.1"
	}
	lines := []string{"[Interface]", "PrivateKey = " + privateKey, "Address = " + address, "DNS = " + dns}
	if mtu, ok := settings["mtu"].(float64); ok && mtu > 0 {
		lines = append(lines, fmt.Sprintf("MTU = %d", int(mtu)))
	}
	lines = append(lines, "")
	if remark != "" {
		lines = append(lines, "# "+remark)
	}
	publicKey, _ := settings["publicKey"].(string)
	if publicKey == "" {
		publicKey, _ = settings["pubKey"].(string)
	}
	if secretKey, _ := settings["secretKey"].(string); publicKey == "" && secretKey != "" {
		publicKey, _ = wgutil.PublicKeyFromPrivate(secretKey)
	}
	lines = append(lines, "[Peer]", "PublicKey = "+publicKey)
	if client.PreSharedKey != "" {
		lines = append(lines, "PresharedKey = "+client.PreSharedKey)
	}
	allowedIPs, _ := settings["clientAllowedIPs"].(string)
	if allowedIPs = strings.TrimSpace(allowedIPs); allowedIPs == "" {
		allowedIPs = "0.0.0.0/0, ::/0"
	}
	lines = append(lines, "AllowedIPs = "+allowedIPs, "Endpoint = "+confEndpoint(host, port))
	if keepAlive := client.KeepAliveSeconds(); keepAlive > 0 {
		lines = append(lines, fmt.Sprintf("PersistentKeepalive = %d", keepAlive))
	}
	for _, line := range lines {
		if amneziawg.ValidateConfigValue("config line", line) != nil {
			return ""
		}
	}
	return strings.Join(lines, "\n")
}
