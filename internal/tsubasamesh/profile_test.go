package tsubasamesh

import (
	"path/filepath"
	"testing"
)

func fixtureProfile(t *testing.T) Profile {
	t.Helper()
	root := t.TempDir()
	return Profile{
		ID: "anchor", AdminRoot: root, Binary: filepath.Join(root, "tun"),
		Launcher: filepath.Join(root, "launcher"), NamespacePath: filepath.Join(root, "netns"), GuardBinary: filepath.Join(root, "nft"),
		ExpectedSelfID: "9d939e8696f09c3b", WireInterface: "mesh-wire",
		WireAddress: "10.222.10.1/24", ListenPort: 16400, TunnelAddress: "10.253.1.1/24",
		AllowedPeerEndpoints: []string{"10.222.10.2:16401"},
		ShareTCPPorts:        []int{18080},
	}
}

func TestMeshProfileValidation(t *testing.T) {
	p := fixtureProfile(t)
	// Windows TempDir can exceed Unix socket path limits; use a short absolute
	// root only for pure-profile validation, with no filesystem access here.
	root := filepath.VolumeName(p.AdminRoot) + string(filepath.Separator)
	p.AdminRoot = filepath.Join(root, "mesh")
	p.Binary = filepath.Join(root, "bin", "tun")
	p.Launcher = filepath.Join(root, "bin", "launcher")
	p.NamespacePath = filepath.Join(root, "run", "ns")
	p.GuardBinary = filepath.Join(root, "bin", "nft")
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*Profile){
		"path traversal":        func(p *Profile) { p.ID = "../other" },
		"unknown identity":      func(p *Profile) { p.ExpectedSelfID = "" },
		"relative launcher":     func(p *Profile) { p.Launcher = "launcher" },
		"loopback wire":         func(p *Profile) { p.WireInterface = "lo" },
		"public wire":           func(p *Profile) { p.WireAddress = "203.0.113.1/24" },
		"wire network":          func(p *Profile) { p.WireAddress = "10.222.10.0/24" },
		"wire broadcast":        func(p *Profile) { p.WireAddress = "10.222.10.255/24" },
		"overlap tunnel":        func(p *Profile) { p.TunnelAddress = "10.222.10.3/24" },
		"public tunnel":         func(p *Profile) { p.TunnelAddress = "198.51.100.1/24" },
		"port zero":             func(p *Profile) { p.ListenPort = 0 },
		"no endpoints":          func(p *Profile) { p.AllowedPeerEndpoints = nil },
		"endpoint hostname":     func(p *Profile) { p.AllowedPeerEndpoints = []string{"example.net:443"} },
		"endpoint outside wire": func(p *Profile) { p.AllowedPeerEndpoints = []string{"10.223.0.1:16401"} },
		"endpoint self":         func(p *Profile) { p.AllowedPeerEndpoints = []string{"10.222.10.1:16400"} },
		"endpoint broadcast":    func(p *Profile) { p.AllowedPeerEndpoints = []string{"10.222.10.255:16401"} },
		"endpoint duplicate":    func(p *Profile) { p.AllowedPeerEndpoints = []string{"10.222.10.2:16401", "10.222.10.2:16401"} },
		"share duplicate":       func(p *Profile) { p.ShareTCPPorts = []int{18080, 18080} },
		"share missing":         func(p *Profile) { p.ShareTCPPorts = nil },
	} {
		t.Run(name, func(t *testing.T) {
			bad := p
			mut(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatal("unsafe fixed profile accepted")
			}
		})
	}
}
