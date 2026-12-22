package virtualtunnel

import (
	"fmt"
	"net"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func virtualPoolCIDR(inbound *model.Inbound) (string, error) {
	var cfg baseConfig
	if err := decodeConfig(inbound.Settings, &cfg); err != nil {
		return "", err
	}
	if strings.TrimSpace(cfg.IPv4PoolCIDR) == "" {
		switch inbound.Protocol {
		case model.OpenVPN:
			cfg.IPv4PoolCIDR = "10.66.0.0/16"
		case model.L2TP:
			cfg.IPv4PoolCIDR = "10.67.0.0/16"
		case model.PPTP:
			cfg.IPv4PoolCIDR = "10.68.0.0/24"
		case model.IKEv2:
			cfg.IPv4PoolCIDR = "10.70.0.0/16"
		case model.AnyConnect:
			cfg.IPv4PoolCIDR = "10.71.0.0/16"
		default:
			return "", fmt.Errorf("protocol %q is not a virtual tunnel", inbound.Protocol)
		}
	}
	if _, err := parsePool(cfg.IPv4PoolCIDR); err != nil {
		return "", err
	}
	_, network, err := net.ParseCIDR(strings.TrimSpace(cfg.IPv4PoolCIDR))
	if err != nil {
		return "", err
	}
	return network.String(), nil
}

func vpnNATTable(id int) string { return fmt.Sprintf("xui_vpn%d", id) }

// vpnNATTransaction replaces one inbound's nftables table in a single transaction.
func vpnNATTransaction(id int, pool, egress string) string {
	table := vpnNATTable(id)
	return fmt.Sprintf("add table ip %s\ndelete table ip %s\ntable ip %s {\n"+"\tchain forward {\n\t\ttype filter hook forward priority -150; policy accept;\n"+"\t\tip saddr %s oifname %q accept\n"+"\t\tip daddr %s iifname %q ct state established,related accept\n\t}\n"+"\tchain postrouting {\n\t\ttype nat hook postrouting priority 100; policy accept;\n"+"\t\tip saddr %s oifname %q masquerade\n\t}\n}\n",
		table, table, table, pool, egress, pool, egress, pool, egress)
}

// vpnNATRemoveTransaction removes one inbound's table when it exists.
func vpnNATRemoveTransaction(id int) string {
	table := vpnNATTable(id)
	return fmt.Sprintf("add table ip %s\ndelete table ip %s\n", table, table)
}
