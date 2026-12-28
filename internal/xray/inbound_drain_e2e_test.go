//go:build linux

package xray

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	stats "github.com/xtls/xray-core/app/stats/command"
)

const drainTestTag = "drain-vless"

func openE2EVLESSDrainSession(t *testing.T) (*e2eCore, net.Conn, int) {
	t.Helper()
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

	id := uuid.New()
	port := freePort(t)
	echoPort := echo.Addr().(*net.TCPAddr).Port
	core := startE2ECore(t, []any{map[string]any{
		"listen": "127.0.0.1", "port": port, "protocol": "vless", "tag": drainTestTag,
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
	return core, session, port
}

func echoE2EDrainByte(t *testing.T, session net.Conn, sent byte) {
	t.Helper()
	if _, err := session.Write([]byte{sent}); err != nil {
		t.Fatal(err)
	}
	var reply [1]byte
	if _, err := io.ReadFull(session, reply[:]); err != nil || reply[0] != sent {
		t.Fatalf("VLESS echo of %q = %q, %v", sent, reply[0], err)
	}
}

// Since 26.12.22 (#7545) the core closes an inbound's sessions when the inbound is removed.
func TestXrayE2EInboundRemovalEndsSessionsAndDrains(t *testing.T) {
	core, session, port := openE2EVLESSDrainSession(t)
	tag := drainTestTag
	endpoint := fmt.Sprintf("127.0.0.1:%d", port)
	core.api.ResetTrafficForManagedProcess()
	_, initial, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(initial) != 1 || initial[0].Email != "drain-client" || initial[0].Up != 1 || initial[0].Down != 1 {
		t.Fatalf("client counters before drain = %+v, %v, want one byte in each direction", initial, err)
	}

	pid := core.cmd.Process.Pid
	if err := core.api.CheckTCPInboundSocketsClosed(t.Context(), pid, tag, port); !errors.Is(err, ErrInboundStillListening) {
		t.Fatalf("check for a live handler = %v, want listening", err)
	}
	echoE2EDrainByte(t, session, 'b')
	if err := core.api.DelInbound(tag); err != nil {
		t.Fatal(err)
	}
	if next, err := net.DialTimeout("tcp4", endpoint, time.Second); err == nil {
		_ = next.Close()
		t.Fatal("removed inbound accepted a new session")
	}
	if n, err := session.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("established session after removal read %d bytes, %v, want it closed by the core", n, err)
	}
	// The client has not closed its half yet, so the core's socket is still in the table.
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
		t.Fatalf("final client counters = %+v, %v, want the byte sent between the last sample and the removal in each direction", final, err)
	}
	_, repeated, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(repeated) != 1 || repeated[0].Up != 0 || repeated[0].Down != 0 {
		t.Fatalf("repeated counters = %+v, %v, want no additional traffic", repeated, err)
	}
}

func TestXrayE2EGracefulRestartCannotRecoverUnsampledTraffic(t *testing.T) {
	core, session, _ := openE2EVLESSDrainSession(t)
	core.api.ResetTrafficForManagedProcess()
	_, lastSample, err := core.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(lastSample) != 1 || lastSample[0].Up != 1 {
		t.Fatalf("last accounting sample = %+v, %v", lastSample, err)
	}
	echoE2EDrainByte(t, session, 'b')
	if err := core.api.DelInbound(drainTestTag); err != nil {
		t.Fatal(err)
	}
	// Observe the second byte directly without advancing 3x-ui's accounting baseline.
	const counter = "user>>>drain-client>>>traffic>>>uplink"
	counterCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for {
		observed, err := (*core.api.StatsServiceClient).GetStats(counterCtx, &stats.GetStatsRequest{Name: counter})
		if err != nil || observed.GetStat().GetValue() > 2 {
			t.Fatalf("old process counter = %v, %v", observed, err)
		}
		if observed.GetStat().GetValue() == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := core.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- core.cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Xray did not exit gracefully: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = core.cmd.Process.Kill()
		<-done
		t.Fatal("Xray did not exit after SIGTERM")
	}
	replacement := startE2ECore(t, nil)
	replacement.api.ResetTrafficForManagedProcess()
	_, fresh, err := replacement.api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(fresh) != 0 {
		t.Fatalf("replacement returned old unsampled client bytes: %+v, %v", fresh, err)
	}
	if _, _, err := core.api.GetCompleteTraffic(t.Context(), nil); err == nil {
		t.Fatal("old process counters remained available after graceful stop")
	}
}
