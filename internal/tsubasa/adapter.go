// Package tsubasa manages one administrator-supplied Tsubasa process on Linux.
package tsubasa

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Client identifies one independently authenticated client and its fixed tunnel addresses.
type Client struct {
	Name, Password, IP string
	IPv6               string `json:"ipv6,omitempty"`
}

// Config describes a bounded listener, private IPv4 and optional ULA IPv6 subnet, and gateway.
// A caller must obtain and trust the external binary independently.
type Config struct {
	Binary          string
	ListenIP        string
	Port            int
	TunnelAddress   string
	TunnelAddressV6 string `json:"tunnelAddressV6,omitempty"`
	Gateway         bool
	Clients         []Client
	Server          *ServerOptions `json:"server,omitempty"`
	Link            *LinkOptions   `json:"link,omitempty"`
	Carry           *CarryOptions  `json:"carry,omitempty"`
}

var validName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (c Config) Validate() error {
	if !filepath.IsAbs(c.Binary) {
		return errors.New("binary must be an explicit absolute path")
	}
	return c.validateRoster(true)
}

func (c Config) validateRoster(requireClients bool) error {
	if c.Server != nil && c.Server.Gateway != nil && *c.Server.Gateway != c.Gateway {
		return errors.New("conflicting Tsubasa gateway configuration")
	}
	if err := c.Server.validate(); err != nil {
		return err
	}
	if err := c.Link.ValidateTransport(c.Server.transport()); err != nil {
		return err
	}
	if _, _, err := ListenPortRange(c.Port, c.Server); err != nil {
		return err
	}
	if err := ValidateCarryOptions(c.Carry, c.Port, c.Server, c.Clients); err != nil {
		return err
	}
	if c.ListenIP != "" {
		a, err := netip.ParseAddr(c.ListenIP)
		if err != nil || a.Zone() != "" {
			return errors.New("listen IP must be a plain IP address")
		}
		if pinned, ok := c.Link.PinnedIPv4(); ok && pinned == a.Unmap() {
			return errors.New("Tsubasa QUIC fallback must not match its listening address")
		}
	}
	p, err := netip.ParsePrefix(c.TunnelAddress)
	if err != nil || !p.Addr().Is4() || p.Bits() > 30 || p.Bits() < 16 {
		return errors.New("tunnel address must be an IPv4 /16 through /30 prefix")
	}
	v6, err := parseTunnelIPv6(c.TunnelAddressV6)
	if err != nil {
		return err
	}
	network := p.Masked()
	server := p.Addr()
	// Restrict tunnel routes to private IPv4. A public subnet risks hijacking host traffic.
	if !network.Addr().IsPrivate() || !server.IsPrivate() {
		return errors.New("Tsubasa subnet must use private IPv4")
	}
	isBroadcast := func(a netip.Addr) bool { return !network.Contains(a.Next()) }
	if server == network.Addr() || isBroadcast(server) {
		return errors.New("server must have a usable tunnel address")
	}
	if (requireClients && len(c.Clients) < 1) || len(c.Clients) > 64 {
		return errors.New("one to 64 clients required")
	}
	names, ips, passwords := map[string]bool{}, map[netip.Addr]bool{}, map[string]bool{}
	for _, cl := range c.Clients {
		if !validName.MatchString(cl.Name) || names[cl.Name] {
			return errors.New("invalid or duplicate client name")
		}
		names[cl.Name] = true
		if len(cl.Password) < 16 || strings.IndexFunc(cl.Password, func(r rune) bool { return unicode.IsControl(r) || !unicode.IsPrint(r) }) >= 0 || passwords[cl.Password] {
			return errors.New("client passwords must be unique, printable and at least 16 bytes")
		}
		passwords[cl.Password] = true
		a, e := netip.ParseAddr(cl.IP)
		if e != nil || !a.Is4() || !network.Contains(a) || a == server || a == network.Addr() || isBroadcast(a) || ips[a] {
			return errors.New("invalid or duplicate client tunnel address")
		}
		ips[a] = true
		if v6.IsValid() {
			a6, e := netip.ParseAddr(cl.IPv6)
			if e != nil || !a6.Is6() || a6.Is4In6() || a6.Zone() != "" || !v6.Contains(a6) || a6 == v6.Addr() || a6 == v6.Masked().Addr() || ips[a6] {
				return errors.New("invalid or duplicate client tunnel IPv6 address")
			}
			ips[a6] = true
		} else if cl.IPv6 != "" {
			return errors.New("Tsubasa client IPv6 requires an IPv6 tunnel network")
		}
	}
	return nil
}

// Prepared owns a private directory and credentials. It must stay alive until its process is stopped.
type Prepared struct {
	Config                                 Config
	Dir, ConfigPath, PeersPath, SocketPath string
}

func Prepare(root string, c Config) (*Prepared, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	d, err := os.MkdirTemp(root, "tsubasa-")
	if err != nil {
		return nil, err
	}
	p := &Prepared{Config: c, Dir: d, ConfigPath: filepath.Join(d, "server.toml"), PeersPath: filepath.Join(d, "peers.toml"), SocketPath: filepath.Join(d, "control.sock")}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(d)
		}
	}()
	// Upstream's documented flags are represented as TOML keys. No shared password
	// is written or passed through the environment. Control is local Unix socket only.
	first, last, err := ListenPortRange(c.Port, c.Server)
	if err != nil {
		return nil, err
	}
	port := strconv.Itoa(first)
	if last != first {
		port += "-" + strconv.Itoa(last)
	}
	tunAddress := c.TunnelAddress
	if c.TunnelAddressV6 != "" {
		v6, err := parseTunnelIPv6(c.TunnelAddressV6)
		if err != nil {
			return nil, err
		}
		tunAddress += "," + v6.String()
	}
	config := fmt.Sprintf("mode = \"server\"\nlisten = %s\ntun-addr = %s\ngateway = %t\nfirewall = false\nstreams = %t\nfec = true\nmulti = true\npeers = %s\ncontrol = %s\n", strconv.Quote(net.JoinHostPort(c.ListenIP, port)), strconv.Quote(tunAddress), c.Gateway, c.Server.streamsEnabled(), strconv.Quote(p.PeersPath), strconv.Quote("unix:"+p.SocketPath))
	linkTOML, err := c.Link.ServerTOML()
	if err != nil {
		return nil, err
	}
	carryTOML, err := c.Carry.ServerTOML(c.ListenIP, c.Port, c.Server, c.Clients)
	if err != nil {
		return nil, err
	}
	config += c.Server.toml() + linkTOML + carryTOML
	var peers strings.Builder
	for _, cl := range c.Clients {
		addresses := strconv.Quote(cl.IP)
		if cl.IPv6 != "" {
			a6, _ := netip.ParseAddr(cl.IPv6)
			addresses += ", " + strconv.Quote(a6.String())
		}
		fmt.Fprintf(&peers, "[%s]\npassword = %s\nips = [%s]\n\n", cl.Name, strconv.Quote(cl.Password), addresses)
	}
	if err = os.WriteFile(p.ConfigPath, []byte(config), 0o600); err != nil {
		return nil, err
	}
	if err = os.WriteFile(p.PeersPath, []byte(peers.String()), 0o600); err != nil {
		return nil, err
	}
	if len(p.SocketPath) >= 104 {
		return nil, errors.New("Tsubasa control socket path is too long; use a shorter private runtime root")
	}
	ok = true
	return p, nil
}

// Close is only called after Stop and successful process exit. Never use it on a live process.
func (p *Prepared) Close() error { return os.RemoveAll(p.Dir) }

func cleanEnv() []string {
	var e []string
	for _, v := range os.Environ() {
		key, _, _ := strings.Cut(v, "=")
		switch key {
		case "TSUBASA_PASSWORD", "TSUBASA_CARRY_PASSWORD", "TSUBASA_VIA_PASSWORD", "TSUBASA_UP_PASSWORD":
			continue
		default:
			e = append(e, v)
		}
	}
	return e
}

// Check asks the external program to validate its own config. Errors intentionally
// do not include stdout/stderr, which may contain credentials.
func (p *Prepared) Check(ctx context.Context) error {
	cmd := exec.CommandContext(ctx, p.Config.Binary, "-config", p.ConfigPath, "-check")
	cmd.Env = cleanEnv()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("external Tsubasa configuration check failed: %w", err)
	}
	return nil
}

// Links delegates the format to the installed upstream binary. Output is private,
// as the links themselves contain each client's password. No process is started.
func (p *Prepared) Links(ctx context.Context, publicHost string) ([]string, error) {
	if publicHost == "" || strings.ContainsAny(publicHost, " \t\r\n/@?#%") || strings.HasPrefix(publicHost, "-") {
		return nil, errors.New("invalid public hostname")
	}
	if _, e := netip.ParseAddr(publicHost); e != nil {
		for _, v := range strings.Split(publicHost, ".") {
			if v == "" || len(v) > 63 || !regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`).MatchString(v) {
				return nil, errors.New("invalid public hostname")
			}
		}
	}
	cmd := exec.CommandContext(ctx, p.Config.Binary, "-config", p.ConfigPath, "-link", publicHost)
	cmd.Env = cleanEnv()
	cmd.Stderr = io.Discard
	b, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("external Tsubasa link generation failed: %w", err)
	}
	seen := map[string]bool{}
	byPassword := map[string]Client{}
	for _, cl := range p.Config.Clients {
		byPassword[cl.Password] = cl
	}
	prefix, _ := netip.ParsePrefix(p.Config.TunnelAddress)
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		label, suffix, ok := strings.Cut(strings.TrimSpace(line), "tsubasa://")
		if !ok {
			continue
		}
		link := "tsubasa://" + suffix
		u, e := url.Parse(link)
		if e != nil || u.Scheme != "tsubasa" || u.User == nil || !strings.EqualFold(u.Hostname(), publicHost) || u.Port() != strconv.Itoa(p.Config.Port) {
			return nil, errors.New("invalid link from external Tsubasa binary")
		}
		key := u.User.Username()
		cl, known := byPassword[key]
		if !known || seen[key] || (strings.TrimSpace(label) != "" && strings.TrimSpace(label) != cl.Name) || u.Query().Get("ip") != cl.AddressQuery(prefix.Bits()) {
			return nil, errors.New("external Tsubasa link does not match the configured client")
		}
		seen[key] = true
		out = append(out, link)
	}
	if len(out) != len(p.Config.Clients) {
		return nil, errors.New("external Tsubasa binary did not generate exactly one link per client")
	}
	return out, nil
}

// Manager owns the child process. Controller probes its private socket for readiness.
type Manager struct {
	mu    sync.Mutex
	cmd   *exec.Cmd
	done  chan struct{}
	ready atomic.Pointer[string]
}

func (m *Manager) Start(ctx context.Context, p *Prepared) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil {
		return errors.New("Tsubasa process already running")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	m.ready.Store(nil)
	// The child outlives the reconciliation request; Manager.Stop owns its shutdown.
	cmd := exec.CommandContext(context.Background(), p.Config.Binary, "-config", p.ConfigPath)
	cmd.Env = cleanEnv()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	started := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		release := prepareOwnedChild(cmd)
		defer release()
		err := cmd.Start()
		started <- err
		if err != nil {
			return
		}
		_ = cmd.Wait()
		m.mu.Lock()
		m.ready.Store(nil)
		m.cmd = nil
		close(done)
		m.mu.Unlock()
	}()
	if err := <-started; err != nil {
		return fmt.Errorf("could not launch external Tsubasa binary: %w", err)
	}
	m.cmd = cmd
	m.done = done
	return nil
}
func (m *Manager) Running() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.cmd != nil }
func (m *Manager) readyGeneration() string {
	if generation := m.ready.Load(); generation != nil {
		return *generation
	}
	return ""
}

func (m *Manager) markReady(generation string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil || generation == "" {
		return false
	}
	m.ready.Store(&generation)
	return true
}

func (m *Manager) doneSignal() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.done
}

func (m *Manager) pid() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil || m.cmd.Process == nil {
		return 0
	}
	return m.cmd.Process.Pid
}

func (m *Manager) Stop(ctx context.Context) error {
	m.mu.Lock()
	m.ready.Store(nil)
	cmd, done := m.cmd, m.done
	m.mu.Unlock()
	if cmd == nil {
		return nil
	}
	_ = cmd.Process.Signal(os.Interrupt)
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done
		return ctx.Err()
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return errors.New("Tsubasa required forced termination")
	}
}
