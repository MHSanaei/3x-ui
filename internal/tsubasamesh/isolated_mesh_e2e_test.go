//go:build linux

package tsubasamesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This test is destructive only inside a disposable no-NIC VM explicitly
// provisioned by the test harness. It never creates a host namespace/bridge,
// uses a live endpoint, or runs merely because the host has CAP_NET_ADMIN.
// Run separately for the externally supplied, verified 313.33 and 313.43.
func TestIsolatedManagedMeshE2E(t *testing.T) {
	if os.Getenv("TSUBASA_MESH_ISOLATED_E2E") != "1" {
		t.Skip("requires explicit disposable mesh guest")
	}
	mark, e := os.ReadFile("/etc/tsubasa-isolated-e2e")
	if e != nil || string(mark) != "disposable-no-external-network\n" || os.Geteuid() != 0 {
		t.Fatal("isolated guest marker/root required")
	}
	core := meshFixtureExecutable(t, "TSUBASA_TEST_BINARY")
	launcher := meshFixtureExecutable(t, "TSUBASA_TEST_MESH_LAUNCHER")
	nft := meshFixtureExecutable(t, "TSUBASA_TEST_NFT")
	httpFixture := meshFixtureExecutable(t, "TSUBASA_TEST_MESH_HTTP")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	// Preprovisioned private L2, no addresses on guest host bridge and no default
	// routes. Reject any extra guest NIC or namespace before calling nft.
	ifaces, e := os.ReadDir("/sys/class/net")
	if e != nil {
		t.Fatal("guest NIC inventory unavailable")
	}
	allow := map[string]bool{"lo": true, "meshbr0": true, "mesa": true, "mesb": true, "mesc": true}
	if len(ifaces) != len(allow) {
		t.Fatal("unexpected guest interface count")
	}
	for _, i := range ifaces {
		if !allow[i.Name()] {
			t.Fatal("unexpected guest interface")
		}
	}
	if got := meshRun(t, ctx, "ip", "netns", "list"); len(strings.Fields(got)) == 0 {
		t.Fatal("private namespaces missing")
	}
	for _, ns := range []string{"ma", "mb", "mc"} {
		for _, family := range []string{"-4", "-6"} {
			if meshRun(t, ctx, "ip", "-n", ns, family, "route", "show", "default") != "" {
				t.Fatal("namespace default route present")
			}
		}
		if meshRun(t, ctx, "ip", "netns", "pids", ns) != "" {
			t.Fatal("namespace not empty")
		}
		if meshRun(t, ctx, "ip", "netns", "exec", ns, "sysctl", "-n", "net.ipv4.ip_forward") != "0" {
			t.Fatal("namespace forwarding enabled")
		}
	}
	for _, family := range []string{"-4", "-6"} {
		if meshRun(t, ctx, "ip", family, "route", "show", "default") != "" {
			t.Fatal("guest default route present")
		}
	}
	if meshRun(t, ctx, "ip", "-4", "addr", "show", "dev", "meshbr0") != "" && strings.Contains(meshRun(t, ctx, "ip", "-4", "addr", "show", "dev", "meshbr0"), " inet ") {
		t.Fatal("guest bridge address present")
	}
	root, e := os.MkdirTemp("/root", "mesh-e2e-")
	if e != nil {
		t.Fatal("private fixture directory unavailable")
	}
	t.Cleanup(func() {
		if e := os.RemoveAll(root); e != nil {
			t.Error("fixture directory cleanup failed")
		}
	})
	for _, name := range []string{"a", "b", "c", "bad", "replay"} {
		if os.Mkdir(filepath.Join(root, name), 0o700) != nil {
			t.Fatal("fixture identity directory unavailable")
		}
	}
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	p := Profile{
		ID: "a", AdminRoot: root, Binary: core, Launcher: launcher, GuardBinary: nft, NamespacePath: "/run/netns/ma",
		ExpectedSelfID: "1111111111111111", WireInterface: "a0", WireAddress: "10.222.10.1/24", ListenPort: 16400, TunnelAddress: "10.253.1.1/24",
		AllowedPeerEndpoints: []string{"10.222.10.2:16401", "10.222.10.3:16402"}, ShareTCPPorts: []int{18080},
	}
	// Genesis key is deliberately discarded, never logged or used as a control
	// override. The anchor ID is read from the actual trusted local core once,
	// then that bootstrap child exits before the manager owns a new generation.
	meshRunSecret(t, ctx, core, "mesh", "new", a, "anchor", "-can", "relay,open,admit")
	meshRun(t, ctx, core, "mesh", "change", a, "anchor", "-at", "10.222.10.1:16400")
	guard, e := GuardRules(p)
	if e != nil {
		t.Fatal("fixed fixture guard unavailable")
	}
	guardPath := filepath.Join(root, "guard.nft")
	if os.WriteFile(guardPath, []byte(guard), 0o600) != nil {
		t.Fatal("cannot stage guard")
	}
	if strings.Contains(meshRun(t, ctx, "ip", "netns", "exec", "ma", nft, "-j", "-s", "list", "ruleset"), `"table"`) {
		t.Fatal("anchor namespace already has guard")
	}
	meshRun(t, ctx, "ip", "netns", "exec", "ma", nft, "-f", guardPath)
	t.Cleanup(func() {
		meshRun(t, context.Background(), "ip", "netns", "exec", "ma", nft, "delete", "table", "inet", guardTable)
	})
	bootstrap := meshFixtureNode(t, "ma", core, a, meshTUN, "10.253.1.1/24", "10.222.10.1:16400")
	initial := meshWaitMap(t, ctx, a, func(m meshMap) bool {
		return len(m.nodes) == 1 && m.nodes[0].Local && m.nodes[0].Active && m.nodes[0].Role == "anchor"
	})
	p.ExpectedSelfID = initial.SelfID
	bootstrap.stop(t)
	meshWait(t, ctx, func() bool { return meshSocketAbsent(a) && meshRun(t, ctx, "ip", "netns", "pids", "ma") == "" }, "bootstrap cleanup")
	// Remove bootstrap compatibility fixture peers, not the genesis identity.
	if e := os.Remove(filepath.Join(a, "fixture-peers.toml")); e != nil {
		t.Fatal("bootstrap peers cleanup failed")
	}
	// Exercise the same trusted administrator file loader used by the panel
	// startup path, with the actual pinned genesis ID and fixture-only paths.
	profilePath := filepath.Join(root, "configured-profile.json")
	profileJSON, e := json.Marshal(p)
	if e != nil || os.WriteFile(profilePath, profileJSON, 0o600) != nil {
		t.Fatal("cannot stage trusted mesh profile")
	}
	t.Setenv(configuredProfileEnv, profilePath)
	loaded, configured, e := LoadConfiguredProfile()
	if e != nil || !configured || !reflect.DeepEqual(p, loaded) {
		t.Fatal("trusted configured mesh profile changed or was rejected")
	}
	p = loaded
	var manager Manager
	t.Cleanup(func() {
		if e := manager.Stop(context.Background()); e != nil {
			t.Error("owned manager cleanup failed")
		}
	})
	if e := manager.Start(ctx, p); e != nil {
		t.Fatalf("owned manager startup: %v", e)
	}
	status, e := manager.Status(ctx)
	if e != nil || status.SelfID != p.ExpectedSelfID {
		t.Fatal("pinned manager status failed")
	}
	if _, e = manager.ShareTCP(ctx, 18081); e == nil {
		t.Fatal("unapproved TCP share accepted")
	}
	if e = manager.Revoke(ctx, p.ExpectedSelfID); e == nil {
		t.Fatal("anchor revoke accepted")
	}
	if _, e = manager.Status(ctx); e != nil {
		t.Fatal("denied requests disrupted verified anchor")
	}
	// Wrong token must not initialize or enter any node.
	if meshSecretCall(ctx, core, "mesh", "join", filepath.Join(root, "bad"), "tsubasa-join:invalid-fixture-only", "-name", "stranger") == nil {
		t.Fatal("invalid invite accepted")
	}
	// Test even the actual refused ordinary peer's generated synthetic password.
	// Read from our private runtime fixture, never put it into command logs.
	peerFile := filepath.Join(manager.runtimeDir, "peers.toml")
	raw, e := os.ReadFile(peerFile)
	if e != nil {
		t.Fatal("refused peer fixture inaccessible")
	}
	secret := ""
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "password = ") {
			secret = strings.Trim(strings.TrimPrefix(line, "password = "), "\"")
		}
	}
	if len(secret) != 64 {
		t.Fatal("invalid refused peer fixture")
	}
	denied := meshStart(t, []string{"TSUBASA_PASSWORD=" + secret}, "ip", "netns", "exec", "mb", core, "-mode", "client", "-tun", "deniedpeer", "-tun-addr", "10.253.1.2/24", "-server", "10.222.10.1:16400", "-transport", "udp", "-routes", "10.253.1.0/24", "-fec", "-obfs")
	meshWait(t, ctx, func() bool { return meshCmdOK(ctx, "ip", "-n", "mb", "link", "show", "deniedpeer") }, "refused peer tunnel startup")
	for range 5 {
		if meshCmdOK(ctx, "ip", "netns", "exec", "mb", "ping", "-c1", "-W1", "10.253.1.1") {
			t.Fatal("ordinary refused peer obtained tunnel access")
		}
		time.Sleep(time.Second)
	}
	denied.stop(t)
	if meshCmdOK(ctx, "ip", "-n", "mb", "link", "show", "deniedpeer") {
		t.Fatal("refused peer TUN leaked")
	}
	invite, e := manager.InviteRelay(ctx)
	if e != nil || invite.Role != "relay" || invite.Line == "" {
		t.Fatal("typed relay invitation failed")
	}
	if second, e := manager.InviteRelay(ctx); e == nil || second.Line != "" {
		t.Fatal("duplicate pending invitation issued")
	}
	if s, e := manager.Status(ctx); e != nil || len(s.Pending) != 1 || s.Pending[0].ID != invite.ID {
		t.Fatal("pending invitation policy disrupted anchor")
	}
	meshRunSecret(t, ctx, core, "mesh", "join", b, invite.Line, "-name", "limited")
	bp := meshFixtureNode(t, "mb", core, b, "meshb", "10.253.2.1/24", "10.222.10.2:16401")
	limited := meshWaitManagedNode(t, ctx, &manager, "limited", "relay", 0)
	if meshSecretCall(ctx, core, "mesh", "invite", b, "-can", "relay") == nil {
		t.Fatal("limited node gained admit rights")
	}
	// Consume once: replay syntax may parse, but replay identity must never be
	// admitted by the live anchor even after a handshake opportunity.
	replayDir := filepath.Join(root, "replay")
	if meshSecretCall(ctx, core, "mesh", "join", replayDir, invite.Line, "-name", "replay") == nil {
		rp := meshFixtureNode(t, "mc", core, replayDir, "meshc", "10.253.3.1/24", "10.222.10.3:16402")
		meshWait(t, ctx, func() bool { c := &Control{dir: replayDir}; _, e := c.call(ctx, "GET", nil); return e == nil }, "replay control socket")
		for range 8 {
			time.Sleep(time.Second)
			s, e := manager.Status(ctx)
			if e != nil {
				t.Fatal("anchor status during replay unavailable")
			}
			for _, n := range s.Nodes {
				if n.Name == "replay" && n.Active {
					t.Fatal("single-use token replay admitted")
				}
			}
		}
		rp.stop(t)
	}
	hp := meshStart(t, nil, "ip", "netns", "exec", "ma", httpFixture)
	meshWait(t, ctx, func() bool { return meshHTTP(ctx, "ma", "127.0.0.1", 18080) == "MESH-ALLOWED" }, "local allowed fixture service")
	// Adjacent endpoint is listening (independent helper binds both), but guard
	// blocks even local loopback access. A listening socket is not a share.
	listening := false
	for _, line := range strings.Split(meshRun(t, ctx, "ip", "netns", "exec", "ma", "cat", "/proc/net/tcp"), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 3 && strings.HasSuffix(fields[1], ":46A1") && fields[3] == "0A" {
			listening = true
		}
	}
	if !listening {
		t.Fatal("adjacent fixture service is not listening")
	}
	if meshHTTP(ctx, "ma", "127.0.0.1", 18081) != "" {
		t.Fatal("guard permitted adjacent local service")
	}
	share, e := manager.ShareTCP(ctx, 18080)
	if e != nil || share.Role != "guest" || share.SharedTCPPort != 18080 || share.Line == "" {
		t.Fatal("typed scoped share failed")
	}
	meshRunSecret(t, ctx, core, "mesh", "join", c, share.Line, "-name", "guest")
	cp := meshFixtureNode(t, "mc", core, c, "meshc", "10.253.3.1/24", "10.222.10.3:16402")
	guest := meshWaitManagedNode(t, ctx, &manager, "guest", "guest", 18080)
	target := meshAnchorAddress(t, ctx, core, c)
	meshWait(t, ctx, func() bool { return meshHTTP(ctx, "mc", target, 18080) == "MESH-ALLOWED" }, "scoped service route")
	meshDenyHTTP(t, ctx, "mc", target, 18081)
	meshDenyHTTP(t, ctx, "mb", target, 18080)
	if meshSecretCall(ctx, core, "mesh", "invite", c, "-can", "admit") == nil {
		t.Fatal("guest gained admit rights")
	}
	if e = manager.Revoke(ctx, guest.ID); e != nil {
		t.Fatalf("typed exact revoke: %v", e)
	}
	meshWaitRevoked(t, ctx, &manager, guest.ID)
	meshDenyHTTP(t, ctx, "mc", target, 18080)
	if e = manager.Revoke(ctx, limited.ID); e != nil {
		t.Fatal("typed limited revoke failed")
	}
	meshWaitRevoked(t, ctx, &manager, limited.ID)
	cp.stop(t)
	bp.stop(t)
	hp.stop(t)
	// Tamper only the disposable A guard. The running manager must fail closed
	// for the next operation, not expose another invitation or continue service.
	meshRun(t, ctx, "ip", "netns", "exec", "ma", nft, "add", "rule", "inet", guardTable, "input", "accept")
	if _, e = manager.Status(ctx); e == nil {
		t.Fatal("manager accepted tampered guard")
	}
	if _, e = manager.InviteRelay(ctx); e == nil {
		t.Fatal("manager minted invitation after guard tamper")
	}
	meshWait(t, ctx, func() bool { return meshRun(t, ctx, "ip", "netns", "pids", "ma") == "" }, "guard tamper owned process shutdown")
	if e = manager.Stop(ctx); e != nil {
		t.Fatalf("stop after guard tamper: %v", e)
	}
	for _, pair := range [][2]string{{"ma", meshTUN}, {"mb", "meshb"}, {"mc", "meshc"}} {
		if meshCmdOK(ctx, "ip", "-n", pair[0], "link", "show", pair[1]) || meshRun(t, ctx, "ip", "netns", "pids", pair[0]) != "" {
			t.Fatal("owned process/TUN leaked")
		}
	}
	for _, dir := range []string{a, b, c} {
		if !meshSocketAbsent(dir) {
			t.Fatal("control socket leaked")
		}
	}
	if _, e = os.Stat(a); e != nil {
		t.Fatal("persistent anchor identity was removed")
	}
	leftovers, e := filepath.Glob(filepath.Join(root, ".mesh-runtime-*"))
	if e != nil || len(leftovers) != 0 {
		t.Fatal("private runtime artifacts leaked")
	}
}

func meshFixtureExecutable(t *testing.T, key string) string {
	t.Helper()
	v := os.Getenv(key)
	if !strings.HasPrefix(v, "/test/") || filepath.Clean(v) != v {
		t.Fatalf("fixture executable %s must be under /test", key)
	}
	resolved, e := trustedExecutable(v)
	if e != nil {
		t.Fatalf("fixture executable %s untrusted", key)
	}
	return resolved
}

func meshRun(t *testing.T, ctx context.Context, path string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = cleanLauncherEnv()
	b, e := cmd.Output()
	if e != nil {
		t.Fatalf("fixture command %s failed (output suppressed): %v", filepath.Base(path), e)
	}
	return strings.TrimSpace(string(b))
}

func meshSecretCall(ctx context.Context, path string, args ...string) error {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = cleanLauncherEnv()
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

func meshRunSecret(t *testing.T, ctx context.Context, path string, args ...string) {
	t.Helper()
	if meshSecretCall(ctx, path, args...) != nil {
		t.Fatal("private fixture command failed")
	}
}

func meshCmdOK(ctx context.Context, path string, args ...string) bool {
	return meshSecretCall(ctx, path, args...) == nil
}

type meshFixtureProcess struct {
	cmd     *exec.Cmd
	done    chan error
	stopped bool
}

func meshStart(t *testing.T, env []string, path string, args ...string) *meshFixtureProcess {
	t.Helper()
	cmd := exec.Command(path, args...)
	cmd.Env = append(cleanLauncherEnv(), env...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if cmd.Start() != nil {
		t.Fatal("fixture process start failed")
	}
	p := &meshFixtureProcess{cmd: cmd, done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() { p.stop(t) })
	return p
}

func (p *meshFixtureProcess) stop(t *testing.T) {
	t.Helper()
	if p.stopped {
		return
	}
	p.stopped = true
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
		return
	case <-time.After(5 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
		t.Error("fixture process required forced stop")
	}
}

func meshFixtureNode(t *testing.T, ns, core, dir, tun, addr, listen string) *meshFixtureProcess {
	t.Helper()
	peerPath := filepath.Join(dir, "fixture-peers.toml")
	if os.WriteFile(peerPath, []byte("[mesh_only_refused]\npassword = \"fixture-only-unused-peer\"\nips = [\"none\"]\nrefuse = \"mesh-only\"\n"), 0o600) != nil {
		t.Fatal("fixture peer file unavailable")
	}
	return meshStart(t, nil, "ip", "netns", "exec", ns, core, "-mode", "server", "-tun", tun, "-tun-addr", addr, "-listen", listen, "-transport", "udp", "-mesh", dir, "-peers", peerPath, "-streams", "-multi", "-fec", "-firewall=false")
}

func meshWait(t *testing.T, ctx context.Context, predicate func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		if predicate() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

func meshSocketAbsent(dir string) bool {
	_, e := os.Lstat(filepath.Join(dir, "control.sock"))
	return errors.Is(e, os.ErrNotExist)
}

func meshWaitMap(t *testing.T, ctx context.Context, dir string, predicate func(meshMap) bool) meshMap {
	t.Helper()
	var m meshMap
	c := &Control{dir: dir}
	meshWait(t, ctx, func() bool {
		raw, e := c.call(ctx, "GET", nil)
		if e != nil {
			return false
		}
		m, e = decodeMap(raw)
		return e == nil && predicate(m)
	}, "official local mesh map")
	return m
}

func meshWaitManagedNode(t *testing.T, ctx context.Context, m *Manager, name, role string, port int) Node {
	t.Helper()
	var out Node
	meshWait(t, ctx, func() bool {
		s, e := m.Status(ctx)
		if e != nil || len(s.Pending) != 0 {
			return false
		}
		for _, n := range s.Nodes {
			if n.Name == name && n.Role == role && n.Active && !n.Revoked && n.SharedTCPPort == port {
				out = n
				return true
			}
		}
		return false
	}, "typed node admission")
	return out
}

func meshWaitRevoked(t *testing.T, ctx context.Context, m *Manager, id string) {
	t.Helper()
	meshWait(t, ctx, func() bool {
		s, e := m.Status(ctx)
		if e != nil {
			return false
		}
		for _, n := range s.Nodes {
			if n.ID == id && n.Revoked && !n.Active && n.SharedTCPPort == 0 {
				return true
			}
		}
		return false
	}, "typed revoke tombstone")
}

func meshAnchorAddress(t *testing.T, ctx context.Context, core, dir string) string {
	t.Helper()
	var target string
	meshWait(t, ctx, func() bool {
		show := meshRun(t, ctx, core, "mesh", "show", dir)
		for _, line := range strings.Split(show, "\n") {
			f := strings.Fields(line)
			if len(f) > 2 && f[0] == "anchor" {
				a, e := netip.ParseAddr(f[1])
				if e == nil && a.Is4() && a.IsPrivate() {
					target = a.String()
					return true
				}
			}
		}
		return false
	}, "guest anchor route")
	return target
}

func meshHTTP(ctx context.Context, ns, target string, port int) string {
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", ns, "curl", "--noproxy", "*", "--max-time", "2", "-fsS", fmt.Sprintf("http://%s:%d/", target, port))
	cmd.Env = cleanLauncherEnv()
	b, e := cmd.Output()
	if e != nil {
		return ""
	}
	if len(b) == 0 {
		return "UNEXPECTED-EMPTY-SUCCESS"
	}
	return strings.TrimSpace(string(b))
}

func meshDenyHTTP(t *testing.T, ctx context.Context, ns, target string, port int) {
	t.Helper()
	for range 6 {
		if meshHTTP(ctx, ns, target, port) != "" {
			t.Fatal("unauthorized HTTP request succeeded")
		}
		time.Sleep(200 * time.Millisecond)
	}
}
