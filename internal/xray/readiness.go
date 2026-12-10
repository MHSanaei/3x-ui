package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/uuid"
	"github.com/xtls/xray-core/infra/conf"
	"github.com/xtls/xray-core/proxy/wireguard"
	"google.golang.org/protobuf/encoding/protowire"
)

var errForeignControlAPI = errors.New("control API does not belong to this configuration")

type readinessIdentity struct {
	email, secret, preshared, allowed, keepalive string
}

type readinessTarget struct {
	tag, protocol string
	users         map[readinessIdentity]int
}

// CheckReady verifies registered handlers and user identities through the Xray
// control API. With no API configured, callers only have startup survival.
func (p *Process) CheckReady(ctx context.Context, window time.Duration) error {
	port := p.GetAPIPort()
	if port <= 0 {
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	targets, err := readinessTargets(p.GetConfig())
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
		err := probeReady(ctx, *api.HandlerServiceClient, targets)
		if err == nil {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !p.IsRunning() {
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
		target := readinessTarget{tag: inbound.Tag, protocol: inbound.Protocol}
		if readinessCredentialField(inbound.Protocol) != "" || inbound.Protocol == "wireguard" {
			users, err := readinessUsers(inbound)
			if err != nil {
				return nil, fmt.Errorf("build Xray readiness identities for handler %q: %w", inbound.Tag, err)
			}
			target.users = users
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
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	response, err := api.ListInbounds(probe, &command.ListInboundsRequest{IsOnlyTags: true})
	cancel()
	if err != nil {
		return err
	}
	registered := make(map[string]int, len(response.GetInbounds()))
	for _, inbound := range response.GetInbounds() {
		registered[inbound.GetTag()]++
	}
	for _, target := range targets {
		if registered[target.tag] == 0 {
			return fmt.Errorf("%w: handler %q is missing", errForeignControlAPI, target.tag)
		}
		registered[target.tag]--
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
