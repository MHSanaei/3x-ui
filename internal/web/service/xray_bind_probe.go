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
	"strings"
	"syscall"

	coreconf "github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// coreInboundSocketConfig builds generated streamSettings.sockopt through the core's parser.
// The recover mirrors xray.ValidateInboundConfig: a restored malformed sockopt must refuse safely.
func coreInboundSocketConfig(streamSettings []byte) (sockopt *internet.SocketConfig, err error) {
	defer func() {
		if r := recover(); r != nil {
			sockopt = nil
			err = fmt.Errorf("xray-core socket config loader panicked: %v", r)
		}
	}()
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
	for _, custom := range stream.SocketSettings.CustomSockopt {
		if custom == nil {
			return nil, errors.New("sockopt.customSockopt contains a null entry")
		}
	}
	return stream.SocketSettings.Build()
}

// inboundSocketConfig is the sockopt the core listens with: followRedirect of a tunnel
// adds IP_TRANSPARENT to it, which an unprivileged core cannot set.
func inboundSocketConfig(ib *xray.InboundConfig) (*internet.SocketConfig, error) {
	sockopt, err := coreInboundSocketConfig(ib.StreamSettings)
	if err != nil || sockopt == nil || len(ib.Settings) == 0 {
		return sockopt, err
	}
	if protocol := strings.ToLower(ib.Protocol); protocol != "tunnel" && protocol != "dokodemo-door" {
		return sockopt, nil
	}
	var settings struct {
		FollowRedirect bool `json:"followRedirect"`
	}
	if err := json.Unmarshal(ib.Settings, &settings); err != nil {
		return nil, err
	}
	if settings.FollowRedirect {
		sockopt.ReceiveOriginalDestAddress = true
		if sockopt.Tproxy == internet.SocketConfig_Off {
			sockopt.Tproxy = internet.SocketConfig_Redirect
		}
	}
	return sockopt, nil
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
	probeSockopt := sockopt
	if probeSockopt != nil && probeSockopt.AcceptProxyProtocol {
		probeSockopt = proto.Clone(probeSockopt).(*internet.SocketConfig)
		probeSockopt.AcceptProxyProtocol = false
	}
	listener, err := internet.ListenSystemTCP(ctx, addr, probeSockopt)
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

var errV6OnlyNotEffective = errors.New("sockopt.v6only is not effective")

// sockoptBuildError marks a sockopt the core cannot read, which no running socket excuses.
type sockoptBuildError struct{ error }

func (e sockoptBuildError) Error() string {
	return "sockopt.v6only cannot be built: " + e.error.Error()
}

// probeV6Only verifies that core options set IPV6_V6ONLY on a socket at port, 0 for any;
// pinned FreeBSD ignores the option and unsupported OSes fail closed.
func probeV6Only(ib *xray.InboundConfig, port int, transport transportBits) error {
	sockopt, err := inboundSocketConfig(ib)
	if err != nil {
		return sockoptBuildError{err}
	}
	socket, err := openCoreProbeSocket(context.Background(), configListen(ib.Listen), port, transport, sockopt)
	if err != nil {
		return fmt.Errorf("cannot open probe socket: %w", err)
	}
	defer socket.Close()
	effective, err := probeSocketV6Only(socket)
	if err != nil {
		return fmt.Errorf("cannot inspect IPV6_V6ONLY: %w", err)
	}
	if !effective {
		return errV6OnlyNotEffective
	}
	return nil
}

type v6OnlyProbe struct {
	inbound   *xray.InboundConfig
	transport transportBits
}

// v6OnlyProbes keeps one probeV6Only answer per inbound and transport for one check.
type v6OnlyProbes map[v6OnlyProbe]error

func (p v6OnlyProbes) probe(ib *xray.InboundConfig, port int, transport transportBits) error {
	err := probeV6Only(ib, port, transport)
	p[v6OnlyProbe{ib, transport}] = err
	return err
}

func (p v6OnlyProbes) effective(ib *xray.InboundConfig, transport transportBits) error {
	if err, known := p[v6OnlyProbe{ib, transport}]; known {
		return err
	}
	return p.probe(ib, 0, transport)
}

// reprobedBind estimates coverage from a fresh socket, since host capabilities may have
// changed. Only a confirmed ineffective option grants additional IPv4 coverage.
func (p v6OnlyProbes) reprobedBind(ib *xray.InboundConfig, transport transportBits) bindAddr {
	bind := configBind(ib)
	if bind.v6only && isAnyListen(bind.listen) && errors.Is(p.effective(ib, transport), errV6OnlyNotEffective) {
		bind.v6only = false
	}
	return bind
}

// v6OnlyPair is two inbounds that share a port only because v6only leaves IPv4 to other.
type v6OnlyPair struct {
	v6only, other *xray.InboundConfig
	shared        transportBits
}

func (p v6OnlyPair) sameAddresses(q v6OnlyPair) bool {
	return p.v6only.Port == q.v6only.Port && configListen(p.v6only.Listen) == configListen(q.v6only.Listen) &&
		configListen(p.other.Listen) == configListen(q.other.Listen)
}

func v6OnlyPairs(cfg *xray.Config) []v6OnlyPair {
	var pairs []v6OnlyPair
	for _, group := range listeningInboundsByPort(cfg) {
		for i, left := range group {
			bindLeft := configBind(left)
			for _, right := range group[i+1:] {
				bindRight := configBind(right)
				// The raw overlap rule already reports pairs that overlap with or without v6only.
				if listenOverlaps(bindLeft, bindRight) ||
					!listenOverlaps(bindAddr{listen: bindLeft.listen}, bindAddr{listen: bindRight.listen}) {
					continue
				}
				pair := v6OnlyPair{v6only: left, other: right, shared: configTransports(left) & configTransports(right)}
				if !bindLeft.v6only || !isAnyListen(bindLeft.listen) {
					pair.v6only, pair.other = right, left
				}
				if side := configBind(pair.v6only); pair.shared != 0 && side.v6only && isAnyListen(side.listen) {
					pairs = append(pairs, pair)
				}
			}
		}
	}
	return pairs
}

// v6OnlyPairConflicts verifies pairs the overlap rule excuses only through sockopt.v6only.
// Existing pairs are excused only when both configs re-probe with V6Only confirmed ineffective.
func v6OnlyPairConflicts(cfg, runningCfg *xray.Config) []bindConflict {
	pairs := v6OnlyPairs(cfg)
	if len(pairs) == 0 {
		return nil
	}
	probes, runningPairs := v6OnlyProbes{}, v6OnlyPairs(runningCfg)
	var conflicts []bindConflict
	for _, pair := range pairs {
		for _, transport := range []transportBits{transportTCP, transportUDP} {
			if pair.shared&transport == 0 {
				continue
			}
			err := probes.effective(pair.v6only, transport)
			if err == nil || errors.Is(err, errV6OnlyNotEffective) && slices.ContainsFunc(runningPairs, func(running v6OnlyPair) bool {
				return running.sameAddresses(pair) && running.shared&transport != 0 &&
					errors.Is(probes.effective(running.v6only, transport), errV6OnlyNotEffective)
			}) {
				continue
			}
			why := fmt.Sprintf("sockopt.v6only on %q could not be verified (%v)", pair.v6only.Tag, err)
			if errors.Is(err, errV6OnlyNotEffective) {
				why = fmt.Sprintf("%v on %q", err, pair.v6only.Tag)
			}
			conflicts = append(conflicts, bindConflict{
				tagA:    pair.v6only.Tag,
				tagB:    pair.other.Tag,
				listen:  configListen(pair.v6only.Listen),
				listenB: configListen(pair.other.Listen),
				port:    pair.v6only.Port,
				shared:  pair.shared,
				refusal: fmt.Sprintf("%s, so it cannot share the port with %q", why, pair.other.Tag),
			})
			break
		}
	}
	slices.SortFunc(conflicts, func(a, b bindConflict) int {
		return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.tagA, b.tagA), cmp.Compare(a.tagB, b.tagB))
	})
	return conflicts
}
