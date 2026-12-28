//go:build linux

package tsubasamesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

const maxLaunchPlan = 16 << 10

type launchPlan struct {
	Profile                    Profile
	RuntimeDir                 string
	PeerSecret                 string
	ParentPID                  int
	NamespaceDev, NamespaceIno uint64
}

func trustedExecutable(path string) (string, error) {
	bad := errors.New("mesh requires trusted non-privilege-changing executables")
	resolved, err := tsubasa.ResolveTrustedBinary(path)
	if err != nil {
		return "", bad
	}
	st, err := os.Stat(resolved)
	if err != nil || st.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return "", bad
	}
	if size, err := unix.Getxattr(resolved, "security.capability", nil); err == nil && size != 0 || err != nil && !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.ENOTSUP) {
		return "", bad
	}
	return resolved, nil
}

func cleanLauncherEnv() []string {
	out := make([]string, 0, 4)
	// Use only fixed minimal system utilities and locale; inherited credentials,
	// PATH, loader injection, proxy settings and user-config paths are omitted.
	out = append(out, "PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LANG=C", "LC_ALL=C")
	return out
}

func renderLaunchPlan(plan launchPlan) (string, string, error) {
	p := plan.Profile
	if err := p.Validate(); err != nil {
		return "", "", err
	}
	if len(plan.PeerSecret) != 64 || !strings.HasPrefix(filepath.Base(plan.RuntimeDir), ".mesh-runtime-") ||
		filepath.Dir(plan.RuntimeDir) != p.AdminRoot || filepath.Clean(plan.RuntimeDir) != plan.RuntimeDir {
		return "", "", errors.New("invalid private mesh launch plan")
	}
	if secret, err := hex.DecodeString(plan.PeerSecret); err != nil || len(secret) != 32 || hex.EncodeToString(secret) != plan.PeerSecret {
		return "", "", errors.New("invalid refused mesh compatibility credential")
	}
	wire, _ := netip.ParsePrefix(p.WireAddress)
	config := fmt.Sprintf("mode = \"server\"\nlisten = %s\ntransport = \"udp\"\ntun = %s\ntun-addr = %s\nmesh = %s\npeers = %s\nstreams = true\nfec = true\nmulti = true\ngateway = false\nfirewall = false\nclient-to-client = false\n",
		strconv.Quote(net.JoinHostPort(wire.Addr().String(), strconv.Itoa(p.ListenPort))), strconv.Quote(meshTUN), strconv.Quote(p.TunnelAddress),
		strconv.Quote(p.StateDir()), strconv.Quote(filepath.Join(plan.RuntimeDir, "peers.toml")))
	peers := "[mesh_only_refused]\npassword = " + strconv.Quote(plan.PeerSecret) + "\nips = [\"none\"]\nrefuse = \"mesh-only\"\n"
	return config, peers, nil
}

func verifyPrivateFile(path, want string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !meshOwner(info) || info.Mode().Perm() != 0o600 || info.Size() != int64(len(want)) {
		return false
	}
	body, err := os.ReadFile(path)
	return err == nil && string(body) == want
}

func verifyGuardCommand(ctx context.Context, p Profile) error {
	cmd := exec.CommandContext(ctx, p.GuardBinary, "-j", "-s", "list", "ruleset")
	cmd.Env = cleanLauncherEnv()
	cmd.Stderr = io.Discard
	var body bytes.Buffer
	// Avoid retaining an unlimited response from a misconfigured utility.
	cmd.Stdout = &boundedWriter{w: &body, remaining: maxGuardJSON}
	if err := cmd.Run(); err != nil {
		return errors.New("could not verify private mesh namespace guard")
	}
	return verifyGuardJSON(body.Bytes(), p)
}

type boundedWriter struct {
	w         io.Writer
	remaining int
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, errors.New("mesh guard response exceeds limit")
	}
	n, err := w.w.Write(p)
	w.remaining -= n
	return n, err
}

func parentSignalOK(pid int) bool {
	var sig int32
	err := unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&sig)), 0, 0, 0)
	runtime.KeepAlive(&sig)
	return err == nil && sig == int32(unix.SIGTERM) && pid > 1 && os.Getppid() == pid
}

// RunLauncher is the dedicated same-PID Linux launcher entrypoint. It must
// only be invoked in the separate executable, never the running web panel.
func RunLauncher(args []string) error {
	bad := errors.New("invalid isolated mesh launcher configuration")
	if len(args) != 1 || args[0] != "run" && args[0] != "verify" {
		return bad
	}
	ns := os.NewFile(3, "mesh-netns")
	data := os.NewFile(4, "mesh-plan")
	if ns == nil || data == nil {
		return bad
	}
	defer ns.Close()
	defer data.Close()
	raw, err := io.ReadAll(io.LimitReader(data, maxLaunchPlan+1))
	if err != nil || len(raw) > maxLaunchPlan {
		return bad
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var plan launchPlan
	if dec.Decode(&plan) != nil || plan.Profile.Validate() != nil || !parentSignalOK(plan.ParentPID) {
		return bad
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return bad
	}
	p := plan.Profile
	if validateMeshStateDir(p.StateDir()) != nil || validateMeshStateDir(plan.RuntimeDir) != nil {
		return bad
	}
	if args[0] == "run" {
		if _, err := os.Lstat(filepath.Join(p.StateDir(), "control.sock")); !os.IsNotExist(err) {
			return errors.New("mesh control socket already exists; administrator review required")
		}
	}
	for _, path := range []string{p.Binary, p.Launcher, p.GuardBinary} {
		if resolved, err := trustedExecutable(path); err != nil || resolved != path {
			return bad
		}
	}
	id, err := namespaceID(int(ns.Fd()))
	if err != nil || id != (namespaceIdentity{plan.NamespaceDev, plan.NamespaceIno}) {
		return bad
	}
	check, again, err := openNamespace(p.NamespacePath)
	if err != nil {
		return bad
	}
	_ = check.Close()
	if again != id {
		return bad
	}
	config, peers, err := renderLaunchPlan(plan)
	configPath := filepath.Join(plan.RuntimeDir, "config.toml")
	if err != nil || !verifyPrivateFile(configPath, config) || !verifyPrivateFile(filepath.Join(plan.RuntimeDir, "peers.toml"), peers) {
		return bad
	}
	runtime.LockOSThread()
	// After a successful setns this launcher thread must never return to the
	// runtime's pool; the dedicated entrypoint exits on any subsequent error.
	if err := unix.Setns(int(ns.Fd()), unix.CLONE_NEWNET); err != nil {
		runtime.UnlockOSThread()
		return errors.New("could not enter the dedicated mesh namespace")
	}
	actual, err := processNamespace("/proc/thread-self/ns/net")
	if err != nil || actual != id || !parentSignalOK(plan.ParentPID) {
		return bad
	}
	if args[0] == "run" {
		if err := verifyNamespaceNetwork(p); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := verifyGuardCommand(ctx, p); err != nil {
		return err
	}
	if args[0] == "verify" {
		return nil
	}
	wire, _ := netip.ParsePrefix(p.WireAddress)
	listener, err := (&net.ListenConfig{}).ListenPacket(ctx, "udp4", net.JoinHostPort(wire.Addr().String(), strconv.Itoa(p.ListenPort)))
	if err != nil {
		return errors.New("mesh UDP listener is unavailable")
	}
	_ = listener.Close()
	validate := exec.CommandContext(ctx, p.Binary, "-config", configPath, "-check")
	validate.Env, validate.Stdout, validate.Stderr = cleanLauncherEnv(), io.Discard, io.Discard
	if err := validate.Run(); err != nil || !parentSignalOK(plan.ParentPID) {
		return errors.New("official mesh configuration check failed")
	}
	_ = ns.Close()
	_ = data.Close()
	return unix.Exec(p.Binary, []string{p.Binary, "-config", configPath}, cleanLauncherEnv())
}

func randomRefusedSecret() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.New("could not prepare isolated mesh compatibility credential")
	}
	return hex.EncodeToString(raw), nil
}
