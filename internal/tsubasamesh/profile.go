// Package tsubasamesh is a separate administrator-controlled isolated mesh
// service, never a Tsubasa inbound or ordinary user subscription.
package tsubasamesh

import (
	"errors"
	"net/netip"
	"path/filepath"
	"regexp"
	"strings"
)

const maxPeers = 16

var (
	profileIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,48}$`)
	interfacePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,15}$`)
	selfIDPattern    = regexp.MustCompile(`^[a-f0-9]{16}$`)
)

// Profile is fixed by an administrator outside the web API. Mesh users
// cannot supply executable, namespace, state directory or route settings.
type Profile struct {
	ID, AdminRoot, Binary, Launcher, NamespacePath, GuardBinary string
	ExpectedSelfID, WireInterface, WireAddress                  string
	ListenPort                                                  int
	TunnelAddress                                               string
	AllowedPeerEndpoints                                        []string
	ShareTCPPorts                                               []int
}

func (p Profile) StateDir() string { return filepath.Join(p.AdminRoot, p.ID) }

func (p Profile) Validate() error {
	if !profileIDPattern.MatchString(p.ID) || !selfIDPattern.MatchString(p.ExpectedSelfID) ||
		!interfacePattern.MatchString(p.WireInterface) || p.WireInterface == "lo" {
		return errors.New("invalid fixed Tsubasa mesh profile identity")
	}
	for _, path := range []string{p.AdminRoot, p.Binary, p.Launcher, p.NamespacePath, p.GuardBinary} {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.IndexByte(path, 0) >= 0 || path == string(filepath.Separator) {
			return errors.New("mesh requires administrator-provisioned absolute paths")
		}
	}
	if len(filepath.Join(p.StateDir(), "control.sock")) >= 104 {
		return errors.New("mesh private control socket path is too long")
	}
	wire, err := netip.ParsePrefix(p.WireAddress)
	if err != nil || !privateHost(wire, 24, 30) {
		return errors.New("mesh requires a fixed usable private IPv4 wire host /24 through /30")
	}
	tunnel, err := netip.ParsePrefix(p.TunnelAddress)
	if err != nil || !privateHost(tunnel, 24, 30) || tunnel.Overlaps(wire) {
		return errors.New("mesh requires a distinct private IPv4 tunnel host /24 through /30")
	}
	if p.ListenPort < 1 || p.ListenPort > 65535 {
		return errors.New("invalid mesh UDP listen port")
	}
	if len(p.AllowedPeerEndpoints) < 1 || len(p.AllowedPeerEndpoints) > maxPeers {
		return errors.New("mesh requires one to 16 explicit authorized wire endpoints")
	}
	peers := make(map[netip.AddrPort]bool)
	for _, raw := range p.AllowedPeerEndpoints {
		ap, err := netip.ParseAddrPort(raw)
		if err != nil || ap.Port() == 0 || ap.String() != raw || !ap.Addr().Is4() ||
			!wire.Contains(ap.Addr()) || ap.Addr() == wire.Addr() || ap.Addr() == wire.Masked().Addr() ||
			!wire.Contains(ap.Addr().Next()) || peers[ap] {
			return errors.New("invalid or duplicate mesh peer endpoint on the authorized wire subnet")
		}
		peers[ap] = true
	}
	if len(p.ShareTCPPorts) < 1 || len(p.ShareTCPPorts) > maxPeers {
		return errors.New("mesh requires one to 16 explicitly authorized local TCP service ports")
	}
	ports := make(map[int]bool)
	for _, port := range p.ShareTCPPorts {
		if port < 1 || port > 65535 || ports[port] {
			return errors.New("invalid or duplicate mesh TCP service port")
		}
		ports[port] = true
	}
	return nil
}

func privateHost(p netip.Prefix, min, max int) bool {
	return p.IsValid() && p.Addr().Is4() && p.Addr().IsPrivate() && p.Masked().Addr().IsPrivate() &&
		p.Bits() >= min && p.Bits() <= max && p.Addr() != p.Masked().Addr() && p.Contains(p.Addr().Next())
}
