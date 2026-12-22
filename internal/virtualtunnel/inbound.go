package virtualtunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/procman"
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
	// IKEv2's certificate must name the address clients dial; before a request
	// arrives the inbound address is the only one known.
	if inbound.Protocol == model.IKEv2 {
		if identity, _ := cfg["serverIdentity"].(string); strings.TrimSpace(identity) == "" {
			if address := ResolveServerAddress(inbound, ""); address != "" {
				cfg["serverIdentity"] = address
			}
		}
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	clients, err := activeInboundClients(inbound.Id)
	if err != nil {
		return nil, err
	}
	return &model.VirtualTunnel{Id: inbound.Id, Name: inbound.Tag, Protocol: string(inbound.Protocol), Config: string(data), Clients: clients}, nil
}

// activeInboundClients reads the enabled panel clients linked to a virtual inbound.
func activeInboundClients(inboundID int) ([]model.TunnelClient, error) {
	if inboundID <= 0 || database.GetDB() == nil {
		return nil, nil
	}
	rows := []struct {
		Email    string
		Password string
	}{}
	err := database.GetDB().Table("clients").
		Select("clients.email AS email, clients.password AS password").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Where("client_inbounds.inbound_id = ? AND clients.enable = ?", inboundID, true).
		Order("clients.id").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	clients := make([]model.TunnelClient, 0, len(rows))
	for _, row := range rows {
		name := strings.TrimSpace(row.Email)
		if name == "" || row.Password == "" {
			continue
		}
		if strings.ContainsAny(name+row.Password, "\r\n\t") {
			continue
		}
		clients = append(clients, model.TunnelClient{Email: name, Password: row.Password})
	}
	return clients, nil
}

// RefreshInbound regenerates files and restarts the daemon for an enabled virtual inbound.
func RefreshInbound(id int) error {
	var inbound model.Inbound
	if err := database.GetDB().First(&inbound, id).Error; err != nil {
		return err
	}
	if !IsVirtualInboundProtocol(inbound.Protocol) || !inbound.Enable {
		return nil
	}
	return RestartInbound(&inbound)
}

// PrepareInbound validates settings and writes the protocol config files.
func PrepareInbound(inbound *model.Inbound) (*Spec, error) {
	tunnel, err := inboundConfig(inbound)
	if err != nil {
		return nil, err
	}
	spec, err := Prepare(tunnel)
	if err != nil {
		return nil, err
	}
	if inbound.Protocol == model.L2TP || inbound.Protocol == model.PPTP {
		if err := syncPPPSecrets(); err != nil {
			return nil, err
		}
	}
	return spec, nil
}

// syncPPPSecrets rebuilds pppd's shared chap-secrets from the enabled L2TP/PPTP clients.
func syncPPPSecrets() error {
	if database.GetDB() == nil {
		return nil
	}
	if _, err := os.Stat("/etc/ppp"); err != nil {
		return nil
	}
	rows := []struct {
		Email    string
		Password string
		Protocol string
	}{}
	err := database.GetDB().Table("clients").
		Select("clients.email AS email, clients.password AS password, inbounds.protocol AS protocol").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
		Where("clients.enable = ? AND inbounds.enable = ? AND inbounds.protocol IN ?", true, true, []string{"l2tp", "pptp"}).
		Order("clients.id").
		Scan(&rows).Error
	if err != nil {
		return err
	}
	lines := []string{"# Managed by 3x-ui VPN inbounds; changes here are overwritten."}
	for _, row := range rows {
		if row.Email == "" || row.Password == "" || strings.ContainsAny(row.Email+row.Password, "\r\n\t") {
			continue
		}
		server := "l2tpd"
		if row.Protocol == "pptp" {
			server = "pptpd"
		}
		lines = append(lines, row.Email+" "+server+" "+row.Password+" *")
	}
	return os.WriteFile("/etc/ppp/chap-secrets", []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// SyncPPPSecrets refreshes the shared L2TP/PPTP credentials after membership changes.
func SyncPPPSecrets() error { return syncPPPSecrets() }

func removeSharedConfig(id int) {
	removed := removeSwanctlFiles(swanctlBaseDir, fmt.Sprintf("xui-ikev2-%d", id))
	for _, path := range []string{
		fmt.Sprintf("/etc/ipsec.d/xui-l2tp-%d.conf", id),
		fmt.Sprintf("/etc/ipsec.d/xui-l2tp-%d.secrets", id),
	} {
		if err := os.Remove(path); err == nil {
			removed = true
		}
	}
	if removed {
		_ = exec.Command("swanctl", "--load-all").Run()
		_ = exec.Command("ipsec", "update").Run()
	}
}

func inboundDir(id int) string { return tunnelDir(id) }

// StartInbound writes configs and launches the tunnel daemon.
func StartInbound(inbound *model.Inbound) error {
	spec, err := PrepareInbound(inbound)
	if err != nil {
		return err
	}
	if err := ApplyNetworkRules(inbound); err != nil {
		return err
	}
	if err := manager.Start(&procman.Spec{
		Id:      inbound.Id,
		Name:    inbound.Tag,
		Command: spec.Command,
		Args:    joinArgs(spec.Args),
		WorkDir: spec.WorkDir,
		Env:     strings.Join(spec.Env, "\n"),
	}); err != nil {
		_ = RemoveNetworkRules(inbound.Id)
		return err
	}
	return nil
}

// StopInbound terminates the tunnel daemon and withdraws its strongSwan registration.
func StopInbound(id int) error {
	err := manager.Stop(id)
	removeSharedConfig(id)
	return errors.Join(err, RemoveNetworkRules(id))
}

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
func InboundStatus(id int) procman.Status { return manager.Status(id) }

// InboundLogs returns recent daemon output.
func InboundLogs(id int) string { return manager.Logs(id) }

// CleanupInbound stops the daemon and removes its generated files.
func CleanupInbound(id int) {
	_ = manager.Stop(id)
	deadline := time.Now().Add(3 * time.Second)
	for manager.Status(id).Running && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	removeSharedConfig(id)
	_ = RemoveNetworkRules(id)
	_ = os.RemoveAll(inboundDir(id))
}

// RemoveInboundFiles handles a protocol switch to a non-tunnel protocol.
func RemoveInboundFiles(id int) {
	_ = manager.Stop(id)
	_ = RemoveNetworkRules(id)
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

// RestartEnabledInbounds reapplies generated credentials after quota enforcement.
func RestartEnabledInbounds() {
	if database.GetDB() == nil {
		return
	}
	inbounds := []model.Inbound{}
	if err := database.GetDB().Where("enable = ? AND protocol IN ?", true, []string{"openvpn", "l2tp", "pptp", "ikev2", "anyconnect"}).Find(&inbounds).Error; err != nil {
		logger.Warning("virtual tunnel credential refresh:", err)
		return
	}
	for i := range inbounds {
		if err := RestartInbound(&inbounds[i]); err != nil {
			logger.Warningf("virtual tunnel %q credential refresh: %v", inbounds[i].Tag, err)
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
