package service

import (
	"encoding/json"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
)

type virtualInboundMember struct {
	InboundId int    `gorm:"column:inbound_id"`
	Email     string `gorm:"column:email"`
	Enable    bool   `gorm:"column:enable"`
	Comment   string `gorm:"column:comment"`
}

// loadVirtualInboundMembers reads the canonical client_inbounds links for VPN inbounds.
func loadVirtualInboundMembers(db *gorm.DB, ids []int) ([]virtualInboundMember, error) {
	members := make([]virtualInboundMember, 0)
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []virtualInboundMember
		err := db.Table("client_inbounds").
			Select("client_inbounds.inbound_id AS inbound_id, clients.email AS email, clients.enable AS enable, clients.comment AS comment").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("client_inbounds.inbound_id IN ?", batch).
			Order("client_inbounds.inbound_id ASC, clients.id ASC").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		members = append(members, rows...)
	}
	return members, nil
}

func virtualInboundIDs(inbounds []*model.Inbound) []int {
	ids := make([]int, 0)
	for _, inbound := range inbounds {
		if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			ids = append(ids, inbound.Id)
		}
	}
	return ids
}

func virtualInboundMemberships(members []virtualInboundMember) map[int][]inboundsummary.Membership {
	result := make(map[int][]inboundsummary.Membership)
	for _, member := range members {
		if member.Email == "" {
			continue
		}
		result[member.InboundId] = append(result[member.InboundId], inboundsummary.Membership{
			Email: member.Email, Enabled: member.Enable,
		})
	}
	return result
}

func virtualInboundClientRows(members []virtualInboundMember) []map[string]any {
	clients := make([]map[string]any, 0, len(members))
	for _, member := range members {
		if member.Email == "" {
			continue
		}
		row := map[string]any{"email": member.Email, "enable": member.Enable}
		if member.Comment != "" {
			row["comment"] = member.Comment
		}
		clients = append(clients, row)
	}
	return clients
}

func virtualInboundClientsJSON(members []virtualInboundMember) string {
	data, _ := json.Marshal(map[string]any{"clients": virtualInboundClientRows(members)})
	return string(data)
}

// attachVirtualInboundClientSettings projects linked clients into the slim list's display settings.
func attachVirtualInboundClientSettings(db *gorm.DB, inbounds []*model.Inbound) error {
	ids := virtualInboundIDs(inbounds)
	if len(ids) == 0 {
		return nil
	}
	members, err := loadVirtualInboundMembers(db, ids)
	if err != nil {
		return err
	}
	byInbound := make(map[int][]virtualInboundMember, len(ids))
	for _, member := range members {
		byInbound[member.InboundId] = append(byInbound[member.InboundId], member)
	}
	for _, inbound := range inbounds {
		if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(inbound.Settings), &payload); err != nil {
			payload = map[string]any{}
		}
		payload["clients"] = virtualInboundClientRows(byInbound[inbound.Id])
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		inbound.Settings = string(data)
	}
	return nil
}
