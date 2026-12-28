package openvpn

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/hamedsanaei/openvpn-go/tunnel"
	"golang.org/x/net/dns/dnsmessage"
)

var (
	errNoDNS = errors.New("the OpenVPN peer did not supply a tunnel DNS server")
	errDNS   = errors.New("OpenVPN tunnel DNS lookup failed")
)

func tunnelDNS(config tunnel.DNSConfig, ipv4, ipv6 bool) ([]netip.AddrPort, error) {
	if config.Domain != "" || len(config.SearchDomains) != 0 {
		return nil, errors.New("OpenVPN DNS search domains are unsupported")
	}
	var servers []netip.AddrPort
	for _, group := range config.Servers {
		if len(group.ResolveDomains) != 0 || group.ServerName != "" ||
			(group.Transport != "" && group.Transport != tunnel.DNSPlain) ||
			(group.DNSSEC != "" && group.DNSSEC != tunnel.DNSSECDisabled) {
			return nil, errors.New("OpenVPN supports only global plain DNS without DNSSEC policy")
		}
		for _, endpoint := range group.Addresses {
			addr := endpoint.Addr().Unmap()
			if len(servers) >= 4 || !addr.IsValid() || addr.IsUnspecified() || addr.IsMulticast() || addr.Zone() != "" {
				return nil, errors.New("invalid or excessive OpenVPN DNS servers")
			}
			port := endpoint.Port()
			if port == 0 {
				port = 53
			}
			if addr.Is4() && ipv4 || addr.Is6() && ipv6 {
				servers = append(servers, netip.AddrPortFrom(addr, port))
			}
		}
	}
	if len(config.Servers) != 0 && len(servers) == 0 {
		return nil, errors.New("no OpenVPN DNS server matches an enabled tunnel address family")
	}
	return servers, nil
}

// dialHost resolves absolute names using the active generation's tunnel only.
func (a *packetAdapter) dialHost(ctx context.Context, network, host string, port uint16) (net.Conn, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return a.dialContext(ctx, network, netip.AddrPortFrom(ip, port))
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return nil, errDNS
	}
	name, err := dnsmessage.NewName(trimmed + ".")
	if err != nil {
		return nil, errDNS
	}
	a.mu.Lock()
	g, err := a.packetGeneration()
	a.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if len(g.dns) == 0 {
		return nil, errNoDNS
	}
	for _, family := range []struct {
		query dnsmessage.Type
		use   bool
	}{{dnsmessage.TypeA, g.ipv4}, {dnsmessage.TypeAAAA, g.ipv6}} {
		if !family.use {
			continue
		}
		for _, dns := range g.dns {
			addresses, err := a.queryDNS(ctx, g, dns, name, family.query)
			if err != nil {
				continue
			}
			for _, addr := range addresses {
				dialCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				conn, err := a.dialGeneration(dialCtx, g, network, netip.AddrPortFrom(addr, port))
				cancel()
				if err == nil {
					return conn, nil
				}
			}
		}
	}
	return nil, errors.Join(errDNS, ctx.Err())
}

func (a *packetAdapter) queryDNS(ctx context.Context, g *generationStack, server netip.AddrPort, name dnsmessage.Name, rr dnsmessage.Type) ([]netip.Addr, error) {
	var id [2]byte
	rand.Read(id[:])
	q := dnsmessage.Question{Name: name, Type: rr, Class: dnsmessage.ClassINET}
	request := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: binary.BigEndian.Uint16(id[:]), RecursionDesired: true},
		Questions: []dnsmessage.Question{q},
	}
	packet, err := request.Pack()
	if err != nil {
		return nil, errDNS
	}
	response, err := a.exchangeDNS(ctx, g, "udp", server, packet)
	if err != nil && ctx.Err() == nil && g.ctx.Err() == nil {
		// A lost datagram gets one retry within the same authenticated generation.
		response, err = a.exchangeDNS(ctx, g, "udp", server, packet)
	}
	if err == nil && response.Truncated {
		response, err = a.exchangeDNS(ctx, g, "tcp", server, packet)
	}
	if err != nil || !response.Response || response.Truncated || response.ID != request.ID ||
		response.RCode != dnsmessage.RCodeSuccess || len(response.Questions) != 1 ||
		!strings.EqualFold(response.Questions[0].Name.String(), name.String()) ||
		response.Questions[0].Type != rr || response.Questions[0].Class != q.Class {
		return nil, errDNS
	}
	// Only follow answer owners on the queried name's CNAME chain.
	var result []netip.Addr
	for range 8 {
		next := name
		for _, answer := range response.Answers {
			if !strings.EqualFold(answer.Header.Name.String(), name.String()) || answer.Header.Class != q.Class {
				continue
			}
			switch v := answer.Body.(type) {
			case *dnsmessage.CNAMEResource:
				next = v.CNAME
			case *dnsmessage.AResource:
				if rr == dnsmessage.TypeA {
					result = append(result, netip.AddrFrom4(v.A))
				}
			case *dnsmessage.AAAAResource:
				if rr == dnsmessage.TypeAAAA {
					result = append(result, netip.AddrFrom16(v.AAAA))
				}
			}
		}
		if len(result) != 0 || next == name {
			return result, nil
		}
		name = next
	}
	return nil, errDNS
}

func (a *packetAdapter) exchangeDNS(ctx context.Context, g *generationStack, network string, server netip.AddrPort, packet []byte) (dnsmessage.Message, error) {
	var response dnsmessage.Message
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, err := a.dialGeneration(ctx, g, network, server)
	if err != nil {
		return response, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var buf [4096]byte
	if network == "tcp" {
		packet = append(binary.BigEndian.AppendUint16(nil, uint16(len(packet))), packet...)
	}
	if _, err := conn.Write(packet); err != nil {
		return response, err
	}
	if network == "udp" {
		n, err := conn.Read(buf[:])
		if err != nil {
			return response, err
		}
		err = response.Unpack(buf[:n])
		return response, err
	}
	if _, err := io.ReadFull(conn, buf[:2]); err != nil {
		return response, err
	}
	n := int(binary.BigEndian.Uint16(buf[:2]))
	if n > len(buf) {
		return response, errDNS
	}
	if _, err := io.ReadFull(conn, buf[:n]); err != nil {
		return response, err
	}
	err = response.Unpack(buf[:n])
	return response, err
}
