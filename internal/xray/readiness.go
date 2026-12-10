package xray

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	routerService "github.com/xtls/xray-core/app/router/command"
	"github.com/xtls/xray-core/common/serial"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
)

var errForeignControlAPI = errors.New("control API does not belong to this configuration")

// readinessProbeTag only asks the control API to answer; a missing tag is a reply.
const readinessProbeTag = "panel-readiness-probe"

type readinessTarget struct {
	tag   string
	users map[string]string // email -> expected credential, empty when not comparable
}

// CheckReady waits until the launched child's control API answers for every
// configured handler and its exact roster. Survival alone is not readiness.
func (p *Process) CheckReady(ctx context.Context, window time.Duration) error {
	port := p.GetAPIPort()
	if port <= 0 {
		// No control API is configured; startup survival is the only evidence available.
		return nil
	}
	targets := readinessTargets(p.GetConfig())
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	var lastErr error
	for {
		err := probeControlAPI(ctx, port)
		if err == nil {
			for _, target := range targets {
				if err = probeHandlerReady(ctx, port, target); err != nil {
					break
				}
			}
		}
		if err == nil {
			if !p.IsRunning() {
				return errors.New("Xray control API answered after the process exited")
			}
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("Xray control API did not answer within %s: %w", window, errors.Join(ctx.Err(), lastErr))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// readinessTargets covers every handler the HandlerService can report, so a
// single healthy inbound cannot hide a stale or missing sibling.
func readinessTargets(cfg *Config) []readinessTarget {
	if cfg == nil {
		return nil
	}
	targets := make([]readinessTarget, 0, len(cfg.InboundConfigs))
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if !readinessProtocol(inbound.Protocol) {
			continue
		}
		targets = append(targets, readinessTarget{tag: inbound.Tag, users: readinessUsers(inbound)})
	}
	return targets
}

func readinessProtocol(protocol string) bool {
	switch protocol {
	case "vless", "vmess", "trojan", "shadowsocks", "hysteria", "wireguard":
		return true
	default:
		return false
	}
}

func readinessUsers(inbound *InboundConfig) map[string]string {
	users := make(map[string]string)
	var settings struct {
		Clients []map[string]any `json:"clients"`
		Peers   []map[string]any `json:"peers"`
	}
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return users
	}
	field := readinessCredentialField(inbound.Protocol)
	for _, entries := range [][]map[string]any{settings.Clients, settings.Peers} {
		for _, entry := range entries {
			email, _ := entry["email"].(string)
			if email == "" {
				continue
			}
			secret := ""
			if field != "" {
				secret, _ = entry[field].(string)
			}
			users[email] = secret
		}
	}
	return users
}

func readinessCredentialField(protocol string) string {
	switch protocol {
	case "vless", "vmess":
		return "id"
	case "trojan", "shadowsocks":
		return "password"
	case "hysteria":
		return "auth"
	default:
		return ""
	}
}

// probeControlAPI separates a live Xray control plane from a foreign listener.
func probeControlAPI(ctx context.Context, port int) error {
	api := XrayAPI{}
	if err := api.Init(port); err != nil {
		return err
	}
	defer api.Close()
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	_, err := (*api.RoutingServiceClient).GetBalancerInfo(probe, &routerService.GetBalancerInfoRequest{Tag: readinessProbeTag})
	if err == nil || controlAPIReplied(err) {
		return nil
	}
	if status.Code(err) != codes.Unimplemented {
		return err
	}
	_, err = (*api.HandlerServiceClient).GetInboundUsers(probe, &command.GetInboundUserRequest{Tag: readinessProbeTag})
	if err == nil || controlAPIReplied(err) {
		return nil
	}
	return fmt.Errorf("%w: %w", errForeignControlAPI, err)
}

// probeHandlerReady requires the exact expected roster and, where the API
// exposes the account, the same credential for every expected email.
func probeHandlerReady(ctx context.Context, port int, target readinessTarget) error {
	api := XrayAPI{}
	if err := api.Init(port); err != nil {
		return err
	}
	defer api.Close()
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	response, err := (*api.HandlerServiceClient).GetInboundUsers(probe, &command.GetInboundUserRequest{Tag: target.tag})
	if err != nil {
		switch status.Code(err) {
		case codes.Unimplemented, codes.PermissionDenied:
			return fmt.Errorf("%w: %w", errForeignControlAPI, err)
		default:
			return fmt.Errorf("handler %q is not ready: %w", target.tag, err)
		}
	}
	got := make(map[string]string, len(response.Users))
	for _, user := range response.Users {
		if user == nil {
			continue
		}
		got[user.Email] = accountSecret(user.Account)
	}
	if len(got) != len(target.users) {
		return fmt.Errorf("%w: handler %q roster differs", errForeignControlAPI, target.tag)
	}
	for email, want := range target.users {
		secret, ok := got[email]
		if !ok {
			return fmt.Errorf("%w: handler %q does not expose %q", errForeignControlAPI, target.tag, email)
		}
		if want != "" && secret != "" && secret != want {
			return fmt.Errorf("%w: handler %q credential differs", errForeignControlAPI, target.tag)
		}
	}
	return nil
}

// accountSecret reads the first string field every supported account type uses
// for its credential: UUID for VLESS/VMess, password or auth for the rest.
func accountSecret(message *serial.TypedMessage) string {
	if message == nil {
		return ""
	}
	value := message.GetValue()
	field, kind, n := protowire.ConsumeTag(value)
	if n < 0 || field != 1 || kind != protowire.BytesType {
		return ""
	}
	raw, _ := protowire.ConsumeBytes(value[n:])
	return string(raw)
}

func controlAPIReplied(err error) bool {
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return false
	default:
		return true
	}
}
