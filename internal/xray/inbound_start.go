package xray

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/util/common"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/dokodemo"
	"github.com/xtls/xray-core/proxy/hysteria"
	"github.com/xtls/xray-core/proxy/masque"
	"github.com/xtls/xray-core/proxy/tun"
	"github.com/xtls/xray-core/proxy/vless/encryption"
	vless "github.com/xtls/xray-core/proxy/vless/inbound"
	"github.com/xtls/xray-core/proxy/wireguard"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/finalmask/realm"
	hysteriatransport "github.com/xtls/xray-core/transport/internet/hysteria"
	masquetransport "github.com/xtls/xray-core/transport/internet/masque"
)

// InboundSockets names the sockets an inbound opens. UDPTransport is set when its transport, rather than
// native UDP beside it, is what listens on UDP.
type InboundSockets struct {
	TCP, UDP, UDPTransport bool
}

// ValidateInboundStart is ValidateInboundConfig plus what the core checks only when it creates or starts
// the inbound: there a refusal costs every other inbound as well.
func ValidateInboundStart(inbound []byte, hosted bool, sockets InboundSockets) (err error) {
	defer recoverLoaderPanic(&err)
	built, err := buildInbound(inbound, hosted)
	if err != nil {
		return err
	}
	settings, err := built.ReceiverSettings.GetInstance()
	if err != nil {
		return err
	}
	receiver, ok := settings.(*proxyman.ReceiverConfig)
	if !ok {
		return nil
	}
	if _, err := proxyman.BuildSniffingRequest(receiver.SniffingSettings); err != nil {
		return common.NewErrorf("sniffing: %v", err)
	}
	if err := checkProxyStart(built, receiver, hosted); err != nil {
		return err
	}
	return checkListenerStart(receiver, sockets)
}

func checkProxyStart(built *core.InboundHandlerConfig, receiver *proxyman.ReceiverConfig, hosted bool) error {
	settings, err := built.ProxySettings.GetInstance()
	if err != nil {
		return err
	}
	stream := receiver.StreamSettings
	_, ownAuth := settings.(*hysteria.ServerConfig)
	if err := checkTransportStart(stream, ownAuth); err != nil {
		return err
	}
	switch settings := settings.(type) {
	case *hysteria.ServerConfig:
		return checkOwnTransport(stream, "hysteria", "Hysteria")
	case *dokodemo.Config:
		if len(settings.AllowedNetworks) == 0 {
			return common.NewError("the Tunnel accepts no network: set allowedNetwork to tcp, udp or both")
		}
	case *masque.ServerConfig:
		if err := checkOwnTransport(stream, "masque", "MASQUE"); err != nil {
			return err
		}
		for _, address := range settings.Address {
			if err := checkMasqueAddress(address); err != nil {
				return err
			}
		}
	case *tun.Config:
		return checkTunAddresses(settings, hosted && runtime.GOOS == "windows")
	case *vless.Config:
		var lengths, gaps [][3]int
		return encryption.ParsePadding(settings.Padding, &lengths, &gaps)
	case *wireguard.DeviceConfig:
		if listen := listenDomain(receiver); listen != "" {
			return common.NewErrorf("WireGuard listens on an IP address only, not on %q", listen)
		}
		if _, err := wireguard.ParseKey(settings.SecretKey); err != nil {
			return common.NewError("the WireGuard private key is not 32 bytes long")
		}
		for _, address := range settings.Endpoint {
			if _, err := netip.ParseAddr(address); err == nil {
				continue
			}
			if _, err := netip.ParsePrefix(address); err != nil {
				return common.NewErrorf("the WireGuard address %q is neither an IP address nor a prefix", address)
			}
		}
	}
	return nil
}

func checkOwnTransport(stream *internet.StreamConfig, transport, name string) error {
	if stream.GetProtocolName() != transport {
		return common.NewErrorf("%s runs on its own transport only: set the network to %q", name, transport)
	}
	if len(stream.GetSecuritySettings()) == 0 {
		return common.NewErrorf("%s needs TLS", name)
	}
	return nil
}

// checkTransportStart judges the transport in use; the core never reads the settings of another one.
func checkTransportStart(stream *internet.StreamConfig, ownAuth bool) error {
	for _, transport := range stream.GetTransportSettings() {
		if transport.ProtocolName != stream.ProtocolName {
			continue
		}
		settings, err := transport.Settings.GetInstance()
		if err != nil {
			return err
		}
		switch settings := settings.(type) {
		case *hysteriatransport.Config:
			if !ownAuth && settings.Auth == "" {
				return common.NewError("the Hysteria transport needs an auth value in hysteriaSettings")
			}
			return checkMasquerade(settings)
		case *masquetransport.Config:
			if path, err := url.ParseRequestURI(settings.Path); err != nil || !strings.HasPrefix(path.Path, "/") {
				return common.NewErrorf("the MASQUE path %q is not a valid URL path", settings.Path)
			}
		}
	}
	return nil
}

func checkMasquerade(config *hysteriatransport.Config) error {
	switch strings.ToLower(config.MasqType) {
	case "", "404", "file", "string":
	case "proxy":
		target, err := url.Parse(config.MasqUrl)
		if err != nil || !slices.Contains([]string{"", "http", "https", "unix"}, target.Scheme) {
			return common.NewErrorf("the masquerade URL %q has to start with http:// or https://", config.MasqUrl)
		}
	default:
		return common.NewErrorf("unknown masquerade type %q", config.MasqType)
	}
	return nil
}

// checkMasqueAddress applies the core's rule for the server's own address, whose prefix is the pool.
func checkMasqueAddress(address string) error {
	prefix, err := netip.ParsePrefix(address)
	if err != nil {
		return err
	}
	network := prefix.Masked()
	first := network.Addr().Next()
	if !first.IsValid() || !network.Contains(first) || !network.Contains(first.Next()) {
		return common.NewErrorf("the MASQUE pool %s has no address to lease", address)
	}
	if prefix.Addr() == network.Addr() || prefix.Addr().Is4() && !network.Contains(prefix.Addr().Next()) {
		return common.NewErrorf("the MASQUE pool %s needs the server's own address in it, such as %s/%d", address, first, prefix.Bits())
	}
	return nil
}

// checkTunAddresses judges the DNS list for Windows alone, where the core parses it and panics on a name.
func checkTunAddresses(config *tun.Config, onWindows bool) error {
	isPrefix := func(value string) bool { _, err := netip.ParsePrefix(value); return err == nil }
	isAddr := func(value string) bool { _, err := netip.ParseAddr(value); return err == nil || !onWindows }
	for _, list := range []struct {
		name, want string
		values     []string
		valid      func(string) bool
	}{
		{"gateway", "an address with a prefix length", config.Gateway, isPrefix},
		{"dns", "an IP address", config.DNS, isAddr},
		{"autoSystemRoutingTable", "an address with a prefix length", config.AutoSystemRoutingTable, isPrefix},
	} {
		for _, value := range list.values {
			if !list.valid(value) {
				return common.NewErrorf("TUN %s: %q is not %s", list.name, value, list.want)
			}
		}
	}
	return nil
}

func listenDomain(receiver *proxyman.ReceiverConfig) string {
	if address := receiver.Listen.AsAddress(); address != nil && address.Family().IsDomain() {
		return address.Domain()
	}
	return ""
}

func checkListenerStart(receiver *proxyman.ReceiverConfig, sockets InboundSockets) error {
	if path := listenDomain(receiver); path != "" && path != "localhost" {
		if sockets.UDPTransport {
			return common.NewErrorf("mKCP and XHTTP over HTTP/3 listen on an IP address only, not on %q", path)
		}
		// As the core reads it: one comma splits the path from the file's mode.
		if parts := strings.Split(path, ","); len(parts) == 2 {
			if _, err := strconv.ParseUint(parts[1], 8, 32); err != nil {
				return common.NewErrorf("the socket %q has no valid file mode: %q", path, parts[1])
			}
		}
		return nil
	}
	stream := receiver.StreamSettings
	// Multiplied as the core does, where two huge values overflow to a negative one.
	if options := stream.GetSocketSettings(); sockets.TCP && options != nil &&
		options.TcpKeepAliveIdle*options.TcpKeepAliveInterval < 0 {
		return common.NewErrorf("sockopt: TcpKeepAliveIdle %d and TcpKeepAliveInterval %d do not go together: give both the same sign",
			options.TcpKeepAliveIdle, options.TcpKeepAliveInterval)
	}
	if sockets.UDP {
		return checkUDPMasks(stream.GetUdpmasks())
	}
	return nil
}

// checkUDPMasks puts the masks on a loopback socket, which is all the core does with them before the first
// packet. Realm registers with its server and XICMP opens a raw socket, so those two are left out.
func checkUDPMasks(messages []*serial.TypedMessage) error {
	var masks []internet.UDPMask
	for i, message := range messages {
		instance, err := message.GetInstance()
		if err != nil {
			return err
		}
		// The core reverses the list, and such a mask opens the socket the others go on.
		if _, opensSocket := instance.(interface{ HandleListen() }); opensSocket {
			if i < len(messages)-1 {
				return common.NewErrorf("the UDP mask in place %d has to be the last one", i+1)
			}
			continue
		}
		if _, registers := instance.(*realm.Config); registers {
			continue
		}
		if mask, ok := instance.(internet.UDPMask); ok {
			masks = append(masks, mask)
		}
	}
	if len(masks) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	socket, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer socket.Close()
	masked, err := internet.NewFinalMask(nil, masks, nil).WrapUDPPacketConn(ctx, socket)
	if err != nil {
		return err
	}
	return masked.Close()
}
