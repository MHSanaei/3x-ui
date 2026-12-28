//go:build linux

package tsubasamesh

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const mutationMarker = ".panel-mutation-pending"

type ownedMeshProcess struct {
	pid        int
	startTicks uint64
	netns      namespaceIdentity
}

// Manager owns one process generation and persistent profile lock. It never
// adopts or stops an external process, or removes mesh identity state.
type Manager struct {
	mu         sync.Mutex
	profile    Profile
	runtimeDir string
	lock       *os.File
	child      *exec.Cmd
	done       chan struct{}
	identity   ownedMeshProcess
	control    *Control
	plan       launchPlan
}

func readProcessTicks(pid int) (uint64, error) {
	bad := errors.New("cannot verify owned mesh process start identity")
	if pid <= 0 {
		return 0, bad
	}
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, bad
	}
	row := string(raw)
	open, close := strings.IndexByte(row, '('), strings.LastIndexByte(row, ')')
	if open <= 0 || close <= open || strings.TrimSpace(row[:open]) != strconv.Itoa(pid) {
		return 0, bad
	}
	fields := strings.Fields(row[close+1:])
	if len(fields) <= 19 || len(fields[0]) != 1 || !strings.Contains("RSDZTWtXxKWPIN", fields[0]) {
		return 0, bad
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil || ticks == 0 {
		return 0, bad
	}
	return ticks, nil
}

func verifyExecutable(pid int, binary string) bool {
	onDisk, err := os.Stat(binary)
	if err != nil {
		return false
	}
	running, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	return err == nil && os.SameFile(onDisk, running)
}

func verifyOwnedUDP(pid int, p Profile) bool {
	root := filepath.Join("/proc", strconv.Itoa(pid))
	files, err := os.ReadDir(filepath.Join(root, "fd"))
	if err != nil {
		return false
	}
	owned := map[string]bool{}
	for _, row := range files {
		link, err := os.Readlink(filepath.Join(root, "fd", row.Name()))
		if err == nil && strings.HasPrefix(link, "socket:[") && strings.HasSuffix(link, "]") {
			owned[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")] = true
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "net", "udp"))
	if err != nil {
		return false
	}
	wire, _ := netip.ParsePrefix(p.WireAddress)
	addr := wire.Addr().As4()
	local := fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(addr[:]), p.ListenPort)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 10 && fields[1] == local && fields[3] == "07" && owned[fields[9]] {
			return true
		}
	}
	return false
}

func peerSocketOwned(ctx context.Context, socket string, pid int) bool {
	if validateMeshSocket(socket) != nil {
		return false
	}
	d := net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return false
	}
	defer conn.Close()
	u, ok := conn.(*net.UnixConn)
	if !ok {
		return false
	}
	raw, err := u.SyscallConn()
	if err != nil {
		return false
	}
	var cred *unix.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || sockErr != nil || cred == nil {
		return false
	}
	return int(cred.Pid) == pid && cred.Uid == uint32(os.Geteuid())
}

func (m *Manager) liveLocked(ctx context.Context) bool {
	if m.child == nil || m.identity.pid == 0 || m.done == nil {
		return false
	}
	select {
	case <-m.done:
		return false
	default:
	}
	pid := m.identity.pid
	ticks, err := readProcessTicks(pid)
	if err != nil || ticks != m.identity.startTicks {
		return false
	}
	id, err := processNamespace(filepath.Join("/proc", strconv.Itoa(pid), "ns", "net"))
	return err == nil && id == m.identity.netns && verifyExecutable(pid, m.profile.Binary) &&
		verifyOwnedUDP(pid, m.profile) && peerSocketOwned(ctx, filepath.Join(m.profile.StateDir(), "control.sock"), pid)
}

func validatePersistentState(dir string) error {
	if validateMeshStateDir(dir) != nil {
		return errors.New("invalid private mesh identity directory")
	}
	count := 0
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return errors.New("cannot inspect private mesh identity state")
		}
		count++
		info, err := os.Lstat(path)
		if count > 512 || err != nil || !meshOwner(info) || info.Mode().Perm()&0o077 != 0 ||
			!info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("mesh identity state must be private and contain no symlinks or sockets")
		}
		return nil
	})
}

func lockProfile(dir string) (*os.File, error) {
	fd, err := unix.Open(filepath.Join(dir, ".panel.lock"), unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, errors.New("cannot lock private mesh state")
	}
	f := os.NewFile(uintptr(fd), "mesh-lock")
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !meshOwner(info) || info.Mode().Perm() != 0o600 ||
		unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		_ = f.Close()
		return nil, errors.New("mesh state is already owned or not private")
	}
	return f, nil
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func writePrivate(path, value string) error {
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "mesh-private")
	_, err = f.WriteString(value)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Start launches only the fixed administrator profile through the verified
// helper. The private identity directory must already contain the anchor.
func (m *Manager) Start(ctx context.Context, p Profile) error {
	if ctx == nil {
		return errors.New("mesh start requires context")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.child != nil || m.lock != nil {
		return errors.New("mesh process already owns a profile")
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if validateMeshStateDir(p.AdminRoot) != nil || validateMeshStateDir(p.StateDir()) != nil {
		return errors.New("mesh requires private administrator state")
	}
	lock, err := lockProfile(p.StateDir())
	if err != nil {
		return err
	}
	m.lock = lock
	success := false
	defer func() {
		if !success {
			_ = m.stopLocked(context.Background())
		}
	}()
	if err := validatePersistentState(p.StateDir()); err != nil {
		return err
	}
	// Never remove an uncertain mutation or stale socket automatically.
	for _, file := range []string{mutationMarker, "control.sock"} {
		if _, err := os.Lstat(filepath.Join(p.StateDir(), file)); !os.IsNotExist(err) {
			return errors.New("mesh identity state requires administrator reconciliation")
		}
	}
	for _, dest := range []*string{&p.Binary, &p.Launcher, &p.GuardBinary} {
		resolved, err := trustedExecutable(*dest)
		if err != nil {
			return err
		}
		*dest = resolved
	}
	ns, id, err := openNamespace(p.NamespacePath)
	if err != nil {
		return err
	}
	defer ns.Close()
	p.AllowedPeerEndpoints = append([]string(nil), p.AllowedPeerEndpoints...)
	p.ShareTCPPorts = append([]int(nil), p.ShareTCPPorts...)
	m.profile = p
	dir, err := os.MkdirTemp(p.AdminRoot, ".mesh-runtime-")
	if err != nil {
		return errors.New("cannot prepare mesh runtime directory")
	}
	m.runtimeDir = dir
	secret, err := randomRefusedSecret()
	if err != nil {
		return err
	}
	plan := launchPlan{Profile: p, RuntimeDir: dir, PeerSecret: secret, ParentPID: os.Getpid(), NamespaceDev: id.dev, NamespaceIno: id.ino}
	m.plan = plan
	config, peers, err := renderLaunchPlan(plan)
	if err != nil {
		return err
	}
	if writePrivate(filepath.Join(dir, "config.toml"), config) != nil ||
		writePrivate(filepath.Join(dir, "peers.toml"), peers) != nil || syncDir(dir) != nil {
		return errors.New("could not persist private mesh runtime configuration")
	}
	body, err := json.Marshal(plan)
	if err != nil || len(body) > maxLaunchPlan {
		return errors.New("invalid private mesh launch plan")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return err
	}
	defer reader.Close()
	defer writer.Close()
	// The owned process outlives the launch request; Stop and the parent
	// death signal retain responsibility for its termination.
	child := exec.CommandContext(context.Background(), p.Launcher, "run")
	child.Env = cleanLauncherEnv()
	child.ExtraFiles = []*os.File{ns, reader}
	done := make(chan struct{})
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		err := child.Start()
		started <- err
		if err == nil {
			_ = child.Wait()
		}
		close(done)
	}()
	if err := <-started; err != nil {
		return errors.New("could not launch isolated mesh process")
	}
	m.child, m.done = child, done
	ticks, err := readProcessTicks(child.Process.Pid)
	if err != nil {
		return err
	}
	m.identity = ownedMeshProcess{pid: child.Process.Pid, startTicks: ticks, netns: id}
	_ = reader.Close()
	if _, err := writer.Write(body); err != nil {
		return errors.New("could not deliver private mesh launch plan")
	}
	_ = writer.Close()
	readyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if m.liveLocked(readyCtx) {
			if err := m.guardCheckLocked(readyCtx); err != nil {
				return err
			}
			control, err := OpenControl(p.StateDir(), p.ExpectedSelfID, p.ShareTCPPorts)
			if err == nil {
				_, statusErr := control.Status(readyCtx)
				if statusErr == nil && m.liveLocked(readyCtx) {
					m.control = control
					success = true
					return nil
				}
			}
		}
		select {
		case <-done:
			return errors.New("isolated mesh launcher or core exited before readiness")
		case <-readyCtx.Done():
			return errors.New("isolated mesh did not establish exact owned readiness")
		case <-ticker.C:
		}
	}
}

// Stop signals only the exact child tracked by exec.Cmd; persistent identity
// state and uncertain mutation markers are never removed.
func (m *Manager) Stop(ctx context.Context) error {
	if ctx == nil {
		return errors.New("mesh stop requires context")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(ctx)
}

func (m *Manager) stopLocked(ctx context.Context) error {
	m.control = nil
	var stopErr error
	if m.child != nil {
		select {
		case <-m.done:
		default:
			_ = m.child.Process.Signal(os.Interrupt)
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-m.done:
			case <-ctx.Done():
				_ = m.child.Process.Kill()
				<-m.done
				stopErr = ctx.Err()
			case <-timer.C:
				_ = m.child.Process.Kill()
				<-m.done
				stopErr = errors.New("mesh core required forced termination")
			}
			timer.Stop()
		}
		m.child, m.done = nil, nil
	}
	m.identity = ownedMeshProcess{}
	m.plan = launchPlan{}
	if m.runtimeDir != "" {
		if err := os.RemoveAll(m.runtimeDir); err != nil && stopErr == nil {
			stopErr = errors.New("could not clean private mesh runtime")
		}
		m.runtimeDir = ""
	}
	if m.lock != nil {
		_ = m.lock.Close()
		m.lock = nil
	}
	return stopErr
}

// guardCheckLocked launches only the dedicated read-only verifier inside the
// same pinned namespace; no route or firewall mutation occurs here.
func (m *Manager) guardCheckLocked(ctx context.Context) error {
	bad := errors.New("mesh isolated guard could not be reconfirmed")
	if ctx == nil || m.identity.pid == 0 || m.plan.ParentPID != os.Getpid() {
		return bad
	}
	ns, id, err := openNamespace(m.profile.NamespacePath)
	if err != nil {
		return bad
	}
	defer ns.Close()
	if id != m.identity.netns {
		return bad
	}
	raw, err := json.Marshal(m.plan)
	if err != nil || len(raw) > maxLaunchPlan {
		return bad
	}
	r, w, err := os.Pipe()
	if err != nil {
		return bad
	}
	defer r.Close()
	defer w.Close()
	checkCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(checkCtx, m.profile.Launcher, "verify")
	cmd.Env = cleanLauncherEnv()
	cmd.ExtraFiles = []*os.File{ns, r}
	started := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
		err := cmd.Start()
		started <- err
		if err == nil {
			err = cmd.Wait()
		}
		done <- err
	}()
	if err := <-started; err != nil {
		return bad
	}
	_ = r.Close()
	_, writeErr := w.Write(raw)
	_ = w.Close()
	if err := <-done; err != nil || writeErr != nil {
		return bad
	}
	return nil
}

func (m *Manager) Status(ctx context.Context) (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx == nil || ctx.Err() != nil {
		return Status{}, errors.New("mesh status request unavailable")
	}
	if m.control == nil || !m.liveLocked(ctx) {
		_ = m.stopLocked(context.Background())
		return Status{}, errors.New("no verified owned mesh process")
	}
	if err := m.guardCheckLocked(ctx); err != nil {
		_ = m.stopLocked(context.Background())
		return Status{}, err
	}
	status, err := m.control.Status(ctx)
	if err != nil {
		_ = m.stopLocked(context.Background())
		return Status{}, err
	}
	if !m.liveLocked(ctx) {
		_ = m.stopLocked(context.Background())
		return Status{}, errors.New("owned mesh process identity changed")
	}
	return status, nil
}

func (m *Manager) mutate(ctx context.Context, validate func(Profile, Status) error, action func(*Control) (Invitation, error)) (Invitation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx == nil || ctx.Err() != nil {
		return Invitation{}, errors.New("mesh mutation request unavailable")
	}
	if m.control == nil || !m.liveLocked(ctx) {
		_ = m.stopLocked(context.Background())
		return Invitation{}, errors.New("no verified owned mesh process")
	}
	if err := m.guardCheckLocked(ctx); err != nil {
		_ = m.stopLocked(context.Background())
		return Invitation{}, err
	}
	status, err := m.control.Status(ctx)
	if err != nil {
		_ = m.stopLocked(context.Background())
		return Invitation{}, err
	}
	if validate != nil {
		if err := validate(m.profile, status); err != nil {
			return Invitation{}, err
		}
	}
	dir := m.profile.StateDir()
	marker := filepath.Join(dir, mutationMarker)
	if writePrivate(marker, "administrator review required after uncertain mesh mutation\n") != nil || syncDir(dir) != nil {
		_ = m.stopLocked(context.Background())
		return Invitation{}, errors.New("could not persist mesh mutation intent")
	}
	result, err := action(m.control)
	if (err != nil && !errors.Is(err, ErrPendingInvitation)) || !m.liveLocked(ctx) || m.guardCheckLocked(ctx) != nil {
		// The local map or process may have changed. Retain the durable marker
		// and close the owned process; do not retry or reveal uncertain tokens.
		_ = m.stopLocked(context.Background())
		return Invitation{}, errors.New("mesh mutation requires administrator reconciliation")
	}
	if err := os.Remove(marker); err != nil || syncDir(dir) != nil {
		_ = m.stopLocked(context.Background())
		return Invitation{}, errors.New("could not confirm durable mesh mutation")
	}
	return result, err
}

func (m *Manager) InviteRelay(ctx context.Context) (Invitation, error) {
	return m.mutate(ctx, nil, func(c *Control) (Invitation, error) { return c.InviteRelay(ctx) })
}

func (m *Manager) ShareTCP(ctx context.Context, port int) (Invitation, error) {
	return m.mutate(ctx, func(p Profile, _ Status) error {
		for _, allowed := range p.ShareTCPPorts {
			if port == allowed {
				return nil
			}
		}
		return ErrUnsafeTopology
	}, func(c *Control) (Invitation, error) { return c.ShareTCP(ctx, port) })
}

func (m *Manager) Revoke(ctx context.Context, nodeID string) error {
	_, err := m.mutate(ctx, func(p Profile, status Status) error {
		if !validID(nodeID) || nodeID == p.ExpectedSelfID {
			return ErrUnsafeTopology
		}
		for _, n := range status.Nodes {
			if n.ID == nodeID && n.Active && !n.Revoked {
				return nil
			}
		}
		return ErrUnsafeTopology
	}, func(c *Control) (Invitation, error) { return Invitation{}, c.Revoke(ctx, nodeID) })
	return err
}
