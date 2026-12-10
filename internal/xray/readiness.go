package xray

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/app/proxyman/command"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/wireguard"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

var errForeignControlAPI = errors.New("control API does not belong to this configuration")

type readinessIdentity struct {
	email, secret, preshared, allowed, keepalive string
}

type readinessTarget struct {
	tag, protocol string
	users         map[readinessIdentity]int
	listener      readinessListener
	network       string
	staticProxy   proto.Message
}

// An untagged blackhole cannot enter a balancer's tagged selection and is
// appended after the configured default. It never dials its random address.
// The witness exists only in the child's launch JSON and SenderSettings.
func launchConfig(cfg *Config) ([]byte, string, error) {
	if configAPIPort(cfg) <= 0 {
		raw, err := json.MarshalIndent(cfg, "", "  ")
		return raw, "", err
	}
	var address [16]byte
	if _, err := rand.Read(address[:]); err != nil {
		return nil, "", err
	}
	address[0] = 0xfd
	witness := netip.AddrFrom16(address).String()
	marker, err := json.Marshal(map[string]string{"protocol": "blackhole", "sendThrough": witness})
	if err != nil {
		return nil, "", err
	}
	var outbounds []json.RawMessage
	if len(cfg.OutboundConfigs) != 0 {
		if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
			return nil, "", err
		}
	}
	launch := *cfg
	launch.OutboundConfigs, err = json.Marshal(append(outbounds, marker))
	if err != nil {
		return nil, "", err
	}
	raw, err := json.MarshalIndent(&launch, "", "  ")
	return raw, witness, err
}

type readinessListener struct {
	address, transport, security string
	port                         uint32
}

func expectedReadinessListener(inbound *InboundConfig) (readinessListener, error) {
	var listen string
	if len(inbound.Listen) > 0 {
		if err := json.Unmarshal(inbound.Listen, &listen); err != nil {
			return readinessListener{}, errors.New("invalid inbound listen address")
		}
	}
	var stream struct {
		Network  conf.TransportProtocol
		Method   conf.TransportProtocol
		Security string
	}
	if len(inbound.StreamSettings) > 0 {
		if err := json.Unmarshal(inbound.StreamSettings, &stream); err != nil {
			return readinessListener{}, errors.New("invalid inbound transport")
		}
	}
	transport := "tcp"
	var err error
	if stream.Method == "" {
		stream.Method = stream.Network
	}
	if stream.Method != "" {
		transport, err = stream.Method.Build()
		if err != nil {
			return readinessListener{}, err
		}
	}
	var addr string
	if listen != "" && inbound.Protocol != "tun" {
		addr = xnet.ParseAddress(listen).String()
	}
	if stream.Security == "none" {
		stream.Security = ""
	}
	port := uint32(inbound.Port)
	if inbound.Protocol == "tun" || strings.HasPrefix(listen, "/") || strings.HasPrefix(listen, "@") {
		port = 0
	}
	return readinessListener{address: addr, port: port, transport: transport, security: stream.Security}, nil
}

func (expected readinessListener) matches(message *serial.TypedMessage) bool {
	if message == nil {
		return false
	}
	decoded, err := message.GetInstance()
	receiver, ok := decoded.(*proxyman.ReceiverConfig)
	if err != nil || !ok {
		return false
	}
	var addr string
	if listen := receiver.GetListen(); listen != nil {
		addr = listen.AsAddress().String()
	}
	ports := receiver.GetPortList().GetRange()
	if expected.port == 0 {
		if len(ports) != 0 {
			return false
		}
	} else if len(ports) != 1 || ports[0].GetFrom() != expected.port || ports[0].GetTo() != expected.port {
		return false
	}
	stream := receiver.GetStreamSettings()
	transport := stream.GetProtocolName()
	if transport == "" {
		transport = "tcp"
	}
	security := stream.GetSecurityType()
	if i := strings.LastIndex(security, "."); i >= 0 {
		security = security[:i]
		security = security[strings.LastIndex(security, ".")+1:]
	}
	return addr == expected.address && transport == expected.transport && security == expected.security
}

func verifyLaunchWitness(ctx context.Context, api command.HandlerServiceClient, witness string) error {
	if witness == "" {
		return fmt.Errorf("%w: launch witness unavailable", errForeignControlAPI)
	}
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	response, err := api.ListOutbounds(probe, &command.ListOutboundsRequest{})
	if err != nil {
		return err
	}
	for _, outbound := range response.GetOutbounds() {
		if outbound.GetTag() != "" || outbound.GetProxySettings().GetType() != "xray.proxy.blackhole.Config" {
			continue
		}
		sender := outbound.GetSenderSettings()
		if sender == nil {
			continue
		}
		instance, err := sender.GetInstance()
		config, ok := instance.(*proxyman.SenderConfig)
		if err == nil && ok && config.GetVia() != nil && config.GetVia().AsAddress().IP().String() == witness {
			return nil
		}
	}
	return fmt.Errorf("%w: launch witness differs", errForeignControlAPI)
}

// CheckReady verifies registered handlers and user identities through the Xray
// control API. With no API configured, callers only have startup survival.
func (p *Process) CheckReady(ctx context.Context, window time.Duration) error {
	return p.checkReady(ctx, window, p.GetConfig(), true)
}

// CheckEffectiveReady also verifies a candidate credential snapshot against a
// running child, without changing its last reconciled configuration.
func (p *Process) CheckEffectiveReady(ctx context.Context, window time.Duration, config *Config) error {
	return p.checkReady(ctx, window, config, false)
}

func (p *Process) checkReady(ctx context.Context, window time.Duration, config *Config, checkSockets bool) error {
	p.mu.RLock()
	port, witness, done, pid := p.apiPort, p.readinessWitness, p.done, p.pid
	p.mu.RUnlock()
	if port <= 0 {
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	targets, err := readinessTargets(config)
	if err != nil {
		return err
	}
	api := XrayAPI{}
	if err := api.Init(port); err != nil {
		return err
	}
	defer api.Close()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		client := *api.HandlerServiceClient
		err := verifyLaunchWitness(ctx, client, witness)
		if err == nil {
			err = probeReady(ctx, client, targets)
		}
		if err == nil && checkSockets {
			err = checkLaunchSockets(ctx, pid, targets)
		}
		if err == nil {
			err = verifyLaunchWitness(ctx, client, witness)
		}
		if err == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			p.mu.RLock()
			sameLaunch := p.done == done
			p.mu.RUnlock()
			if !sameLaunch || !p.IsRunning() {
				return errors.New("Xray control API answered after the process exited")
			}
			return nil
		}
		if errors.Is(err, errForeignControlAPI) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Xray control API did not answer within %s: %w", window, errors.Join(ctx.Err(), err))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func readinessTargets(cfg *Config) ([]readinessTarget, error) {
	if cfg == nil {
		return nil, nil
	}
	targets := make([]readinessTarget, 0, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		listener, err := expectedReadinessListener(inbound)
		if err != nil {
			return nil, fmt.Errorf("build Xray listener %q: %w", inbound.Tag, err)
		}
		target := readinessTarget{tag: inbound.Tag, protocol: inbound.Protocol, listener: listener, network: readinessSocketNetwork(inbound, listener)}
		if readinessCredentialField(inbound.Protocol) != "" || inbound.Protocol == "wireguard" {
			users, err := readinessUsers(inbound)
			if err != nil {
				return nil, fmt.Errorf("build Xray readiness identities for handler %q: %w", inbound.Tag, err)
			}
			target.users = users
		}
		if target.users == nil {
			snapshot, err := json.Marshal(inbound)
			if err != nil {
				return nil, errors.New("invalid static inbound configuration")
			}
			var source conf.InboundDetourConfig
			if err := json.Unmarshal(snapshot, &source); err != nil {
				return nil, errors.New("invalid static inbound configuration")
			}
			built, err := source.Build()
			if err != nil || built.GetProxySettings() == nil {
				return nil, fmt.Errorf("cannot build static handler %q", inbound.Tag)
			}
			target.staticProxy, err = built.GetProxySettings().GetInstance()
			if err != nil {
				return nil, fmt.Errorf("cannot read static handler %q", inbound.Tag)
			}
		}
		targets = append(targets, target)
	}
	return targets, nil
}

func readinessUsers(inbound *InboundConfig) (map[readinessIdentity]int, error) {
	users := make(map[readinessIdentity]int)
	if len(inbound.Settings) == 0 {
		return users, nil
	}
	if inbound.Protocol == "wireguard" {
		var settings struct {
			Peers []conf.WireGuardPeerConfig `json:"peers"`
		}
		if err := json.Unmarshal(inbound.Settings, &settings); err != nil {
			return nil, err
		}
		for _, peer := range settings.Peers {
			built, err := peer.Build()
			if err != nil {
				return nil, errors.New("invalid WireGuard peer settings")
			}
			account, err := built.AsAccount()
			if err != nil {
				return nil, errors.New("invalid WireGuard peer account")
			}
			protoPeer := account.(*wireguard.MemoryAccount).ToProto().(*wireguard.PeerConfig)
			users[readinessPeer(peer.Email, protoPeer)]++
		}
		return users, nil
	}
	type credential struct {
		Email, ID, Password, Pass, Auth string
		Address                         json.RawMessage
	}
	var settings struct {
		credential
		Method  string
		Clients []credential
		Users   []credential
	}
	if err := json.Unmarshal(inbound.Settings, &settings); err != nil {
		return nil, err
	}
	entries := settings.Clients
	if entries == nil {
		entries = settings.Users
	}
	if inbound.Protocol == "shadowsocks" {
		// Single-user and relay Shadowsocks 2022 use static keys and do not
		// implement UserManager. Their handler must still be registered.
		if strings.HasPrefix(strings.ToLower(settings.Method), "2022-") {
			if len(entries) == 0 || (len(entries[0].Address) > 0 && string(entries[0].Address) != "null") {
				return nil, nil
			}
		} else if entries == nil {
			entries = []credential{settings.credential}
		}
	}
	field := readinessCredentialField(inbound.Protocol)
	for _, entry := range entries {
		var secret string
		switch field {
		case "id":
			secret = entry.ID
		case "password":
			secret = entry.Password
		case "auth":
			secret = entry.Auth
		case "pass":
			secret = entry.Pass
		}
		if secret == "" {
			return nil, errors.New("invalid Xray client credential")
		}
		if field == "id" {
			id, err := uuid.ParseString(secret)
			if err != nil {
				return nil, errors.New("invalid Xray client identifier")
			}
			secret = id.String()
		}
		users[readinessIdentity{email: entry.Email, secret: secret}]++
	}
	return users, nil
}

func readinessCredentialField(protocol string) string {
	switch protocol {
	case "vless", "vmess":
		return "id"
	case "trojan", "shadowsocks":
		return "password"
	case "hysteria":
		return "auth"
	case "masque":
		return "pass"
	default:
		return ""
	}
}

func probeReady(ctx context.Context, api command.HandlerServiceClient, targets []readinessTarget) error {
	response, err := api.ListInbounds(ctx, &command.ListInboundsRequest{})
	if err != nil {
		return err
	}
	if len(response.GetInbounds()) != len(targets) {
		return fmt.Errorf("%w: inbound handler inventory differs", errForeignControlAPI)
	}
	// The commander's generated API outbound is not an inbound. A configured
	// API routing inbound is in the desired inventory and checked normally.
	registered := make(map[string][]*core.InboundHandlerConfig, len(response.GetInbounds()))
	for _, inbound := range response.GetInbounds() {
		tag := inbound.GetTag()
		registered[tag] = append(registered[tag], inbound)
	}
	for _, target := range targets {
		handlers := registered[target.tag]
		index := slices.IndexFunc(handlers, func(entry *core.InboundHandlerConfig) bool {
			if !target.listener.matches(entry.GetReceiverSettings()) {
				return false
			}
			if target.staticProxy == nil {
				return true
			}
			if entry.GetProxySettings() == nil {
				return false
			}
			proxy, err := entry.GetProxySettings().GetInstance()
			return err == nil && proto.Equal(target.staticProxy, proxy)
		})
		if index < 0 {
			return fmt.Errorf("%w: configuration for handler %q differs", errForeignControlAPI, target.tag)
		}
		registered[target.tag] = slices.Delete(handlers, index, index+1)
		if target.users != nil {
			if err := probeHandlerReady(ctx, api, target); err != nil {
				return err
			}
		}
	}
	return nil
}

func probeHandlerReady(ctx context.Context, api command.HandlerServiceClient, target readinessTarget) error {
	response, err := api.GetInboundUsers(ctx, &command.GetInboundUserRequest{Tag: target.tag})
	if err != nil {
		return fmt.Errorf("handler %q is not ready: %w", target.tag, err)
	}
	got := make(map[readinessIdentity]int, len(response.GetUsers()))
	for _, user := range response.GetUsers() {
		message := user.GetAccount()
		if user == nil || message == nil {
			return fmt.Errorf("%w: missing account on handler %q", errForeignControlAPI, target.tag)
		}
		if target.protocol == "wireguard" {
			decoded, err := message.GetInstance()
			peer, ok := decoded.(*wireguard.PeerConfig)
			if err != nil || !ok || peer.GetPublicKey() == "" {
				return fmt.Errorf("%w: invalid WireGuard account on handler %q", errForeignControlAPI, target.tag)
			}
			got[readinessPeer(user.Email, peer)]++
			continue
		}
		secret := accountSecret(target.protocol, message)
		if secret == "" {
			return fmt.Errorf("%w: invalid account on handler %q", errForeignControlAPI, target.tag)
		}
		got[readinessIdentity{email: user.Email, secret: secret}]++
	}
	if !maps.Equal(got, target.users) {
		return fmt.Errorf("%w: handler %q roster or credentials differ", errForeignControlAPI, target.tag)
	}
	return nil
}

func readinessPeer(email string, peer *wireguard.PeerConfig) readinessIdentity {
	ips := slices.Clone(peer.AllowedIps)
	slices.Sort(ips)
	return readinessIdentity{
		email: email, secret: peer.PublicKey, preshared: peer.PreSharedKey,
		allowed: strings.Join(ips, ","), keepalive: peer.KeepAlive,
	}
}

// Accounts for these protocols expose their unencrypted credential in field 1.
func accountSecret(protocol string, message *serial.TypedMessage) string {
	expectedType := "xray.proxy." + protocol + ".Account"
	if protocol == "hysteria" {
		expectedType = "xray.proxy.hysteria.account.Account"
	}
	actualType := message.GetType()
	compatible := actualType == expectedType ||
		(protocol == "shadowsocks" && actualType == "xray.proxy.shadowsocks_2022.Account")
	if !compatible {
		return ""
	}
	var secret string
	for value := message.GetValue(); len(value) > 0; {
		field, kind, header := protowire.ConsumeTag(value)
		if header < 0 {
			return ""
		}
		value = value[header:]
		size := protowire.ConsumeFieldValue(field, kind, value)
		if size < 0 {
			return ""
		}
		if field == 1 {
			if kind != protowire.BytesType || secret != "" {
				return ""
			}
			raw, _ := protowire.ConsumeBytes(value)
			secret = string(raw)
		}
		value = value[size:]
	}
	return secret
}
