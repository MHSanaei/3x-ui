package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"syscall"

	coreconf "github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// coreInboundSocketConfig builds generated streamSettings.sockopt through the core's parser.
func coreInboundSocketConfig(streamSettings []byte) (*internet.SocketConfig, error) {
	if len(streamSettings) == 0 {
		return nil, nil
	}
	var stream struct {
		SocketSettings *coreconf.SocketConfig `json:"sockopt"`
	}
	if err := json.Unmarshal(streamSettings, &stream); err != nil {
		return nil, err
	}
	if stream.SocketSettings == nil {
		return nil, nil
	}
	return stream.SocketSettings.Build()
}

// coreListenAddr mirrors the address the core passes for an any-address listen.
func coreListenAddr(listen string, port int, transport transportBits) net.Addr {
	ip := net.IPv4zero
	if listen == "::" || listen == "::0" {
		ip = net.IPv6zero
	}
	if transport == transportUDP {
		return &net.UDPAddr{IP: ip, Port: port}
	}
	return &net.TCPAddr{IP: ip, Port: port}
}

// openCoreProbeSocket opens one socket through the pinned core's listener path.
func openCoreProbeSocket(ctx context.Context, listen string, port int, transport transportBits, sockopt *internet.SocketConfig) (io.Closer, error) {
	addr := coreListenAddr(listen, port, transport)
	if transport == transportUDP {
		conn, err := internet.ListenSystemUDP(ctx, addr, sockopt)
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
	listener, err := internet.ListenSystemTCP(ctx, addr, sockopt)
	if err != nil {
		return nil, err
	}
	return listener, nil
}

// probeSocketV6Only reads the effective IPV6_V6ONLY value after the core's options ran.
func probeSocketV6Only(socket io.Closer) (bool, error) {
	conn, ok := socket.(syscall.Conn)
	if !ok {
		return false, errors.New("listener does not expose syscall.Conn")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return false, err
	}
	var value int
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		value, optErr = platformIPv6V6Only(fd)
	}); err != nil {
		return false, err
	}
	if optErr != nil {
		return false, optErr
	}
	return value != 0, nil
}

// effectiveV6Only verifies on an OS-assigned port that core options set IPV6_V6ONLY;
// pinned FreeBSD ignores the option and unsupported OSes fail closed.
func effectiveV6Only(streamSettings []byte, listen string, transport transportBits) error {
	sockopt, err := coreInboundSocketConfig(streamSettings)
	if err != nil {
		return fmt.Errorf("cannot build sockopt: %w", err)
	}
	socket, err := openCoreProbeSocket(context.Background(), listen, 0, transport, sockopt)
	if err != nil {
		return fmt.Errorf("cannot open probe socket: %w", err)
	}
	defer socket.Close()
	effective, err := probeSocketV6Only(socket)
	if err != nil {
		return fmt.Errorf("cannot inspect IPV6_V6ONLY: %w", err)
	}
	if !effective {
		return errors.New("sockopt.v6only is not effective")
	}
	return nil
}

// v6OnlyPairConflicts verifies pairs the overlap rule excuses only through sockopt.v6only.
func v6OnlyPairConflicts(cfg *xray.Config) []bindConflict {
	if cfg == nil {
		return nil
	}
	byPort := make(map[int][]*xray.InboundConfig, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		ib := &cfg.InboundConfigs[i]
		if ib.Port > 0 && !isNonListeningHandler(ib.Protocol) && !isNonListeningStream(string(ib.StreamSettings)) {
			byPort[ib.Port] = append(byPort[ib.Port], ib)
		}
	}
	var conflicts []bindConflict
	for port, group := range byPort {
		if len(group) < 2 {
			continue
		}
		for i := range group {
			left := group[i]
			listenLeft := configListen(left.Listen)
			bindLeft := bindAddr{listen: listenLeft, v6only: streamV6Only(string(left.StreamSettings))}
			for j := i + 1; j < len(group); j++ {
				right := group[j]
				listenRight := configListen(right.Listen)
				bindRight := bindAddr{listen: listenRight, v6only: streamV6Only(string(right.StreamSettings))}
				// The raw overlap rule already reports pairs that overlap with or without v6only.
				if listenOverlaps(bindLeft, bindRight) ||
					!listenOverlaps(bindAddr{listen: listenLeft}, bindAddr{listen: listenRight}) {
					continue
				}
				shared := configTransports(left) & configTransports(right)
				if shared == 0 {
					continue
				}
				side, other := left, right
				sideBind, otherListen := bindLeft, listenRight
				if !sideBind.v6only || !isAnyListen(sideBind.listen) {
					side, other = right, left
					sideBind, otherListen = bindRight, listenLeft
				}
				if !sideBind.v6only || !isAnyListen(sideBind.listen) {
					continue
				}
				var refusal string
				for _, transport := range []transportBits{transportTCP, transportUDP} {
					if shared&transport == 0 {
						continue
					}
					if err := effectiveV6Only(side.StreamSettings, sideBind.listen, transport); err != nil {
						refusal = fmt.Sprintf("sockopt.v6only on %q is not effective (%v), so it cannot share the port with %q",
							side.Tag, err, other.Tag)
						break
					}
				}
				if refusal != "" {
					conflicts = append(conflicts, bindConflict{
						tagA:    side.Tag,
						tagB:    other.Tag,
						listen:  sideBind.listen,
						listenB: otherListen,
						port:    port,
						shared:  shared,
						refusal: refusal,
					})
				}
			}
		}
	}
	slices.SortFunc(conflicts, func(a, b bindConflict) int {
		return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.tagA, b.tagA), cmp.Compare(a.tagB, b.tagB))
	})
	return conflicts
}
