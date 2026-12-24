package virtualtunnel

import (
	"bufio"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func startFakeOpenVPNManagement(t *testing.T, respond func(cmd string, seen int) string) (string, <-chan string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	commands := make(chan string, 32)
	var mu sync.Mutex
	seen := map[string]int{}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				_, _ = c.Write([]byte(">INFO:OpenVPN Management Interface Version 5 -- type 'help' for more info\r\n"))
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				command := strings.TrimSpace(line)
				commands <- command
				mu.Lock()
				seen[command]++
				n := seen[command]
				mu.Unlock()
				_, _ = c.Write([]byte(respond(command, n) + "\r\n"))
			}(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String(), commands
}

func TestOpenVPNManagementCommandKillsNamedClient(t *testing.T) {
	addr, commands := startFakeOpenVPNManagement(t, func(cmd string, _ int) string {
		if cmd != "kill alice@example.test" {
			t.Errorf("management command = %q, want kill alice@example.test", cmd)
		}
		return "SUCCESS: common name 'alice@example.test' found, killing."
	})
	originalDial := dialOpenVPNManagement
	dialOpenVPNManagement = func(string) (net.Conn, error) { return net.DialTimeout("tcp", addr, time.Second) }
	t.Cleanup(func() { dialOpenVPNManagement = originalDial })
	response, err := openVPNManagementCommand("/unused", "kill alice@example.test")
	if err != nil {
		t.Fatalf("openVPNManagementCommand: %v", err)
	}
	if !strings.Contains(response, "SUCCESS:") {
		t.Fatalf("response = %q, want SUCCESS line", response)
	}
	if got := <-commands; got != "kill alice@example.test" {
		t.Fatalf("server saw command %q", got)
	}
}

func TestOpenVPNManagementCommandClassifiesMissingClient(t *testing.T) {
	addr, _ := startFakeOpenVPNManagement(t, func(string, int) string {
		return "ERROR: common name 'gone@example.test' not found"
	})
	originalDial := dialOpenVPNManagement
	dialOpenVPNManagement = func(string) (net.Conn, error) { return net.DialTimeout("tcp", addr, time.Second) }
	t.Cleanup(func() { dialOpenVPNManagement = originalDial })
	_, err := openVPNManagementCommand("/unused", "kill gone@example.test")
	if err == nil {
		t.Fatal("management ERROR response returned nil error")
	}
	if !isOpenVPNAbsentClientError(err) {
		t.Fatalf("error %v not classified as absent client", err)
	}
}

func TestKillOpenVPNClientStopsWhenClientIsGone(t *testing.T) {
	addr, commands := startFakeOpenVPNManagement(t, func(cmd string, seen int) string {
		if seen == 1 {
			return "SUCCESS: common name 'alice@example.test' found, killing."
		}
		return "ERROR: common name 'alice@example.test' not found"
	})
	originalDial := dialOpenVPNManagement
	dialOpenVPNManagement = func(string) (net.Conn, error) { return net.DialTimeout("tcp", addr, time.Second) }
	t.Cleanup(func() { dialOpenVPNManagement = originalDial })
	if err := killOpenVPNClient("/unused", "alice@example.test"); err != nil {
		t.Fatalf("killOpenVPNClient: %v", err)
	}
	for i := 0; i < 2; i++ {
		if got := <-commands; got != "kill alice@example.test" {
			t.Fatalf("attempt %d: command = %q", i, got)
		}
	}
}
