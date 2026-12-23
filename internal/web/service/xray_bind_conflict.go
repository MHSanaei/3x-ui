package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"syscall"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// bindConflict names two generated inbounds whose listens cannot coexist.
type bindConflict struct {
	tagA    string
	tagB    string
	listen  string
	listenB string
	port    int
	shared  transportBits
	// refusal is why the kernel will not give one inbound its socket; empty for a pair.
	refusal string
}

func (c bindConflict) String() string {
	if c.refusal != "" {
		return fmt.Sprintf("inbound %q cannot bind %s:%d (%s): %s",
			c.tagA, displayListen(c.listen), c.port, transportTagSuffix(c.shared), c.refusal)
	}
	return fmt.Sprintf("inbounds %q and %q both bind %s:%d (%s)",
		c.tagA, c.tagB, displayListen(c.listen), c.port, transportTagSuffix(c.shared))
}

// unbindableSockets reports sockets newCfg adds that the kernel will not give the core.
// Sockets the running config serves are the core's own and are never probed.
func unbindableSockets(newCfg, runningCfg *xray.Config) []bindConflict {
	if newCfg == nil {
		return nil
	}
	var conflicts []bindConflict
	for i := range newCfg.InboundConfigs {
		ib := &newCfg.InboundConfigs[i]
		if isNonListeningHandler(ib.Protocol) || isNonListeningStream(string(ib.StreamSettings)) {
			continue
		}
		bind := bindAddr{listen: configListen(ib.Listen), v6only: streamV6Only(string(ib.StreamSettings))}
		wanted := configTransports(ib)
		var exemptRefused, departing transportBits
		exemptReason := ""
		if runningCfg != nil {
			for j := range runningCfg.InboundConfigs {
				running := &runningCfg.InboundConfigs[j]
				if running.Port != ib.Port {
					continue
				}
				if isNonListeningHandler(running.Protocol) || isNonListeningStream(string(running.StreamSettings)) {
					continue
				}
				departing |= configTransports(running)
				runningBind := bindAddr{listen: configListen(running.Listen), v6only: streamV6Only(string(running.StreamSettings))}
				if !listenOverlaps(bind, runningBind) {
					continue
				}
				covered := configTransports(running) & wanted
				if covered != 0 && bind.v6only && isAnyListen(bind.listen) &&
					!sameBindSocketOptions(ib.StreamSettings, running.StreamSettings) {
					if err := verifyEffectiveV6Only(ib.StreamSettings, bind.listen, covered); err != nil {
						exemptRefused |= covered
						if exemptReason == "" {
							exemptReason = fmt.Sprintf("sockopt.v6only is not effective (%v), so it cannot replace the running socket", err)
						}
					}
				}
				wanted &^= configTransports(running)
			}
		}
		conflict := bindConflict{tagA: ib.Tag, listen: bind.listen, port: ib.Port}
		if exemptRefused != 0 {
			conflict.shared |= exemptRefused
			conflict.refusal = exemptReason
		}
		for _, transport := range []transportBits{transportTCP, transportUDP} {
			if wanted&transport == 0 {
				continue
			}
			refusal := bindRefusal(bind, ib.StreamSettings, ib.Port, transport, xray.InboundUsesTproxy(ib), departing&transport != 0)
			if refusal != "" {
				conflict.shared |= transport
				if conflict.refusal == "" {
					conflict.refusal = refusal
				}
			}
		}
		if conflict.refusal != "" {
			conflicts = append(conflicts, conflict)
		}
	}
	slices.SortFunc(conflicts, func(a, b bindConflict) int {
		return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.tagA, b.tagA))
	})
	return conflicts
}

// bindRefusal binds the socket the way the core will and lets it go again. It names the
// failures the core, as the panel's child, is sure to share; any other is the core's to report.
func bindRefusal(bind bindAddr, streamSettings []byte, port int, transport transportBits, transparent, departing bool) string {
	if bind.v6only && isAnyListen(bind.listen) {
		return v6OnlyBindRefusal(bind.listen, streamSettings, port, transport, transparent, departing)
	}
	host := bind.listen
	if host == "" {
		host = "0.0.0.0"
	}
	address := net.JoinHostPort(host, strconv.Itoa(port))
	listen := net.ListenConfig{Control: coreListenControl}
	var err error
	if transport == transportUDP {
		var conn net.PacketConn
		if conn, err = listen.ListenPacket(context.Background(), "udp", address); err == nil {
			_ = conn.Close()
		}
	} else {
		var listener net.Listener
		if listener, err = listen.Listen(context.Background(), "tcp", address); err == nil {
			_ = listener.Close()
		}
	}
	return bindErrorRefusal(err, transparent)
}

// v6OnlyBindRefusal binds through the core's listener and socket options. An isolated
// port tolerates an ineffective option like the core does; sharing needs the effective bit.
func v6OnlyBindRefusal(listen string, streamSettings []byte, port int, transport transportBits, transparent, departing bool) string {
	sockopt, err := coreInboundSocketConfig(streamSettings)
	if err != nil {
		return fmt.Sprintf("sockopt.v6only cannot be built: %v", err)
	}
	socket, err := openCoreProbeSocket(context.Background(), listen, port, transport, sockopt)
	if err != nil {
		return bindErrorRefusal(err, transparent)
	}
	effective, err := probeSocketV6Only(socket)
	_ = socket.Close()
	if err != nil {
		return fmt.Sprintf("sockopt.v6only cannot be verified: %v", err)
	}
	if effective {
		return ""
	}
	// The core logs the failed option and keeps binding; tolerate that when the port is
	// otherwise unused, but refuse if the IPv4 side the option was meant to avoid is taken.
	// The old core's own sockets are departing, so they do not count as independent occupancy.
	if departing {
		return ""
	}
	return v6OnlyIneffectiveRefusal(port, transport, transparent)
}

func v6OnlyIneffectiveRefusal(port int, transport transportBits, transparent bool) string {
	address := net.JoinHostPort("0.0.0.0", strconv.Itoa(port))
	var err error
	ctx := context.Background()
	if transport == transportUDP {
		var conn net.PacketConn
		if conn, err = (&net.ListenConfig{}).ListenPacket(ctx, "udp", address); err == nil {
			_ = conn.Close()
		}
	} else {
		var listener net.Listener
		if listener, err = (&net.ListenConfig{}).Listen(ctx, "tcp", address); err == nil {
			_ = listener.Close()
		}
	}
	if err == nil {
		return ""
	}
	if refusal := bindErrorRefusal(err, transparent); refusal != "" {
		return "sockopt.v6only is not effective: " + refusal
	}
	return fmt.Sprintf("sockopt.v6only is not effective and IPv4 occupancy is unknown: %v", err)
}

func bindErrorRefusal(err error, transparent bool) string {
	switch {
	case errors.Is(err, syscall.EADDRINUSE):
		return "another process holds it"
	// IP_TRANSPARENT lets a tproxy inbound bind an address the host does not hold.
	case errors.Is(err, syscall.EADDRNOTAVAIL) && !transparent:
		return "this host has no such address"
	case errors.Is(err, syscall.EACCES):
		return "the panel may not bind it"
	}
	return ""
}

// bindConflicts reports inbounds of newCfg whose sockets collide. A collision the
// running config already serves is excused: it is demonstration, not a guess.
func bindConflicts(newCfg, runningCfg *xray.Config) []bindConflict {
	conflicts := rawBindConflicts(newCfg)
	if len(conflicts) == 0 {
		return nil
	}
	excused := runningBindPairs(runningCfg)
	if len(excused) == 0 {
		return conflicts
	}
	kept := make([]bindConflict, 0, len(conflicts))
	for _, c := range conflicts {
		if _, ok := excused[bindPairKey(c)]; !ok {
			kept = append(kept, c)
		}
	}
	return kept
}

// listeningInboundsByPort groups listening inbounds by port; shared by bind checks.
func listeningInboundsByPort(cfg *xray.Config) map[int][]*xray.InboundConfig {
	if cfg == nil {
		return nil
	}
	byPort := make(map[int][]*xray.InboundConfig, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		ib := &cfg.InboundConfigs[i]
		if ib.Port <= 0 || isNonListeningHandler(ib.Protocol) || isNonListeningStream(string(ib.StreamSettings)) {
			continue
		}
		byPort[ib.Port] = append(byPort[ib.Port], ib)
	}
	return byPort
}

// rawBindConflicts groups inbounds by port first: only a port two inbounds share
// is worth parsing transports for, which keeps the probe free on clean configs.
func rawBindConflicts(cfg *xray.Config) []bindConflict {
	byPort := listeningInboundsByPort(cfg)
	var conflicts []bindConflict
	for port, group := range byPort {
		if len(group) < 2 {
			continue
		}
		for i := range group {
			left := group[i]
			for j := i + 1; j < len(group); j++ {
				right := group[j]
				listenLeft, listenRight := configListen(left.Listen), configListen(right.Listen)
				bindLeft := bindAddr{listen: listenLeft, v6only: streamV6Only(string(left.StreamSettings))}
				bindRight := bindAddr{listen: listenRight, v6only: streamV6Only(string(right.StreamSettings))}
				if !listenOverlaps(bindLeft, bindRight) {
					continue
				}
				// One port carrying tcp on one inbound and udp on another is a
				// supported deployment (vless/tcp + hysteria2/udp), never a clash.
				shared := configTransports(left) & configTransports(right)
				if shared == 0 {
					continue
				}
				conflicts = append(conflicts, bindConflict{
					tagA:    left.Tag,
					tagB:    right.Tag,
					listen:  listenLeft,
					listenB: listenRight,
					port:    port,
					shared:  shared,
				})
			}
		}
	}
	// Port grouping iterates a map: order the report so the first conflict the
	// caller shows is the same on every restart.
	slices.SortFunc(conflicts, func(a, b bindConflict) int {
		return cmp.Or(cmp.Compare(a.port, b.port), cmp.Compare(a.tagA, b.tagA), cmp.Compare(a.tagB, b.tagB))
	})
	return conflicts
}

// runningBindPairs is what the core is demonstrably binding right now, keyed the
// way a new config's conflicts are, so only the identical one is excused.
func runningBindPairs(cfg *xray.Config) map[string]struct{} {
	conflicts := rawBindConflicts(cfg)
	if len(conflicts) == 0 {
		return nil
	}
	pairs := make(map[string]struct{}, len(conflicts))
	for _, c := range conflicts {
		pairs[bindPairKey(c)] = struct{}{}
	}
	return pairs
}

// bindPairKey is the socket set an excuse was granted for: the two listens, the
// port and the shared transports, never the tags, which the generator reorders.
func bindPairKey(c bindConflict) string {
	left, right := c.listen, c.listenB
	if left > right {
		left, right = right, left
	}
	return fmt.Sprintf("%d\x00%s\x00%s\x00%d", c.port, left, right, c.shared)
}

func displayListen(listen string) string {
	if isAnyListen(listen) {
		return "*"
	}
	return listen
}

// configListen decodes a generated inbound's listen field: absent or empty means
// every address, which is what the core does with an empty listen too.
func configListen(raw json_util.RawMessage) string {
	var listen string
	if len(raw) == 0 || json.Unmarshal(raw, &listen) != nil {
		return ""
	}
	return listen
}

// configTransports reads a generated inbound's transports through the same rule
// the save-time guards use, so the two cannot drift apart.
func configTransports(ib *xray.InboundConfig) transportBits {
	// "socks" is the panel's own bridge shape (injectAmneziawgnetSocks and
	// friends): its udp flag lives in settings like a mixed inbound's.
	if ib.Protocol == "socks" {
		return inboundTransports(model.Mixed, string(ib.StreamSettings), string(ib.Settings))
	}
	return inboundTransports(model.Protocol(ib.Protocol), string(ib.StreamSettings), string(ib.Settings))
}
