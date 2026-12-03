//go:build linux

package xray

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestXrayE2EInboundDrainTracksEstablishedConnections(t *testing.T) {
	echo, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = echo.Close() })
	go func() {
		conn, err := echo.Accept()
		if err == nil {
			defer conn.Close()
			_, _ = io.Copy(conn, conn)
		}
	}()

	const tag = "drain-vless"
	id := uuid.New()
	port := freePort(t)
	echoPort := echo.Addr().(*net.TCPAddr).Port
	core := startE2ECore(t, []any{map[string]any{
		"listen": "127.0.0.1", "port": port, "protocol": "vless", "tag": tag,
		"settings": map[string]any{
			"decryption": "none",
			"clients":    []any{map[string]any{"id": id.String(), "email": "drain-client"}},
		},
	}}, func(config map[string]any) {
		outbound := config["outbounds"].([]any)[0].(map[string]any)
		outbound["settings"] = map[string]any{"finalRules": []any{
			map[string]any{"action": "allow", "ip": []string{"127.0.0.1/32"}, "port": echoPort},
		}}
	})
	endpoint := fmt.Sprintf("127.0.0.1:%d", port)
	session, err := net.DialTimeout("tcp4", endpoint, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if err := session.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	header := append([]byte{0}, id[:]...)
	header = append(header, 0, 1)
	header = binary.BigEndian.AppendUint16(header, uint16(echoPort))
	header = append(header, 1, 127, 0, 0, 1)
	if _, err := session.Write(append(header, 'a')); err != nil {
		t.Fatal(err)
	}
	var reply [3]byte
	if _, err := io.ReadFull(session, reply[:]); err != nil || reply != [3]byte{0, 0, 'a'} {
		t.Fatalf("VLESS echo before removal = %v, %v", reply, err)
	}
	core.api.ResetTrafficForManagedProcess()
	_, initial, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(initial) != 1 || initial[0].Email != "drain-client" || initial[0].Up != 1 || initial[0].Down != 1 {
		t.Fatalf("client counters before drain = %+v, %v, want one byte in each direction", initial, err)
	}

	pid := core.cmd.Process.Pid
	if err := core.api.CheckTCPInboundSocketsClosed(t.Context(), pid, tag, port); !errors.Is(err, ErrInboundStillListening) {
		t.Fatalf("check for a live handler = %v, want listening", err)
	}
	if err := core.api.DelInbound(tag); err != nil {
		t.Fatal(err)
	}
	if next, err := net.DialTimeout("tcp4", endpoint, time.Second); err == nil {
		_ = next.Close()
		t.Fatal("removed inbound accepted a new session")
	}
	if _, err := session.Write([]byte{'b'}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(session, reply[:1]); err != nil || reply[0] != 'b' {
		t.Fatalf("VLESS echo after removal = %v, %v", reply[0], err)
	}
	if err := core.api.CheckTCPInboundSocketsClosed(t.Context(), pid, tag, port); !errors.Is(err, ErrInboundActiveSessions) {
		t.Fatalf("check after acknowledged removal = %v, want active session", err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		err := core.api.CheckTCPInboundSocketsClosed(t.Context(), pid, tag, port)
		if err == nil {
			break
		}
		if !errors.Is(err, ErrInboundActiveSessions) || time.Now().After(deadline) {
			t.Fatalf("draining closed session: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, final, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(final) != 1 || final[0].Email != "drain-client" || final[0].Up != 1 || final[0].Down != 1 {
		t.Fatalf("final client counters = %+v, %v, want the byte sent during drain in each direction", final, err)
	}
	_, repeated, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(repeated) != 1 || repeated[0].Up != 0 || repeated[0].Down != 0 {
		t.Fatalf("repeated counters = %+v, %v, want no additional traffic", repeated, err)
	}
}
