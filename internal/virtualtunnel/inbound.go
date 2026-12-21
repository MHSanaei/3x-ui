package virtualtunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/externalapp"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// IsVirtualInboundProtocol reports whether an inbound protocol is a local VPN daemon.
func IsVirtualInboundProtocol(protocol model.Protocol) bool {
	switch protocol {
	case model.OpenVPN, model.L2TP, model.PPTP, model.IKEv2, model.AnyConnect:
		return true
	}
	return false
}

func inboundConfig(inbound *model.Inbound) (*model.VirtualTunnel, error) {
	if inbound == nil {
		return nil, errors.New("inbound is nil")
	}
	if !IsVirtualInboundProtocol(inbound.Protocol) {
		return nil, fmt.Errorf("protocol %q is not a virtual tunnel", inbound.Protocol)
	}
	if inbound.Port < 1 || inbound.Port > 65535 {
		return nil, errors.New("port must be between 1 and 65535")
	}
	cfg := map[string]any{}
	if strings.TrimSpace(inbound.Settings) != "" {
		if err := json.Unmarshal([]byte(inbound.Settings), &cfg); err != nil {
			return nil, fmt.Errorf("invalid tunnel settings: %w", err)
		}
	}
	// Other Xray protocols keep the listener port in the inbound row; the generators
	// read it from settings, so mirror it there before decoding.
	cfg["port"] = inbound.Port
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return &model.VirtualTunnel{Id: inbound.Id, Name: inbound.Tag, Protocol: string(inbound.Protocol), Config: string(data)}, nil
}

// PrepareInbound validates settings and writes the protocol config files.
func PrepareInbound(inbound *model.Inbound) (*Spec, error) {
	tunnel, err := inboundConfig(inbound)
	if err != nil {
		return nil, err
	}
	return Prepare(tunnel)
}

func inboundDir(id int) string { return tunnelDir(id) }

// StartInbound writes configs and launches the tunnel daemon.
func StartInbound(inbound *model.Inbound) error {
	spec, err := PrepareInbound(inbound)
	if err != nil {
		return err
	}
	return manager.Start(&model.ExternalApp{
		Id:      inbound.Id,
		Name:    inbound.Tag,
		Command: spec.Command,
		Args:    joinArgs(spec.Args),
		WorkDir: spec.WorkDir,
		Env:     strings.Join(spec.Env, "\n"),
	})
}

// StopInbound terminates the tunnel daemon for an inbound.
func StopInbound(id int) error { return manager.Stop(id) }

// RestartInbound stops the daemon and starts it again from the current settings.
func RestartInbound(inbound *model.Inbound) error {
	if err := manager.Stop(inbound.Id); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for manager.Status(inbound.Id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if manager.Status(inbound.Id).Running {
		return errors.New("tunnel did not stop in time")
	}
	return StartInbound(inbound)
}

// InboundStatus returns the live daemon state.
func InboundStatus(id int) externalapp.Status { return manager.Status(id) }

// InboundLogs returns recent daemon output.
func InboundLogs(id int) string { return manager.Logs(id) }

// CleanupInbound stops the daemon and removes its generated files.
func CleanupInbound(id int) {
	_ = manager.Stop(id)
	deadline := time.Now().Add(3 * time.Second)
	for manager.Status(id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	_ = os.RemoveAll(inboundDir(id))
}

// RemoveInboundFiles handles a protocol switch to a non-tunnel protocol.
func RemoveInboundFiles(id int) {
	_ = manager.Stop(id)
	_ = os.RemoveAll(inboundDir(id))
}

// StartEnabledInbounds launches every enabled virtual tunnel after the panel boots.
func StartEnabledInbounds() {
	if database.GetDB() == nil {
		return
	}
	inbounds := []model.Inbound{}
	err := database.GetDB().Where("enable = ? AND protocol IN ?", true, []string{"openvpn", "l2tp", "pptp", "ikev2", "anyconnect"}).Find(&inbounds).Error
	if err != nil {
		logger.Warning("virtual tunnel autostart:", err)
		return
	}
	for i := range inbounds {
		if err := StartInbound(&inbounds[i]); err != nil {
			logger.Warningf("virtual tunnel %q startup: %v", inbounds[i].Tag, err)
		}
	}
}

// ValidateInbound performs the cheap checks before persisting an inbound.
func ValidateInbound(inbound *model.Inbound) error {
	if !IsVirtualInboundProtocol(inbound.Protocol) {
		return errors.New("not a virtual tunnel protocol")
	}
	if inbound.Port < 1 || inbound.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	switch inbound.Protocol {
	case model.PPTP:
		if inbound.Port != 1723 {
			return errors.New("PPTP uses port 1723")
		}
	case model.IKEv2:
		if inbound.Port != 500 {
			return errors.New("IKEv2 uses port 500 (UDP 500/4500)")
		}
	}
	return nil
}
