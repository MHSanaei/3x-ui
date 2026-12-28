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
	actual, err := moveSourceConfigDigest(*row, clients)
	if err != nil {
		return err
	}
	if actual != expected {
		return inboundmove.ErrSourceStateChanged
	}
	return nil
}
