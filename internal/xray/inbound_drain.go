package xray

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/xtls/xray-core/app/proxyman/command"
)

var (
	ErrInboundDrainUnsupported = errors.New("TCP inbound drain verification requires Linux procfs")
	ErrInboundStillListening   = errors.New("inbound is still registered in Xray")
	ErrInboundActiveSessions   = errors.New("inbound port still has active TCP sockets")
)

// CheckTCPInboundSocketsClosed checks listener registration and TCP sockets in the process's namespace.
// Accounting also requires a runtime barrier for workers that can still update counters.
func (x *XrayAPI) CheckTCPInboundSocketsClosed(ctx context.Context, pid int, tag string, port int) error {
	if runtime.GOOS != "linux" {
		return ErrInboundDrainUnsupported
	}
	if pid <= 0 || tag == "" || port <= 0 || port > 65535 || x.HandlerServiceClient == nil {
		return errors.New("inbound drain requires a running Xray process, tag and TCP port")
	}
	proc, err := os.OpenRoot("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return fmt.Errorf("open Xray process for drain verification: %w", err)
	}
	defer proc.Close()

	if err := x.CheckInboundUnregistered(ctx, tag); err != nil {
		return err
	}

	for _, table := range []string{"net/tcp", "net/tcp6"} {
		if err := checkInboundTCPSockets(proc, table, port); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// CheckInboundUnregistered confirms that the core accepts no new sessions through this handler.
// Established ones end with it from Xray-core 26.12.22 on (#7545); an older core keeps them.
func (x *XrayAPI) CheckInboundUnregistered(ctx context.Context, tag string) error {
	if tag == "" || x.HandlerServiceClient == nil {
		return errors.New("listener verification requires an inbound tag and a running Xray API")
	}
	ctx, cancel := context.WithTimeout(ctx, handlerRPCTimeout)
	defer cancel()
	handlers, err := (*x.HandlerServiceClient).ListInbounds(ctx, &command.ListInboundsRequest{IsOnlyTags: true})
	if err != nil {
		return fmt.Errorf("read Xray inbounds for listener verification: %w", err)
	}
	for _, handler := range handlers.GetInbounds() {
		if handler.GetTag() == tag {
			return ErrInboundStillListening
		}
	}
	return ctx.Err()
}

func checkInboundTCPSockets(proc *os.Root, table string, port int) error {
	file, err := proc.Open(table)
	if err != nil {
		return fmt.Errorf("open Xray TCP socket table: %w", err)
	}
	defer file.Close()

	rows := bufio.NewScanner(file)
	if !rows.Scan() || !strings.Contains(rows.Text(), "local_address") {
		return errors.New("Xray TCP socket table did not contain its header")
	}
	for rows.Scan() {
		fields := strings.Fields(rows.Text())
		if len(fields) < 4 {
			return errors.New("invalid Xray TCP socket entry")
		}
		_, portHex, _ := strings.Cut(fields[1], ":")
		localPort, err := strconv.ParseUint(portHex, 16, 16)
		if err != nil {
			return fmt.Errorf("parse Xray TCP socket port: %w", err)
		}
		// Both tables cover the process's network namespace, including sockets already detached from the listener.
		// TIME_WAIT and CLOSE can no longer deliver application data.
		if int(localPort) == port && fields[3] != "06" && fields[3] != "07" {
			return ErrInboundActiveSessions
		}
	}
	return rows.Err()
}
