// Package virtualtunnel turns a stored tunnel setting into config files and a supervised daemon.
package virtualtunnel

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Supported protocols.
const (
	ProtocolOpenVPN = "openvpn"
)

// Protocols is the canonical list shown by the UI.
var Protocols = []string{ProtocolOpenVPN}

// Spec is what the process manager needs after config files exist on disk.
type Spec struct {
	Command string
	Args    []string
	WorkDir string
	Env     []string
}

type baseConfig struct {
	Port         int    `json:"port"`
	IPv4PoolCIDR string `json:"ipv4PoolCidr"`
	DNSServers   string `json:"dnsServers"`
	Username     string `json:"username"`
	Password     string `json:"password"`
}

type openvpnConfig struct {
	baseConfig
	Transport string `json:"transport"`
}

func decodeConfig(raw string, dst any) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return fmt.Errorf("invalid tunnel settings: %w", err)
	}
	return nil
}

func writeFile(path, content string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), mode)
}

type pool struct {
	Network net.IP
	Mask    net.IPMask
	First   net.IP
	Last    net.IP
	Size    uint32
}

func addIP(ip net.IP, n uint32) net.IP {
	v := binary.BigEndian.Uint32(ip.To4())
	out := make(net.IP, net.IPv4len)
	binary.BigEndian.PutUint32(out, v+n)
	return out
}

func parsePool(cidr string) (pool, error) {
	ip, ipnet, err := net.ParseCIDR(strings.TrimSpace(cidr))
	if err != nil {
		return pool{}, fmt.Errorf("invalid IPv4 pool %q: %w", cidr, err)
	}
	if ip.To4() == nil {
		return pool{}, fmt.Errorf("invalid IPv4 pool %q: not an IPv4 CIDR", cidr)
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || ones < 8 || ones > 30 {
		return pool{}, fmt.Errorf("invalid IPv4 pool %q: use a /8 to /30 range", cidr)
	}
	network := ipnet.IP.To4()
	size := uint32(1) << uint(32-ones)
	return pool{
		Network: network,
		Mask:    ipnet.Mask,
		First:   addIP(network, 1),
		Last:    addIP(network, size-2),
		Size:    size,
	}, nil
}

func (p pool) maskString() string { return net.IP(p.Mask).String() }

func dnsList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';'
	})
	out := []string{}
	for _, field := range fields {
		if net.ParseIP(field) != nil {
			out = append(out, field)
		}
	}
	if len(out) == 0 {
		out = []string{"1.1.1.1"}
	}
	return out
}

func validPort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	return nil
}

func requireCredentials(cfg baseConfig) error {
	if strings.TrimSpace(cfg.Username) == "" || cfg.Password == "" {
		return errors.New("username and password are required")
	}
	return nil
}

func tunnelDir(id int) string {
	dir := filepath.Join(config.GetBinFolderPath(), "virtual-tunnels", strconv.Itoa(id))
	if abs, err := filepath.Abs(dir); err == nil {
		return abs
	}
	return dir
}

// Prepare writes every config file and returns the daemon command to supervise.
func Prepare(t *model.VirtualTunnel) (*Spec, error) {
	if t == nil {
		return nil, errors.New("virtual tunnel is nil")
	}
	dir := tunnelDir(t.Id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	switch t.Protocol {
	case ProtocolOpenVPN:
		return prepareOpenVPN(t, dir)
	default:
		return nil, fmt.Errorf("unsupported virtual tunnel protocol %q", t.Protocol)
	}
}

func prepareOpenVPN(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := openvpnConfig{
		baseConfig: baseConfig{Port: 11940, IPv4PoolCIDR: "10.66.0.0/16", DNSServers: "1.1.1.1"},
		Transport:  "udp",
	}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	if err := validPort(cfg.Port); err != nil {
		return nil, err
	}
	if cfg.Transport != "udp" && cfg.Transport != "tcp" {
		return nil, errors.New("transport must be udp or tcp")
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	if err := ensurePKI(dir, t.Id); err != nil {
		return nil, err
	}
	taKey := filepath.Join(dir, "ta.key")
	if err := ensureStaticKey(taKey, t.Id); err != nil {
		return nil, err
	}
	lines := []string{
		"port " + strconv.Itoa(cfg.Port),
		"proto " + cfg.Transport,
		"dev tun",
		"topology subnet",
		"server " + p.Network.String() + " " + p.maskString(),
		"push \"redirect-gateway def1 bypass-dhcp\"",
	}
	for _, dns := range dnsList(cfg.DNSServers) {
		lines = append(lines, "push \"dhcp-option DNS "+dns+"\"")
	}
	usersPath := filepath.Join(dir, "users.tsv")
	userLines := make([]string, 0, len(t.Clients))
	for _, client := range t.Clients {
		userLines = append(userLines, client.Email+"\t"+client.Password)
	}
	if err := writeFile(usersPath, strings.Join(userLines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	authPath := filepath.Join(dir, "auth.sh")
	authScript := `#!/bin/sh
while IFS="$(printf '\t')" read -r u p; do
  [ "$u" = "$username" ] && [ "$p" = "$password" ] && exit 0
done < "` + usersPath + `"
exit 1
`
	if err := writeFile(authPath, authScript, 0o700); err != nil {
		return nil, err
	}
	lines = append(lines,
		"ca "+filepath.Join(dir, "ca.crt"),
		"cert "+filepath.Join(dir, "server.crt"),
		"key "+filepath.Join(dir, "server.key"),
		"verify-client-cert none",
		"username-as-common-name",
		"duplicate-cn",
		"script-security 3",
		"auth-user-pass-verify "+authPath+" via-env",
		"tls-crypt "+taKey,
		"dh none",
		"cipher AES-256-GCM",
		"data-ciphers AES-256-GCM:AES-128-GCM",
		"keepalive 10 60",
		"persist-key",
		"persist-tun",
		"status "+filepath.Join(dir, "status.log")+" 1",
		"management "+openVPNManagementSocketPath(dir)+" unix",
		"verb 3",
	)
	conf := filepath.Join(dir, "server.conf")
	if err := writeFile(conf, strings.Join(lines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	return &Spec{Command: "openvpn", Args: []string{"--config", conf}, WorkDir: dir}, nil
}
