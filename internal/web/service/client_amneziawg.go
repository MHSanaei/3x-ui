package service

import (
	"encoding/json"
	"fmt"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
)

// defaultAmneziaWGSubnetBases returns the configured subnets that peer addresses are allocated from.
// v6Base is "" when the server has no IPv6.
func defaultAmneziaWGSubnetBases(settingsJSON string) (v4Base, v6Base string, err error) {
	var parsed amneziawg.InboundSettings
	if err := json.Unmarshal([]byte(settingsJSON), &parsed); err != nil {
		return "", "", fmt.Errorf("amneziawg: invalid settings: %w", err)
	}
	if parsed.Server == nil {
		return "", "", fmt.Errorf("amneziawg: settings missing server block")
	}
	cidr := parsed.Server.SubnetCIDR
	if cidr <= 0 {
		cidr = 24
	}
	v4Base = fmt.Sprintf("%s/%d", parsed.Server.SubnetIP, cidr)
	if parsed.Server.IPv6Enabled && parsed.Server.IPv6Subnet != "" {
		v6Base = parsed.Server.IPv6Subnet
	}
	return v4Base, v6Base, nil
}

// defaultAmneziaWGClients gives new clients keys and a free address, in the typed clients and the raw maps.
// Existing values are never overwritten, so an edit never rotates keys.
func defaultAmneziaWGClients(settingsJSON string, existing, clients []model.Client, interfaceClients []any, crossInboundUsed map[string]string) error {
	v4Base, v6Base, err := defaultAmneziaWGSubnetBases(settingsJSON)
	if err != nil {
		return err
	}

	used := make([]string, 0)
	for i := range existing {
		used = append(used, existing[i].AllowedIPs...)
	}
	for addr := range crossInboundUsed {
		used = append(used, addr)
	}
	for i := range clients {
		c := &clients[i]
		if err := defaultTunnelPeerKeypair(c); err != nil {
			return err
		}
		if len(c.AllowedIPs) == 0 {
			// No widening: the kernel interface address is exactly the configured subnet, so an address outside it
			// would be silently unroutable. Exhaustion must fail instead.
			addr, err := allocateWireguardAddress(used, v4Base, false)
			if err != nil {
				return err
			}
			allowed := []string{addr}
			if v6Base != "" {
				addr6, err := allocateWireguardAddress(used, v6Base, false)
				if err != nil {
					return err
				}
				allowed = append(allowed, addr6)
			}
			c.AllowedIPs = allowed
		} else {
			normalized, err := normalizeWireguardAllowedIPs(c.AllowedIPs)
			if err != nil {
				return err
			}
			if len(normalized) == 0 {
				return common.NewError("amneziawg: allowedIPs has no usable entry")
			}
			if entry, taken := wireguardAllowedIPsOverlap(normalized, used); taken != "" {
				if where := crossInboundUsed[taken]; where != "" {
					return common.NewError("amneziawg: allowedIPs entry", entry, "overlaps", taken, "used by a client on", where)
				}
				return common.NewError("amneziawg: allowedIPs entry", entry, "overlaps", taken, "used by another client")
			}
			c.AllowedIPs = normalized
		}
		used = append(used, c.AllowedIPs...)

		if i < len(interfaceClients) {
			if m, ok := interfaceClients[i].(map[string]any); ok {
				m["privateKey"] = c.PrivateKey
				m["publicKey"] = c.PublicKey
				m["allowedIPs"] = c.AllowedIPs
				if c.PreSharedKey != "" {
					m["preSharedKey"] = c.PreSharedKey
				}
				interfaceClients[i] = m
			}
		}
	}
	return nil
}
