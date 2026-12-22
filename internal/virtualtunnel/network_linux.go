//go:build linux

package virtualtunnel

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	forwardingPath   = "/proc/sys/net/ipv4/ip_forward"
	forwardingSysctl = "/etc/sysctl.d/99-x-ui-vpn.conf"
	defaultRouteFile = "/proc/net/route"
)

var networkMu sync.Mutex

// ApplyNetworkRules enables forwarding and installs NAT for one VPN client pool.
func ApplyNetworkRules(inbound *model.Inbound) error {
	pool, err := virtualPoolCIDR(inbound)
	if err != nil {
		return err
	}
	egress, err := defaultEgressInterface()
	if err != nil {
		return err
	}
	networkMu.Lock()
	defer networkMu.Unlock()
	if err := enableIPv4Forwarding(); err != nil {
		return err
	}
	if err := runNft(vpnNATTransaction(inbound.Id, pool, egress)); err != nil {
		return fmt.Errorf("install VPN NAT for inbound %d: %w", inbound.Id, err)
	}
	return nil
}

// RemoveNetworkRules removes the forwarding entry and NAT for one VPN inbound.
func RemoveNetworkRules(id int) error {
	networkMu.Lock()
	defer networkMu.Unlock()
	if _, err := exec.LookPath("nft"); err != nil {
		return nil
	}
	if err := runNft(vpnNATRemoveTransaction(id)); err != nil {
		return fmt.Errorf("remove VPN NAT for inbound %d: %w", id, err)
	}
	return nil
}

func runNft(transaction string) error {
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(transaction)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func enableIPv4Forwarding() error {
	if current, err := os.ReadFile(forwardingPath); err == nil && strings.TrimSpace(string(current)) == "1" {
		return writeForwardingSysctl()
	}
	if err := os.WriteFile(forwardingPath, []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("enable IPv4 forwarding: %w", err)
	}
	return writeForwardingSysctl()
}

func writeForwardingSysctl() error {
	dir := filepath.Dir(forwardingSysctl)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(forwardingSysctl, []byte("net.ipv4.ip_forward = 1\n"), 0o644); err != nil {
		return fmt.Errorf("persist IPv4 forwarding: %w", err)
	}
	return nil
}

func defaultEgressInterface() (string, error) {
	data, err := os.ReadFile(defaultRouteFile)
	if err != nil {
		return "", fmt.Errorf("read default route: %w", err)
	}
	return defaultEgressInterfaceFromRoute(string(data))
}

func defaultEgressInterfaceFromRoute(data string) (string, error) {
	lines := bytes.Split([]byte(data), []byte("\n"))
	for _, line := range lines[1:] {
		fields := strings.Fields(string(line))
		if len(fields) < 8 {
			continue
		}
		if fields[1] == "00000000" && fields[7] == "00000000" {
			return fields[0], nil
		}
	}
	return "", errors.New("no IPv4 default route for VPN NAT")
}
