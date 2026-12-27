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
		if inbound.Protocol != model.OpenVPN {
			return "", fmt.Errorf("protocol %q is not a virtual tunnel", inbound.Protocol)
		}
		cfg.IPv4PoolCIDR = "10.66.0.0/16"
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

const reservedIPv4Ranges = "{ 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, 127.0.0.0/8, 169.254.0.0/16, 100.64.0.0/10, 224.0.0.0/4, 240.0.0.0/4 }"

// vpnNATTransaction replaces one inbound's nftables table in a single transaction.
// OpenVPN traffic is NATed to the host egress and private/reserved ranges are dropped.
func vpnNATTransaction(id int, pool, egress string) string {
	table := vpnNATTable(id)
	return fmt.Sprintf("add table ip %s\ndelete table ip %s\ntable ip %s {\n"+
		"\tchain forward {\n\t\ttype filter hook forward priority -150; policy accept;\n"+
		"\t\tip saddr %s ip daddr %s accept\n"+
		"\t\tip saddr %s ip daddr %s drop\n"+
		"\t\tip saddr %s oifname %q accept\n"+
		"\t\tip daddr %s iifname %q ct state established,related accept\n\t}\n"+
		"\tchain postrouting {\n\t\ttype nat hook postrouting priority 100; policy accept;\n"+
		"\t\tip saddr %s oifname %q masquerade\n\t}\n}\n",
		table, table, table, pool, pool, pool, reservedIPv4Ranges, pool, egress, pool, egress, pool, egress)
}

// vpnNATRemoveTransaction removes one inbound's table when it exists.
func vpnNATRemoveTransaction(id int) string {
	table := vpnNATTable(id)
	return fmt.Sprintf("add table ip %s\ndelete table ip %s\n", table, table)
}
