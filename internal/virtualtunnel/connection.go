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

// ClientConnection is everything a subscriber needs to connect to one VPN inbound.
type ClientConnection struct {
	InboundId      int    `json:"inboundId"`
	Protocol       string `json:"protocol"`
	Remark         string `json:"remark"`
	Tag            string `json:"tag"`
	Enable         bool   `json:"enable"`
	Server         string `json:"server"`
	Port           int    `json:"port"`
	Transport      string `json:"transport,omitempty"`
	Username       string `json:"username"`
	Password       string `json:"password"`
	PSK            string `json:"psk,omitempty"`
	CA             string `json:"ca,omitempty"`
	ServerIdentity string `json:"serverIdentity,omitempty"`
	Config         string `json:"config,omitempty"`
	ConfigFilename string `json:"configFilename,omitempty"`
}

// ResolveServerAddress picks the address advertised for a local VPN inbound.
func ResolveServerAddress(inbound *model.Inbound, fallback string) string {
	if inbound == nil {
		return strings.TrimSpace(fallback)
	}
	shareAddr := strings.TrimSpace(inbound.ShareAddr)
	listen := strings.TrimSpace(inbound.Listen)
	if inbound.ShareAddrStrategy == "custom" && usableServerAddress(shareAddr) {
		return shareAddr
	}
	if usableServerAddress(listen) {
		return listen
	}
	return strings.TrimSpace(fallback)
}

func usableServerAddress(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\r\n\t /") {
		return false
	}
	host := strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified() && !ip.IsLoopback()
	}
	return !strings.EqualFold(host, "localhost")
}

// ConnectionFor renders the client-side connection data for an enabled or disabled VPN inbound.
func ConnectionFor(inbound *model.Inbound, client model.Client, server string) (ClientConnection, error) {
	if inbound == nil {
		return ClientConnection{}, errors.New("inbound is nil")
	}
	return connectionFor(inbound, client, server, inboundDir(inbound.Id))
}

func connectionFor(inbound *model.Inbound, client model.Client, server, dir string) (ClientConnection, error) {
	if !IsVirtualInboundProtocol(inbound.Protocol) {
		return ClientConnection{}, fmt.Errorf("protocol %q is not a virtual tunnel", inbound.Protocol)
	}
	server = strings.TrimSpace(server)
	if server == "" || strings.ContainsAny(server, "\r\n\t ") {
		return ClientConnection{}, errors.New("a valid server address is required")
	}
	email := strings.TrimSpace(client.Email)
	if email == "" || client.Password == "" {
		return ClientConnection{}, errors.New("VPN username and password are required")
	}
	if strings.ContainsAny(email+client.Password, "\r\n\t") {
		return ClientConnection{}, errors.New("VPN credentials can not contain tabs or newlines")
	}
	connection := ClientConnection{
		InboundId: inbound.Id,
		Protocol:  string(inbound.Protocol),
		Remark:    inbound.Remark,
		Tag:       inbound.Tag,
		Enable:    inbound.Enable,
		Server:    server,
		Port:      inbound.Port,
		Username:  email,
		Password:  client.Password,
	}
	switch inbound.Protocol {
	case model.OpenVPN:
		cfg := openvpnConfig{Transport: "udp"}
		if err := decodeConfig(inbound.Settings, &cfg); err != nil {
			return ClientConnection{}, err
		}
		if cfg.Transport != "udp" && cfg.Transport != "tcp" {
			return ClientConnection{}, errors.New("transport must be udp or tcp")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ClientConnection{}, err
		}
		if err := ensurePKI(dir); err != nil {
			return ClientConnection{}, err
		}
		staticKeyPath := filepath.Join(dir, "ta.key")
		if err := ensureStaticKey(staticKeyPath); err != nil {
			return ClientConnection{}, err
		}
		ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
		if err != nil {
			return ClientConnection{}, err
		}
		staticKey, err := os.ReadFile(staticKeyPath)
		if err != nil {
			return ClientConnection{}, err
		}
		connection.Transport = cfg.Transport
		connection.Config = openVPNClientConfig(connection, ca, staticKey)
		connection.ConfigFilename = fmt.Sprintf("openvpn-%d.ovpn", inbound.Id)
	case model.L2TP:
		cfg := l2tpConfig{}
		if err := decodeConfig(inbound.Settings, &cfg); err != nil {
			return ClientConnection{}, err
		}
		connection.Transport = "udp"
		connection.PSK = cfg.IPSecPSK
		if connection.PSK == "" {
			connection.PSK = defaultL2TPPSK
		}
	case model.PPTP:
		connection.Transport = "tcp"
	case model.IKEv2:
		cfg := ikev2Config{}
		if err := decodeConfig(inbound.Settings, &cfg); err != nil {
			return ClientConnection{}, err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ClientConnection{}, err
		}
		identity, err := ikev2ServerIdentity(dir, cfg.ServerIdentity, server)
		if err != nil {
			return ClientConnection{}, err
		}
		ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
		if err != nil {
			return ClientConnection{}, err
		}
		connection.Transport = "udp"
		connection.ServerIdentity = identity
		connection.CA = strings.TrimSpace(string(ca))
	case model.AnyConnect:
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return ClientConnection{}, err
		}
		if err := ensurePKI(dir); err != nil {
			return ClientConnection{}, err
		}
		ca, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
		if err != nil {
			return ClientConnection{}, err
		}
		connection.Transport = "tcp+udp"
		connection.CA = strings.TrimSpace(string(ca))
	default:
		return ClientConnection{}, fmt.Errorf("unsupported virtual tunnel protocol %q", inbound.Protocol)
	}
	return connection, nil
}

func openVPNClientConfig(connection ClientConnection, ca, staticKey []byte) string {
	lines := []string{
		"client",
		"dev tun",
		"proto " + connection.Transport,
		fmt.Sprintf("remote %s %d", connection.Server, connection.Port),
		"resolv-retry infinite",
		"nobind",
		"persist-key",
		"persist-tun",
		"remote-cert-tls server",
		"cipher AES-256-GCM",
		"data-ciphers AES-256-GCM:AES-128-GCM",
		"verb 3",
		"<ca>",
		strings.TrimSpace(string(ca)),
		"</ca>",
		"<tls-crypt>",
		strings.TrimSpace(string(staticKey)),
		"</tls-crypt>",
		"<auth-user-pass>",
		connection.Username,
		connection.Password,
		"</auth-user-pass>",
	}
	return strings.Join(lines, "\n") + "\n"
}
