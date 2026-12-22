package virtualtunnel

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const (
	defaultIKEv2Identity   = "vpn.local"
	defaultIKEv2IKEPropose = "aes256-sha256-modp2048"
	defaultIKEv2ESPPropose = "aes256-sha256"
	defaultIKEv2Route      = "0.0.0.0/0"
	swanctlBaseDir         = "/etc/swanctl"
)

type ikev2Config struct {
	baseConfig
	ServerIdentity string `json:"serverIdentity"`
	IKEProposals   string `json:"ikeProposals"`
	ESPProposals   string `json:"espProposals"`
	Routes         string `json:"routes"`
}

func prepareIKEv2(t *model.VirtualTunnel, dir string) (*Spec, error) {
	cfg := ikev2Config{baseConfig: baseConfig{
		IPv4PoolCIDR: "10.70.0.0/16", DNSServers: "1.1.1.1",
	}}
	if err := decodeConfig(t.Config, &cfg); err != nil {
		return nil, err
	}
	p, err := parsePool(cfg.IPv4PoolCIDR)
	if err != nil {
		return nil, err
	}
	routes, err := ikev2Routes(cfg.Routes)
	if err != nil {
		return nil, err
	}
	ikeProposals, err := ikev2ProposalList(cfg.IKEProposals, defaultIKEv2IKEPropose)
	if err != nil {
		return nil, err
	}
	espProposals, err := ikev2ProposalList(cfg.ESPProposals, defaultIKEv2ESPPropose)
	if err != nil {
		return nil, err
	}
	identity, err := ikev2ServerIdentity(dir, cfg.ServerIdentity, defaultIKEv2Identity)
	if err != nil {
		return nil, err
	}
	connName := fmt.Sprintf("xui-ikev2-%d", t.Id)
	body := ikev2SwanctlConfig(t, cfg, p, identity, dir, routes, ikeProposals, espProposals)
	conf := filepath.Join(dir, "swanctl.conf")
	if err := writeFile(conf, body, 0o600); err != nil {
		return nil, err
	}
	if err := installSwanctlFiles(swanctlBaseDir, connName, body, dir); err != nil {
		return nil, err
	}
	run := filepath.Join(dir, "run.sh")
	script := "#!/bin/sh\nset -e\nswanctl --load-all >/dev/null 2>&1 || true\nexec swanctl --monitor\n"
	if err := writeFile(run, script, 0o755); err != nil {
		return nil, err
	}
	return &Spec{Command: run, WorkDir: dir}, nil
}

// ikev2ServerIdentity prefers an explicit setting, then the certificate already
// on disk, so the daemon and the connection details always agree on one name.
func ikev2ServerIdentity(dir, configured, fallback string) (string, error) {
	identity, err := normalizeIKEv2Identity(configured)
	if err != nil {
		return "", err
	}
	if identity == "" {
		identity = serverCertificateIdentity(dir)
	}
	if identity == "" {
		identity = fallback
	}
	if identity == "" {
		identity = defaultIKEv2Identity
	}
	if err := ensureIKEv2PKI(dir, identity); err != nil {
		return "", err
	}
	return identity, nil
}

func normalizeIKEv2Identity(raw string) (string, error) {
	identity := strings.TrimSpace(raw)
	if identity == "" {
		return "", nil
	}
	if len(identity) > 255 {
		return "", errors.New("IKEv2 server identity is too long")
	}
	for _, r := range identity {
		if r <= ' ' || r == 0x7f {
			return "", fmt.Errorf("invalid IKEv2 server identity %q: spaces and control characters are not allowed", identity)
		}
	}
	return identity, nil
}

func ikev2Routes(raw string) ([]string, error) {
	fields := strings.FieldsFunc(strings.TrimSpace(raw), func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	})
	if len(fields) == 0 {
		return []string{defaultIKEv2Route}, nil
	}
	routes := make([]string, 0, len(fields))
	for _, field := range fields {
		ip, ipnet, err := net.ParseCIDR(field)
		if err != nil || ip.To4() == nil {
			return nil, fmt.Errorf("invalid IKEv2 route %q: use an IPv4 CIDR", field)
		}
		routes = append(routes, ipnet.String())
	}
	return routes, nil
}

func ikev2ProposalList(raw, fallback string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = fallback
	}
	items := strings.Split(raw, ",")
	proposals := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if !validProposalToken(item) {
			return "", fmt.Errorf("invalid IKEv2 proposal %q", item)
		}
		proposals = append(proposals, item)
	}
	if len(proposals) == 0 {
		return "", errors.New("IKEv2 proposals can not be empty")
	}
	return strings.Join(proposals, ","), nil
}

func validProposalToken(token string) bool {
	for _, r := range token {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			continue
		}
		return false
	}
	return true
}

func ikev2SwanctlConfig(t *model.VirtualTunnel, cfg ikev2Config, p pool, identity, dir string, routes []string, ikeProposals, espProposals string) string {
	connName := fmt.Sprintf("xui-ikev2-%d", t.Id)
	childName := fmt.Sprintf("xui-child-%d", t.Id)
	poolName := fmt.Sprintf("xui-pool-%d", t.Id)
	lines := []string{
		"connections {",
		"  " + connName + " {",
		"    version = 2",
		"    local_addrs = %any",
		"    remote_addrs = %any",
		"    proposals = " + ikeProposals,
		"    pools = " + poolName,
		"    local {",
		"      auth = pubkey",
		"      id = " + swanctlQuote(identity),
		"    }",
		"    remote {",
		"      auth = eap-mschapv2",
		"      eap_id = %any",
		"    }",
		"    children {",
		"      " + childName + " {",
		"        local_ts = " + strings.Join(routes, ","),
		"        remote_ts = dynamic",
		"        esp_proposals = " + espProposals,
		"        dpd_action = clear",
		"      }",
		"    }",
		"    send_cert = always",
		"    unique = replace",
		"    mobike = yes",
		"    fragmentation = yes",
		"    dpd_delay = 30s",
		"  }",
		"}",
		"pools {",
		"  " + poolName + " {",
		"    addrs = " + p.First.String() + "-" + p.Last.String(),
		"    dns = " + strings.Join(dnsList(cfg.DNSServers), ","),
		"  }",
		"}",
		"secrets {",
		"  private-" + connName + " {",
		"    file = " + swanctlQuote(filepath.Join(dir, "server.key")),
		"  }",
	}
	for i, client := range t.Clients {
		lines = append(lines,
			fmt.Sprintf("  eap-%s-%d {", connName, i+1),
			"    id = "+swanctlQuote(client.Email),
			"    secret = "+swanctlQuote(client.Password),
			"  }",
		)
	}
	lines = append(lines, "}")
	return strings.Join(lines, "\n") + "\n"
}

func swanctlQuote(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return `"` + replacer.Replace(value) + `"`
}

// installSwanctlFiles publishes the connection, its certificate chain and the
// private key to the directories swanctl loads.
func installSwanctlFiles(baseDir, connName, body, dir string) error {
	if st, err := os.Stat(baseDir); err != nil || !st.IsDir() {
		return nil
	}
	if err := writeFile(filepath.Join(baseDir, "conf.d", connName+".conf"), body, 0o600); err != nil {
		return err
	}
	for _, item := range []struct{ source, target string }{
		{filepath.Join(dir, "server.crt"), filepath.Join(baseDir, "x509", connName+".crt")},
		{filepath.Join(dir, "ca.crt"), filepath.Join(baseDir, "x509ca", connName+".ca.crt")},
		{filepath.Join(dir, "server.key"), filepath.Join(baseDir, "private", connName+".key")},
	} {
		data, err := os.ReadFile(item.source)
		if err != nil {
			return err
		}
		if err := writeFile(item.target, string(data), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func removeSwanctlFiles(baseDir, connName string) bool {
	removed := false
	for _, path := range []string{
		filepath.Join(baseDir, "conf.d", connName+".conf"),
		filepath.Join(baseDir, "x509", connName+".crt"),
		filepath.Join(baseDir, "x509ca", connName+".ca.crt"),
		filepath.Join(baseDir, "private", connName+".key"),
	} {
		if err := os.Remove(path); err == nil {
			removed = true
		}
	}
	return removed
}
