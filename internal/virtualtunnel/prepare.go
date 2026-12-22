// Package virtualtunnel turns a stored tunnel setting into config files and a supervised daemon.
package virtualtunnel

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// Supported protocols.
const (
	ProtocolOpenVPN    = "openvpn"
	ProtocolL2TP       = "l2tp"
	ProtocolPPTP       = "pptp"
	ProtocolIKEv2      = "ikev2"
	ProtocolAnyConnect = "anyconnect"
)

// Protocols is the canonical list shown by the UI.
var Protocols = []string{ProtocolOpenVPN, ProtocolL2TP, ProtocolPPTP, ProtocolIKEv2, ProtocolAnyConnect}

const (
	defaultL2TPPSK  = "change-me-ipsec-psk"
	defaultIKEv2PSK = "change-me-ikev2-psk"
)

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

type pptpConfig struct {
	baseConfig
}

type l2tpConfig struct {
	baseConfig
	IPSecPSK string `json:"ipsecPsk"`
}

type ikev2Config struct {
	baseConfig
	PSK string `json:"psk"`
}

type anyConnectConfig struct {
	baseConfig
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
	case ProtocolAnyConnect:
		return prepareAnyConnect(t, dir)
	case ProtocolPPTP:
		return preparePPTP(t, dir)
	case ProtocolL2TP:
		return prepareL2TP(t, dir)
	case ProtocolIKEv2:
		return prepareIKEv2(t, dir)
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
	if err := ensurePKI(dir); err != nil {
		return nil, err
	}
	taKey := filepath.Join(dir, "ta.key")
	if err := ensureStaticKey(taKey); err != nil {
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
		"status "+filepath.Join(dir, "status.log")+" 10",
		"verb 3",
	)
	conf := filepath.Join(dir, "server.conf")
	if err := writeFile(conf, strings.Join(lines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	return &Spec{Command: "openvpn", Args: []string{"--config", conf}, WorkDir: dir}, nil
}

func prepareAnyConnect(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := anyConnectConfig{baseConfig: baseConfig{
		Port: 44430, IPv4PoolCIDR: "10.71.0.0/16", DNSServers: "1.1.1.1", Username: "vpnuser",
	}}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	if err := validPort(cfg.Port); err != nil {
		return nil, err
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	if err := ensurePKI(dir); err != nil {
		return nil, err
	}
	passwdPath := filepath.Join(dir, "ocpasswd")
	bin, err := exec.LookPath("ocpasswd")
	if err != nil {
		return nil, errors.New("ocpasswd not found; install ocserv to use AnyConnect")
	}
	_ = os.Remove(passwdPath)
	for _, client := range t.Clients {
		cmd := exec.Command(bin, "-c", passwdPath, client.Email)
		cmd.Stdin = strings.NewReader(client.Password + "\n" + client.Password + "\n")
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return nil, fmt.Errorf("ocpasswd failed for %q: %v: %s", client.Email, runErr, strings.TrimSpace(string(out)))
		}
	}
	if fileExists(passwdPath) {
		if err := os.Chmod(passwdPath, 0o644); err != nil {
			return nil, err
		}
	}
	lines := ocservConfigLines(cfg, dir, passwdPath, p)
	conf := filepath.Join(dir, "ocserv.conf")
	if err := writeFile(conf, strings.Join(lines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	return &Spec{Command: "ocserv", Args: []string{"-f", "-c", conf}, WorkDir: dir}, nil
}

func ocservConfigLines(cfg anyConnectConfig, dir, passwdPath string, p pool) []string {
	lines := []string{
		"socket-file = " + filepath.Join(dir, "ocserv.sock"),
		"auth = \"plain[" + passwdPath + "]\"",
		"tcp-port = " + strconv.Itoa(cfg.Port),
		"udp-port = " + strconv.Itoa(cfg.Port),
		"run-as-user = nobody",
		"run-as-group = nogroup",
		"server-cert = " + filepath.Join(dir, "server.crt"),
		"server-key = " + filepath.Join(dir, "server.key"),
		"ca-cert = " + filepath.Join(dir, "ca.crt"),
		// Clients authenticate with the password file; no client certificate is issued.
		"verify-client-cert = false",
		"isolate-workers = true",
		"device = vpns",
		"max-clients = 64",
		"keepalive = 300",
		"dpd = 60",
		"try-mtu-discovery = true",
		"ipv4-network = " + p.Network.String(),
		"ipv4-netmask = " + p.maskString(),
	}
	for _, dns := range dnsList(cfg.DNSServers) {
		lines = append(lines, "dns = "+dns)
	}
	return append(lines, "route = default")
}

func preparePPTP(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := pptpConfig{baseConfig: baseConfig{
		IPv4PoolCIDR: "10.68.0.0/24", DNSServers: "1.1.1.1", Username: "vpnuser",
	}}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	if p.Size > 256 {
		return nil, errors.New("PPTP pool must be /24 or narrower")
	}
	local := p.First.String()
	remoteStart := addIP(p.First, 9)
	remoteEnd := p.Last
	if binary.BigEndian.Uint32(remoteEnd.To4())-binary.BigEndian.Uint32(remoteStart.To4()) > 200 {
		remoteEnd = addIP(remoteStart, 200)
	}
	options := filepath.Join(dir, "options.pptpd")
	conf := filepath.Join(dir, "pptpd.conf")
	secrets := filepath.Join(dir, "chap-secrets")
	// pptpd's remoteip range uses the shared prefix plus the last-octet range.
	lastDot := strings.LastIndex(remoteStart.String(), ".")
	remotePair := remoteStart.String()[:lastDot+1] + strconv.Itoa(int(remoteStart.To4()[3])) + "-" + strconv.Itoa(int(remoteEnd.To4()[3]))
	confBody := strings.Join([]string{
		"option " + options,
		"stimeout 10",
		"localip " + local,
		"remoteip " + remotePair,
	}, "\n") + "\n"
	optLines := []string{
		"name pptpd",
		"refuse-pap",
		"refuse-chap",
		"refuse-mschap",
		"require-mschap-v2",
		"require-mppe-128",
		"proxyarp",
		"lock",
		"nobsdcomp",
		"novj",
		"novjccomp",
		"nologfd",
	}
	for _, dns := range dnsList(cfg.DNSServers) {
		optLines = append(optLines, "ms-dns "+dns)
	}
	if err := writeFile(conf, confBody, 0o600); err != nil {
		return nil, err
	}
	if err := writeFile(options, strings.Join(optLines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	if err := writeFile(secrets, chapSecretsBody(t.Clients, "pptpd"), 0o600); err != nil {
		return nil, err
	}
	return &Spec{Command: "pptpd", Args: []string{"-f", "-c", conf}, WorkDir: dir}, nil
}

func prepareL2TP(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := l2tpConfig{baseConfig: baseConfig{
		IPv4PoolCIDR: "10.67.0.0/16", DNSServers: "1.1.1.1", Username: "vpnuser",
	}, IPSecPSK: ""}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	local := p.First.String()
	remoteStart := addIP(p.First, 9)
	remoteEnd := p.Last
	if binary.BigEndian.Uint32(remoteEnd.To4())-binary.BigEndian.Uint32(remoteStart.To4()) > 200 {
		remoteEnd = addIP(remoteStart, 200)
	}
	options := filepath.Join(dir, "options.xl2tpd")
	conf := filepath.Join(dir, "xl2tpd.conf")
	secrets := filepath.Join(dir, "chap-secrets")
	confBody := strings.Join([]string{
		"[global]",
		"port = " + strconv.Itoa(cfg.Port),
		"access control = no",
		"",
		"[lns default]",
		"ip range = " + remoteStart.String() + "-" + remoteEnd.String(),
		"local ip = " + local,
		"require chap = yes",
		"refuse pap = yes",
		"require authentication = yes",
		"name = l2tpd",
		"pppoptfile = " + options,
		"length bit = yes",
	}, "\n") + "\n"
	optLines := []string{
		"require-mschap-v2",
		"asyncmap 0",
		"auth",
		"lock",
		"hide-password",
		"modem",
		"debug",
		"name l2tpd",
		"proxyarp",
		"lcp-echo-interval 30",
		"lcp-echo-failure 4",
	}
	for _, dns := range dnsList(cfg.DNSServers) {
		optLines = append(optLines, "ms-dns "+dns)
	}
	if err := writeFile(conf, confBody, 0o600); err != nil {
		return nil, err
	}
	if err := writeFile(options, strings.Join(optLines, "\n")+"\n", 0o600); err != nil {
		return nil, err
	}
	if err := writeFile(secrets, chapSecretsBody(t.Clients, "l2tpd"), 0o600); err != nil {
		return nil, err
	}
	psk := cfg.IPSecPSK
	if psk == "" {
		psk = defaultL2TPPSK
	}
	connName := fmt.Sprintf("xui-l2tp-%d", t.Id)
	ipsecConf := strings.Join([]string{
		"config setup",
		"  charondebug=\"ike 1, knl 1, cfg 0\"",
		"conn " + connName,
		"  keyexchange=ikev1",
		"  authby=secret",
		"  left=%defaultroute",
		"  leftprotoport=17/" + strconv.Itoa(cfg.Port),
		"  right=%any",
		"  rightprotoport=17/%any",
		"  auto=add",
	}, "\n") + "\n"
	if err := writeFile(filepath.Join(dir, "ipsec.conf"), ipsecConf, 0o600); err != nil {
		return nil, err
	}
	ipsecSecrets := "%any %any : PSK \"" + psk + "\"\n"
	if err := writeFile(filepath.Join(dir, "ipsec.secrets"), ipsecSecrets, 0o600); err != nil {
		return nil, err
	}
	// strongSwan reads its active config from /etc/ipsec.d; register a unique conn there.
	if st, err := os.Stat("/etc/ipsec.d"); err == nil && st.IsDir() {
		if err := writeFile("/etc/ipsec.d/"+connName+".conf", ipsecConf, 0o600); err != nil {
			return nil, err
		}
		if err := writeFile("/etc/ipsec.d/"+connName+".secrets", ipsecSecrets, 0o600); err != nil {
			return nil, err
		}
	}
	run := filepath.Join(dir, "run.sh")
	script := "#!/bin/sh\nset -e\nipsec rereadsecrets >/dev/null 2>&1 || true\nipsec update >/dev/null 2>&1 || true\nexec xl2tpd -D -c \"" + conf + "\" -p \"" + filepath.Join(dir, "xl2tpd.pid") + "\" -C \"" + filepath.Join(dir, "xl2tpd.ctl") + "\"\n"
	if err := writeFile(run, script, 0o755); err != nil {
		return nil, err
	}
	return &Spec{Command: run, WorkDir: dir}, nil
}

func prepareIKEv2(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := ikev2Config{baseConfig: baseConfig{
		IPv4PoolCIDR: "10.70.0.0/16", DNSServers: "1.1.1.1", Username: "vpnuser",
	}, PSK: ""}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	psk := cfg.PSK
	if psk == "" {
		psk = defaultIKEv2PSK
	}
	connName := fmt.Sprintf("xui-ikev2-%d", t.Id)
	childName := fmt.Sprintf("xui-child-%d", t.Id)
	poolName := fmt.Sprintf("xui-pool-%d", t.Id)
	vips := addIP(p.First, 0).String() + "-" + p.Last.String()
	bodyLines := []string{
		"connections {",
		"  " + connName + " {",
		"    local_addrs = %any",
		"    remote_addrs = %any",
		"    proposals = aes256-sha256-modp2048",
		"    pools = " + poolName,
		"    local {",
		"      auth = psk",
		"    }",
		"    remote {",
		"      auth = eap",
		"      eap_id = %any",
		"    }",
		"    children {",
		"      " + childName + " {",
		"        local_ts = " + cfg.IPv4PoolCIDR,
		"        remote_ts = dynamic",
		"        esp_proposals = aes256-sha256",
		"        dpd_action = clear",
		"      }",
		"    }",
		"  }",
		"}",
		"pools {",
		"  " + poolName + " {",
		"    addrs = " + vips,
		"  }",
		"}",
		"secrets {",
		"  ike-psk {",
		"    secret = \"" + psk + "\"",
		"  }",
	}
	for i, client := range t.Clients {
		bodyLines = append(bodyLines,
			fmt.Sprintf("  eap-%d {", i+1),
			"    id = \""+client.Email+"\"",
			"    secret = \""+client.Password+"\"",
			"  }",
		)
	}
	bodyLines = append(bodyLines, "}")
	body := strings.Join(bodyLines, "\n") + "\n"
	conf := filepath.Join(dir, "swanctl.conf")
	if err := writeFile(conf, body, 0o600); err != nil {
		return nil, err
	}
	if st, err := os.Stat("/etc/swanctl/conf.d"); err == nil && st.IsDir() {
		if err := writeFile("/etc/swanctl/conf.d/"+connName+".conf", body, 0o600); err != nil {
			return nil, err
		}
	}
	run := filepath.Join(dir, "run.sh")
	script := "#!/bin/sh\nset -e\nswanctl --load-all >/dev/null 2>&1 || true\nexec swanctl --monitor\n"
	if err := writeFile(run, script, 0o755); err != nil {
		return nil, err
	}
	return &Spec{Command: run, WorkDir: dir}, nil
}

func chapSecretsBody(clients []model.TunnelClient, server string) string {
	lines := make([]string, 0, len(clients))
	for _, client := range clients {
		lines = append(lines, client.Email+" "+server+" "+client.Password+" *")
	}
	if len(lines) == 0 {
		return "# No enabled clients\n"
	}
	return strings.Join(lines, "\n") + "\n"
}
