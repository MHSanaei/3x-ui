package virtualtunnel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/procman"
)

// IsVirtualInboundProtocol reports whether an inbound protocol is a local VPN daemon.
func IsVirtualInboundProtocol(protocol model.Protocol) bool {
	return protocol == model.OpenVPN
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
	return reconcileInbound(&inbound)
}

var (
	virtualInboundRunning = func(id int) bool { return InboundStatus(id).Running }
	restartVirtualInbound = RestartInbound
)

// ReconcileInbound rewrites credentials and kills removed or rotated OpenVPN sessions.
func ReconcileInbound(id int, forceKickEmails ...string) error {
	var inbound model.Inbound
	if err := database.GetDB().First(&inbound, id).Error; err != nil {
		return err
	}
	if !IsVirtualInboundProtocol(inbound.Protocol) || !inbound.Enable {
		return nil
	}
	return reconcileInbound(&inbound, forceKickEmails...)
}

func reconcileInbound(inbound *model.Inbound, forceKickEmails ...string) error {
	if inbound == nil || !IsVirtualInboundProtocol(inbound.Protocol) || !inbound.Enable {
		return nil
	}
	dir := inboundDir(inbound.Id)
	oldUsers := readOpenVPNUsers(filepath.Join(dir, "users.tsv"))
	if _, err := PrepareInbound(inbound); err != nil {
		return err
	}
	newUsers := readOpenVPNUsers(filepath.Join(dir, "users.tsv"))
	if !virtualInboundRunning(inbound.Id) {
		return nil
	}
	targets := map[string]struct{}{}
	for email, oldPassword := range oldUsers {
		if newPassword, ok := newUsers[email]; !ok || newPassword != oldPassword {
			targets[email] = struct{}{}
		}
	}
	for _, email := range forceKickEmails {
		if strings.TrimSpace(email) != "" {
			targets[email] = struct{}{}
		}
	}
	if len(targets) == 0 {
		return nil
	}
	var kickErrs []error
	for email := range targets {
		if err := killOpenVPNClient(dir, email); err != nil {
			kickErrs = append(kickErrs, err)
		}
	}
	if len(kickErrs) > 0 {
		logger.Warningf("OpenVPN targeted kick failed on inbound %d; restarting it: %v", inbound.Id, errors.Join(kickErrs...))
		if err := restartVirtualInbound(inbound); err != nil {
			return errors.Join(errors.Join(kickErrs...), err)
		}
	}
	return nil
}

func readOpenVPNUsers(path string) map[string]string {
	users := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return users
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		email, password, ok := strings.Cut(line, "\t")
		if !ok || email == "" {
			continue
		}
		users[email] = password
	}
	return users
}

// SyncEnabledInbounds reconciles enabled OpenVPN inbounds whose credentials changed.
func SyncEnabledInbounds() {
	if database.GetDB() == nil {
		return
	}
	var rows []model.Inbound
	if err := database.GetDB().Where("enable = ? AND protocol = ?", true, model.OpenVPN).Find(&rows).Error; err != nil {
		logger.Warning("OpenVPN credential reconcile:", err)
		return
	}
	for i := range rows {
		inbound := &rows[i]
		clients, err := activeInboundClients(inbound.Id)
		if err != nil {
			logger.Warningf("OpenVPN reconcile inbound %d: %v", inbound.Id, err)
			continue
		}
		if openVPNUsersMatch(clients, readOpenVPNUsers(filepath.Join(inboundDir(inbound.Id), "users.tsv"))) {
			continue
		}
		if err := reconcileInbound(inbound); err != nil {
			logger.Warningf("OpenVPN reconcile inbound %d: %v", inbound.Id, err)
		}
	}
}

func openVPNUsersMatch(clients []model.TunnelClient, stored map[string]string) bool {
	if len(clients) != len(stored) {
		return false
	}
	for _, client := range clients {
		if stored[client.Email] != client.Password {
			return false
		}
	}
	return true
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
	return spec, nil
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
	_ = os.Remove(openVPNManagementSocketPath(inboundDir(inbound.Id)))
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

// StopInbound terminates the tunnel daemon and withdraws its network rules.
func StopInbound(id int) error {
	return errors.Join(manager.Stop(id), RemoveNetworkRules(id))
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
	err := database.GetDB().Where("enable = ? AND protocol = ?", true, model.OpenVPN).Find(&inbounds).Error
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
	return nil
}
