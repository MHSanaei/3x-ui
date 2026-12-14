package xray

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
)

type probeStatsServer struct {
	statsService.UnimplementedStatsServiceServer
}

func (probeStatsServer) GetSysStats(context.Context, *statsService.SysStatsRequest) (*statsService.SysStatsResponse, error) {
	return &statsService.SysStatsResponse{Uptime: 1}, nil
}

func TestVerifyConnectedTCPPeerOwnership(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn
		}
	}()

	client, err := net.DialTimeout("tcp4", ln.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	serverConn := <-accepted
	defer serverConn.Close()

	localAddr := client.LocalAddr().(*net.TCPAddr)
	remoteAddr := client.RemoteAddr().(*net.TCPAddr)
	if err := VerifyConnectedTCPPeer(os.Getpid(), localAddr, remoteAddr); err != nil {
		t.Fatalf("VerifyConnectedTCPPeer(self) = %v, want nil", err)
	}
	if runtime.GOOS == "windows" {
		return
	}

	foreign := exec.Command("sh", "-c", "exec sleep 30")
	if err := foreign.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = foreign.Process.Kill()
		_ = foreign.Wait()
	})

	err = VerifyConnectedTCPPeer(foreign.Process.Pid, localAddr, remoteAddr)
	if !errors.Is(err, ErrXrayEndpointOwnership) {
		t.Fatalf("VerifyConnectedTCPPeer(foreign) = %v, want ErrXrayEndpointOwnership", err)
	}
}

func TestProcessListeningSocketsCoversTCPUDPIPv6AndUnix(t *testing.T) {
	tcp4, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp4.Close()
	tcp4Port := uint16(tcp4.Addr().(*net.TCPAddr).Port)

	udp4, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp4.Close()
	udp4Port := uint16(udp4.LocalAddr().(*net.UDPAddr).Port)

	var unixPath string
	if runtime.GOOS != "windows" {
		// t.TempDir() names the test, which overflows darwin's 104-byte sun_path.
		dir, err := os.MkdirTemp("", "xui")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		unixPath = filepath.Join(dir, "probe.sock")
		unixLn, err := net.Listen("unix", unixPath)
		if err != nil {
			t.Fatal(err)
		}
		defer unixLn.Close()
	}

	var tcp6Port uint16
	if tcp6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		defer tcp6.Close()
		tcp6Port = uint16(tcp6.Addr().(*net.TCPAddr).Port)
	}

	sockets, err := ProcessListeningSockets(os.Getpid())
	if err != nil {
		t.Fatalf("ProcessListeningSockets: %v", err)
	}
	var gotTCP4, gotUDP4, gotUnix, gotTCP6 bool
	for _, s := range sockets {
		if !s.Listening {
			continue
		}
		if (s.Network == "tcp" || s.Network == "tcp6") && s.LocalPort == tcp4Port && s.LocalIP.Unmap() == netip.MustParseAddr("127.0.0.1") {
			gotTCP4 = true
		}
		if (s.Network == "udp" || s.Network == "udp6") && s.LocalPort == udp4Port && s.LocalIP.Unmap() == netip.MustParseAddr("127.0.0.1") {
			gotUDP4 = true
		}
		if unixPath != "" && s.Network == "unix" && s.UnixPath == unixPath {
			gotUnix = true
		}
		if tcp6Port != 0 && s.Network == "tcp6" && s.LocalPort == tcp6Port && s.LocalIP == netip.MustParseAddr("::1") {
			gotTCP6 = true
		}
	}
	if !gotTCP4 || !gotUDP4 || (unixPath != "" && !gotUnix) || (tcp6Port != 0 && !gotTCP6) {
		t.Fatalf("missing listening socket(s): tcp4=%v udp4=%v unix=%v (wantUnix=%v) tcp6=%v (wantTCP6=%v)",
			gotTCP4, gotUDP4, gotUnix, unixPath != "", gotTCP6, tcp6Port != 0)
	}
}

// An inbound without a listen address binds the wildcard, which lsof-backed platforms
// print as "*": dropping that row leaves every such inbound unbound in the readiness check.
func TestProcessListeningSocketsReportsWildcardBinds(t *testing.T) {
	tcp4, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp4.Close()
	udp4, err := net.ListenPacket("udp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp4.Close()
	dual, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer dual.Close()

	sockets, err := ProcessListeningSockets(os.Getpid())
	if err != nil {
		t.Fatalf("ProcessListeningSockets: %v", err)
	}
	owns := func(tcp bool, addr net.Addr, wantIP netip.Addr) bool {
		port := netip.MustParseAddrPort(addr.String()).Port()
		for _, s := range sockets {
			isTCP := s.Network == "tcp" || s.Network == "tcp6"
			if s.Listening && isTCP == tcp && s.LocalPort == port && s.LocalIP == wantIP {
				return true
			}
		}
		return false
	}
	if !owns(true, tcp4.Addr(), netip.IPv4Unspecified()) {
		t.Errorf("IPv4 wildcard TCP listener %s is not reported: %+v", tcp4.Addr(), sockets)
	}
	if !owns(false, udp4.LocalAddr(), netip.IPv4Unspecified()) {
		t.Errorf("IPv4 wildcard UDP socket %s is not reported: %+v", udp4.LocalAddr(), sockets)
	}
	// Go binds ":0" dual-stack where the host has IPv6, and IPv4-only where it has none.
	if !owns(true, dual.Addr(), netip.MustParseAddrPort(dual.Addr().String()).Addr()) {
		t.Errorf("wildcard TCP listener %s is not reported: %+v", dual.Addr(), sockets)
	}
}

// A core that has exited owns nothing. Calling that an inspection failure hides the exit
// from the readiness check, which then holds back instead of restoring the prior config.
func TestReapedProcessOwnsNoSockets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX child process helper required")
	}
	child := exec.Command("sh", "-c", "exit 0")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}

	sockets, err := ProcessListeningSockets(pid)
	if err != nil || len(sockets) != 0 {
		t.Fatalf("ProcessListeningSockets(reaped pid) = %+v, %v; want no sockets and no error", sockets, err)
	}
	client := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	server := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50002}
	if err := VerifyConnectedTCPPeer(pid, client, server); !errors.Is(err, ErrXrayEndpointOwnership) {
		t.Fatalf("VerifyConnectedTCPPeer(reaped pid) = %v, want ErrXrayEndpointOwnership", err)
	}
}

// Between its exit and its reaping a core is still a pid. Linux then gives its fd directory
// to root, so only a panel that does not run as root sees this scan refused.
func TestExitedUnreapedProcessOwnsNoSockets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX child process helper required")
	}
	child := exec.Command("sh", "-c", "exit 0")
	descriptors, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Wait() })
	if _, err := io.Copy(io.Discard, descriptors); err != nil {
		t.Fatalf("wait for the child to close its descriptors: %v", err)
	}
	pid := child.Process.Pid

	sockets, err := ProcessListeningSockets(pid)
	if err != nil || len(sockets) != 0 {
		t.Fatalf("ProcessListeningSockets(exited, unreaped pid) = %+v, %v; want no sockets and no error", sockets, err)
	}
	client := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50001}
	server := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 50002}
	if err := VerifyConnectedTCPPeer(pid, client, server); !errors.Is(err, ErrXrayEndpointOwnership) {
		t.Fatalf("VerifyConnectedTCPPeer(exited, unreaped pid) = %v, want ErrXrayEndpointOwnership", err)
	}
}

func TestXrayAPIInitForProcessFencesForeignAndRetiredProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX child process helper required")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	srv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(srv, probeStatsServer{})
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)

	t.Run("foreign PID on API port is rejected", func(t *testing.T) {
		binDir := t.TempDir()
		t.Setenv("XUI_BIN_FOLDER", binDir)
		t.Setenv("XUI_LOG_FOLDER", t.TempDir())
		script := "#!/bin/sh\ncase \"$*\" in\n-version) echo 'Xray 26.10.21 (fake)' ;;\n'-c '*) exec sleep 30 ;;\n*) exit 0 ;;\nesac\n"
		if err := os.WriteFile(GetBinaryPath(), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		child := NewProcess(&Config{InboundConfigs: []InboundConfig{{Tag: "api", Port: port}}})
		if err := child.StartFenced(nil); err != nil {
			t.Fatalf("start foreign child: %v", err)
		}
		t.Cleanup(func() { _ = child.Stop() })

		var api XrayAPI
		if err := api.InitForProcess(port, child); err != nil {
			t.Fatalf("InitForProcess: %v", err)
		}
		defer api.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := api.ProbeReadOnly(ctx, true, false, "api")
		if !errors.Is(err, ErrXrayEndpointOwnership) {
			t.Fatalf("ProbeReadOnly against foreign listener = %v, want ErrXrayEndpointOwnership", err)
		}
	})

	t.Run("concurrent retirement closes transport without data race", func(t *testing.T) {
		proc := NewProcess(&Config{InboundConfigs: []InboundConfig{{Tag: "api", Port: port}}})
		var api XrayAPI
		if err := api.InitForProcess(port, proc); err != nil {
			t.Fatalf("InitForProcess: %v", err)
		}
		defer api.Close()

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := api.ProbeReadOnly(ctx, true, false, "api"); err != nil {
			t.Fatalf("initial ProbeReadOnly: %v", err)
		}

		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 10 {
					c, done := context.WithTimeout(t.Context(), 200*time.Millisecond)
					_ = api.ProbeReadOnly(c, true, false, "api")
					done()
				}
			}()
		}
		proc.Retire()
		wg.Wait()

		c2, done2 := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer done2()
		if err := api.ProbeReadOnly(c2, true, false, "api"); err == nil {
			t.Fatal("retired process transport still delivered RPC")
		}
	})

	t.Run("retire hooks unregister on close and old retire cannot close successor", func(t *testing.T) {
		oldProc := NewProcess(&Config{InboundConfigs: []InboundConfig{{Tag: "api", Port: port}}})
		newProc := NewProcess(&Config{InboundConfigs: []InboundConfig{{Tag: "api", Port: port}}})
		for range 10 {
			var tmp XrayAPI
			if err := tmp.InitForProcess(port, oldProc); err != nil {
				t.Fatalf("InitForProcess: %v", err)
			}
			tmp.Close()
		}
		if got := oldProc.RetireHookCount(); got != 0 {
			t.Fatalf("RetireHookCount after closing ephemeral clients = %d, want 0", got)
		}

		// Reused XrayAPI (like trafficAPI): re-init to newProc, then retire oldProc.
		var reused XrayAPI
		if err := reused.InitForProcess(port, oldProc); err != nil {
			t.Fatalf("InitForProcess(old): %v", err)
		}
		if err := reused.InitForProcess(port, newProc); err != nil {
			t.Fatalf("InitForProcess(new): %v", err)
		}
		if got := oldProc.RetireHookCount(); got != 0 {
			t.Fatalf("oldProc RetireHookCount after re-init = %d, want 0", got)
		}
		oldProc.Retire()
		if !reused.IsConnectedFor(newProc) {
			t.Fatal("retiring old process closed successor connection on reused XrayAPI")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := reused.ProbeReadOnly(ctx, true, false, "api"); err != nil {
			t.Fatalf("ProbeReadOnly on successor after oldProc.Retire(): %v", err)
		}
		reused.Close()
		if got := newProc.RetireHookCount(); got != 0 {
			t.Fatalf("newProc RetireHookCount after Close = %d, want 0", got)
		}
	})
}
