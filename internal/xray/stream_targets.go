package xray

import (
	"cmp"
	"encoding/json"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"golang.org/x/net/idna"

	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet/finalmask/turn"
)

// StreamTargets is what stream settings make the core contact besides the outbound's own server.
type StreamTargets struct {
	Servers        []string       // host:port; one that cannot be read is ""
	Networks       []netip.Prefix // addresses that packets are sent to
	MapsRouterPort bool           // asks the local router to open a port
}

// ReadStreamTargets decodes stream settings as the core does. What the core cannot decode is
// left out: its loader refuses the whole outbound.
func ReadStreamTargets(raw []byte) StreamTargets {
	var targets StreamTargets
	stream := new(conf.StreamConfig)
	if len(raw) == 0 || json.Unmarshal(raw, stream) != nil {
		return targets
	}
	_ = walkStreams(stream, func(s *conf.StreamConfig, _ *conf.SplitHTTPConfig) error {
		targets.addTLS(s.TLSSettings)
		if s.FinalMask != nil {
			for _, mask := range s.FinalMask.Tcp {
				targets.addMask(mask)
			}
			for _, mask := range s.FinalMask.Udp {
				targets.addMask(mask)
			}
		}
		return nil
	})
	return targets
}

// addTLS adds the name server that echConfigList may hold instead of the ECH config itself.
func (t *StreamTargets) addTLS(config *conf.TLSConfig) {
	if config == nil || !strings.Contains(config.ECHConfigList, "://") {
		return
	}
	server := config.ECHConfigList
	if _, after, named := strings.Cut(server, "+"); named {
		server = after
	}
	t.addURL(server)
}

func (t *StreamTargets) addMask(mask conf.Mask) {
	settings := []byte("{}")
	if mask.Settings != nil {
		settings = *mask.Settings
	}
	switch strings.ToLower(mask.Type) {
	case "realm":
		realm := decodeMask[conf.Realm](settings)
		t.addURL(realm.Url)
		t.Servers = append(t.Servers, realm.StunServers...)
		t.addTLS(realm.TlsConfig)
		t.MapsRouterPort = t.MapsRouterPort || realm.PortMapping != nil && realm.PortMapping.Enabled
	case "turn":
		for _, relay := range decodeMask[conf.Turn](settings).Servers {
			if relay == nil {
				continue
			}
			if server, err := turn.ParseServer(relay.Server); err == nil {
				t.Servers = append(t.Servers, server)
			}
		}
	case "udphop":
		t.addNetworks(decodeMask[conf.UDPHop](settings).RemoteIPs)
	case "xdns":
		for _, resolver := range decodeMask[conf.XDNS](settings).Resolvers {
			for _, address := range resolver.Addrs {
				if !strings.Contains(address, "://") {
					address = "udp://" + address
				}
				t.addURL(address)
			}
			t.addTLS(resolver.TlsConfig)
		}
	case "xicmp":
		t.addNetworks(decodeMask[conf.Xicmp](settings).IPs)
	case "xmc":
		if login := decodeMask[conf.XMC](settings).Yggdrasil; login != nil {
			t.addURL(strings.TrimSpace(login.API))
		}
	}
}

func decodeMask[T any](settings []byte) T {
	var mask, none T
	if json.Unmarshal(settings, &mask) != nil {
		return none
	}
	return mask
}

var streamURLPorts = map[string]string{
	"http": "80", "https": "443", "h2c": "443",
	"realm+http": "80", "realm": "443",
	"udp": "53", "tcp": "53",
}

func (t *StreamTargets) addURL(raw string) {
	u, err := url.Parse(raw)
	if err != nil {
		t.Servers = append(t.Servers, "")
		return
	}
	host := u.Hostname()
	// net/http maps a host to ASCII before it dials, and other digits and dots become plain ones.
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	t.Servers = append(t.Servers, net.JoinHostPort(host, cmp.Or(u.Port(), streamURLPorts[u.Scheme])))
}

func (t *StreamTargets) addNetworks(addresses []string) {
	for _, address := range addresses {
		if network, err := netip.ParsePrefix(address); err == nil {
			t.Networks = append(t.Networks, network)
		} else if ip, err := netip.ParseAddr(address); err == nil {
			t.Networks = append(t.Networks, netip.PrefixFrom(ip.WithZone(""), ip.BitLen()))
		}
	}
}
