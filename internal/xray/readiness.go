package xray

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/xtls/xray-core/app/proxyman/command"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var errForeignControlAPI = errors.New("control API does not belong to this configuration")

// CheckReady waits until the launched child's control API answers for its own
// handler roster and is still running. Survival alone is not readiness.
func (p *Process) CheckReady(ctx context.Context, window time.Duration) error {
	port := p.GetAPIPort()
	if port <= 0 {
		// No control API is configured; startup survival is the only evidence available.
		return nil
	}
	tag, emails := readinessProbe(p.GetConfig())
	if tag == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	var lastErr error
	for {
		err := probeHandlerReady(ctx, port, tag, emails)
		if err == nil {
			if !p.IsRunning() {
				return errors.New("Xray control API answered after the process exited")
			}
			return nil
		}
		lastErr = err
		if errors.Is(err, errForeignControlAPI) {
			return fmt.Errorf("Xray control API did not confirm this process: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("Xray control API did not answer within %s: %w", window, errors.Join(ctx.Err(), lastErr))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// readinessProbe picks one handler the HandlerService can report users for.
// Comparing the reply with the launched config rejects a foreign core on the port.
func readinessProbe(cfg *Config) (string, map[string]struct{}) {
	if cfg == nil {
		return "", nil
	}
	for i := range cfg.InboundConfigs {
		inbound := &cfg.InboundConfigs[i]
		if !readinessProtocol(inbound.Protocol) {
			continue
		}
		users := handlerAuthorization(inbound)
		emails := make(map[string]struct{}, len(users))
		for email := range users {
			if email != "" {
				emails[email] = struct{}{}
			}
		}
		if len(emails) > 0 {
			return inbound.Tag, emails
		}
	}
	return "", nil
}

func readinessProtocol(protocol string) bool {
	switch protocol {
	case "vless", "vmess", "trojan", "shadowsocks":
		return true
	default:
		return false
	}
}

func probeHandlerReady(ctx context.Context, port int, tag string, emails map[string]struct{}) error {
	api := XrayAPI{}
	if err := api.Init(port); err != nil {
		return err
	}
	defer api.Close()
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	response, err := (*api.HandlerServiceClient).GetInboundUsers(probe, &command.GetInboundUserRequest{Tag: tag})
	if err != nil {
		switch status.Code(err) {
		case codes.Unimplemented, codes.PermissionDenied:
			return fmt.Errorf("%w: %w", errForeignControlAPI, err)
		default:
			return err
		}
	}
	got := make(map[string]struct{}, len(response.Users))
	for _, user := range response.Users {
		got[user.Email] = struct{}{}
	}
	for email := range emails {
		if _, ok := got[email]; !ok {
			return fmt.Errorf("%w: handler %q does not expose the configured users", errForeignControlAPI, tag)
		}
	}
	return nil
}
