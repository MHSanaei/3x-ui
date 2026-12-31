package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// These hand a name to their server, which looks it up and connects from its own network, or connect to nothing.
var protocolsNotDialingHere = []string{
	"blackhole", "block",
	"http", "hysteria", "masque", "shadowsocks", "socks", "trojan", "vless", "vmess", "wireguard",
}

type egressOutbound struct {
	Tag, Protocol, TargetStrategy string
	Settings                      json.RawMessage
	StreamSettings                struct {
		Sockopt struct{ DialerProxy, DomainStrategy string }
	}
}

type egressOutbounds []egressOutbound

// uncheckedExit finds an outbound of the running core that connects to what a request through the bridge names,
// with no rule of its own against private addresses. A route that cannot be told counts as one.
func uncheckedExit(bridge string) *egressOutbound {
	// Overrides change under the same lock as the config that they belong to.
	lock.Lock()
	defer lock.Unlock()
	process := XrayProcess()
	if process == nil {
		return &egressOutbound{}
	}
	cfg := process.GetConfig()
	if cfg == nil {
		return &egressOutbound{}
	}
	var routing map[string]any
	var outbounds egressOutbounds
	if json.Unmarshal(cfg.RouterConfig, &routing) != nil || json.Unmarshal(cfg.OutboundConfigs, &outbounds) != nil {
		return &egressOutbound{}
	}
	rules, _ := routing["rules"].([]any)
	index := slices.IndexFunc(rules, func(rule any) bool {
		object, _ := rule.(map[string]any)
		return slices.Contains(readInboundTags(object["inboundTag"]), bridge)
	})
	if index < 0 {
		return &egressOutbound{}
	}
	exits := []int{outbounds.find(stringField(rules[index], "outboundTag"))}
	if balancer := stringField(rules[index], "balancerTag"); balancer != "" {
		exits = outbounds.ofBalancer(routing["balancers"], balancer, balancerOverrides.appliedTo(process, cfg, balancer))
	}
	return outbounds.unchecked(exits, map[int]bool{})
}

func (o egressOutbounds) find(tag string) int {
	return slices.IndexFunc(o, func(outbound egressOutbound) bool { return outbound.Tag == tag })
}

// ofBalancer lists every outbound that the balancer can use. One without a fallback that picks nothing
// leaves the request to the first outbound.
func (o egressOutbounds) ofBalancer(balancers any, tag, override string) []int {
	if override != "" {
		return []int{o.find(override)}
	}
	list, _ := balancers.([]any)
	index := slices.IndexFunc(list, func(balancer any) bool { return stringField(balancer, "tag") == tag })
	if index < 0 {
		return []int{-1}
	}
	exits := []int{0}
	if fallback := stringField(list[index], "fallbackTag"); fallback != "" {
		exits[0] = o.find(fallback)
	}
	object, _ := list[index].(map[string]any)
	for _, prefix := range readInboundTags(object["selector"]) {
		for i, outbound := range o {
			if outbound.Tag != "" && strings.HasPrefix(outbound.Tag, prefix) {
				exits = append(exits, i)
			}
		}
	}
	return exits
}

// unchecked is the first of the exits that connects by itself without a rule, nil when none does.
func (o egressOutbounds) unchecked(exits []int, seen map[int]bool) *egressOutbound {
	for _, index := range exits {
		if index < 0 || index >= len(o) {
			return &egressOutbound{}
		}
		if seen[index] {
			continue
		}
		seen[index] = true
		outbound := &o[index]
		var next []int
		switch protocol := strings.ToLower(outbound.Protocol); {
		case protocol == "loopback":
			// It routes the request once more, to any of the others.
			for i := range o {
				next = append(next, i)
			}
		case protocol != "freedom" && protocol != "direct":
			if !slices.Contains(protocolsNotDialingHere, protocol) {
				return outbound
			}
		case outbound.StreamSettings.Sockopt.DialerProxy != "":
			next = []int{o.find(outbound.StreamSettings.Sockopt.DialerProxy)}
		case !outbound.refusesPrivate():
			return outbound
		}
		if found := o.unchecked(next, seen); found != nil {
			return found
		}
	}
	return nil
}

// refusesPrivate reads the rules of a freedom outbound in the core's order: the first that matches decides.
func (e *egressOutbound) refusesPrivate() bool {
	var freedom conf.FreedomConfig
	if json.Unmarshal(e.Settings, &freedom) != nil {
		return false
	}
	rules := freedom.Firewall
	if rules == nil {
		rules = freedom.FinalRules
	}
	for _, rule := range rules {
		if rule == nil || (rule.Network != nil && !slices.Contains(rule.Network.Build(), xnet.Network_TCP)) {
			continue
		}
		if !strings.EqualFold(rule.Action, "block") {
			return false
		}
		if rule.Port == nil && rule.IP != nil && slices.Contains(*rule.IP, "geoip:private") {
			return true
		}
	}
	return false
}

// inDialOrder arranges a name's addresses as the outbound's own domain strategy does. Without one IPv4 goes
// first: a host's IPv6 is the one more often set up without working.
func (e *egressOutbound) inDialOrder(ips []net.IPAddr) []net.IPAddr {
	var freedom conf.FreedomConfig
	_ = json.Unmarshal(e.Settings, &freedom)
	var forced bool
	var families string
	for _, strategy := range []string{
		e.TargetStrategy, freedom.TargetStrategy, freedom.DomainStrategy, e.StreamSettings.Sockopt.DomainStrategy,
	} {
		if verb, versions, found := strings.Cut(strings.ToLower(strategy), "ip"); found {
			forced, families = verb == "force", versions
			break
		}
	}
	var first, rest []net.IPAddr
	for _, ip := range ips {
		if (ip.IP.To4() == nil) == strings.HasPrefix(families, "v6") {
			first = append(first, ip)
		} else {
			rest = append(rest, ip)
		}
	}
	if onlyOne := families == "v4" || families == "v6"; onlyOne && (forced || len(first) > 0) {
		return first
	}
	return append(first, rest...)
}

type askedAddressKey struct{}

// checkedAddressTransport asks a bridge for addresses checked here instead of the name, one after the other. The
// bridge reports success before the core has connected, so only the request shows that an address does not work.
type checkedAddressTransport struct {
	*http.Transport
	exit *egressOutbound
}

func newCheckedAddressTransport(transport *http.Transport, exit *egressOutbound) *checkedAddressTransport {
	dial := transport.DialContext
	// A proxy from the environment would be dialed in place of the checked address.
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if netsafe.AllowPrivateFromContext(ctx) {
			return dial(ctx, network, addr)
		}
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		address, ok := ctx.Value(askedAddressKey{}).(string)
		if !ok {
			return nil, errors.New("no checked address for the request")
		}
		return dial(ctx, network, net.JoinHostPort(address, port))
	}
	return &checkedAddressTransport{Transport: transport, exit: exit}
}

func (t *checkedAddressTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if netsafe.AllowPrivateFromContext(request.Context()) {
		return t.Transport.RoundTrip(request)
	}
	var response *http.Response
	err := netsafe.EachCheckedAddress(request.Context(), request.URL.Hostname(), t.exit.inDialOrder, func(address net.IPAddr, limit time.Duration) error {
		ctx, cancel := context.WithCancelCause(context.WithValue(request.Context(), askedAddressKey{}, address.String()))
		// Only the wait for the answer is limited: the body is read after this returns.
		timer := time.AfterFunc(limit, func() { cancel(context.DeadlineExceeded) })
		answer, err := t.Transport.RoundTrip(request.WithContext(ctx))
		if err == nil && timer.Stop() {
			response = answer
			return nil
		}
		if err == nil {
			_ = answer.Body.Close()
			err = context.DeadlineExceeded
		}
		cancel(err)
		return err
	})
	return response, err
}

// appliedTo is the outbound that an override makes the balancer use in process, "" without one.
func (s *balancerOverrideSet) appliedTo(process *xray.Process, cfg *xray.Config, balancer string) string {
	if s.process != process || s.targets[balancer] == "" {
		return ""
	}
	target, err := resolveOverrideTarget(cfg, s.targets[balancer])
	if err != nil {
		return s.targets[balancer]
	}
	return target
}
