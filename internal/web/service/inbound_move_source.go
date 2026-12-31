package service

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// The stage digest binds the master payload; the source digest compares only transferable configuration.
func moveSourceConfigDigest(row model.Inbound, clients []model.Client) (string, error) {
	row.Id, row.UserId, row.Up, row.Down, row.LastTrafficResetTime = 0, 0, 0, 0, 0
	row.Enable, row.NodeID, row.ClientStats, row.OriginNodeGuid, row.Tag = false, nil, nil, "", ""
	row.FallbackParent, row.TrafficResetZone = nil, ""
	preserve := row.PreservesClientTraffic()
	row.PreserveClientTraffic = &preserve
	for _, field := range []*string{&row.Settings, &row.StreamSettings, &row.Sniffing} {
		fields := make(map[string]any)
		if strings.TrimSpace(*field) != "" {
			decoder := json.NewDecoder(strings.NewReader(*field))
			decoder.UseNumber()
			if err := decoder.Decode(&fields); err != nil {
				return "", inboundmove.ErrInvalidPlan
			}
		}
		if field == &row.Settings {
			delete(fields, "clients")
		}
		body, err := json.Marshal(fields)
		if err != nil {
			return "", err
		}
		*field = string(body)
	}
	normalized := make([]model.Client, len(clients))
	copy(normalized, clients)
	for i := range normalized {
		normalized[i].CreatedAt, normalized[i].UpdatedAt = 0, 0
	}
	slices.SortFunc(normalized, func(a, b model.Client) int { return cmp.Compare(a.Email, b.Email) })
	body, err := json.Marshal(MoveStagePayload{Inbound: row, Clients: normalized})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

// moveSourceConfigDigests are the digests that stand for the same inbound: over what its protocol carries, and
// over the whole clients, as v3.13.0 compares them and as a move begun there has stored it.
func moveSourceConfigDigests(row model.Inbound, clients []model.Client) ([]string, error) {
	carried := make([]model.Client, len(clients))
	for i, client := range clients {
		carried[i] = clientCarriedBy(row.Protocol, client)
	}
	digest, err := moveSourceConfigDigest(row, carried)
	if err != nil {
		return nil, err
	}
	whole, err := moveSourceConfigDigest(row, clients)
	return slices.Compact([]string{digest, whole}), err
}

// clientCarriedBy leaves out what an inbound of protocol does not carry of a client: the credentials of its other
// inbounds, and the host rules, which are ids of one panel.
func clientCarriedBy(protocol model.Protocol, c model.Client) model.Client {
	whole := c
	c.ID, c.Security, c.Password, c.Auth, c.Reverse, c.Secret, c.AdTag = "", "", "", "", nil, "", ""
	c.WireguardDevices, c.WgDeviceLimit, c.PrivateKey, c.PublicKey, c.PreSharedKey = nil, 0, "", "", ""
	c.AllowedIPs, c.KeepAlive, c.ForwardedPorts, c.ClientHostRuleIds = nil, nil, nil, nil
	switch protocol {
	case model.VLESS:
		c.ID, c.Reverse = whole.ID, whole.Reverse
	case model.VMESS:
		c.ID, c.Security = whole.ID, whole.Security
	case model.Trojan, model.Shadowsocks, model.MASQUE:
		c.Password = whole.Password
	case model.Hysteria:
		c.Auth = whole.Auth
	case model.WireGuard:
		c.WireguardDevices, c.WgDeviceLimit = whole.WireguardDevices, whole.WgDeviceLimit
		c.PrivateKey, c.PublicKey, c.PreSharedKey = whole.PrivateKey, whole.PublicKey, whole.PreSharedKey
		c.AllowedIPs, c.KeepAlive = whole.AllowedIPs, whole.KeepAlive
	}
	return c
}

func verifyMoveSourceConfig(tx *gorm.DB, row *model.Inbound, expected string) error {
	var dependencies int64
	if err := tx.Model(&model.InboundFallback{}).
		Where("master_id = ? OR child_id = ?", row.Id, row.Id).Count(&dependencies).Error; err != nil {
		return err
	}
	if dependencies != 0 {
		return ErrMoveDependencies
	}
	clients, err := (&ClientService{}).ListForInbound(tx, row.Id)
	if err != nil {
		return err
	}
	actual, err := moveSourceConfigDigests(*row, clients)
	if err != nil {
		return err
	}
	if !slices.Contains(actual, expected) {
		return inboundmove.ErrSourceStateChanged
	}
	return nil
}
