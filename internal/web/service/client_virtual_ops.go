package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
)

// virtualOnlyLinks returns the client's virtual inbound ids only when every link is virtual.
func (s *ClientService) virtualOnlyLinks(email string) (*model.ClientRecord, []int, bool, error) {
	rec, err := s.GetRecordByEmail(nil, email)
	if err != nil {
		return nil, nil, false, err
	}
	rows := []struct {
		InboundId int
		Protocol  model.Protocol
	}{}
	err = database.GetDB().Table("client_inbounds").
		Select("client_inbounds.inbound_id AS inbound_id, inbounds.protocol AS protocol").
		Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
		Where("client_inbounds.client_id = ?", rec.Id).Scan(&rows).Error
	if err != nil {
		return nil, nil, false, err
	}
	if len(rows) == 0 {
		return rec, nil, false, nil
	}
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		if !virtualtunnel.IsVirtualInboundProtocol(row.Protocol) {
			return rec, nil, false, nil
		}
		ids = append(ids, row.InboundId)
	}
	return rec, ids, true, nil
}

// UpdateVirtualClientJSON edits a client linked only to virtual tunnel inbounds.
func (s *ClientService) UpdateVirtualClientJSON(email string, body []byte) (bool, bool, error) {
	rec, ids, onlyVirtual, err := s.virtualOnlyLinks(email)
	if err != nil || !onlyVirtual {
		return false, false, err
	}
	var req clientPayloadWithHwid
	if err := json.Unmarshal(body, &req); err != nil {
		return true, false, err
	}
	keys := clientPayloadKeys(body)
	updated := req.Client
	limitHwid := req.LimitHwid
	fillAbsentClientFields(rec, &updated, &limitHwid, keys)
	updated.Email = strings.TrimSpace(updated.Email)
	if updated.Email != rec.Email {
		var existing int64
		if err := database.GetDB().Model(&model.ClientRecord{}).Where("LOWER(email) = LOWER(?) AND id <> ?", updated.Email, rec.Id).Count(&existing).Error; err != nil {
			return true, false, err
		}
		if existing > 0 {
			return true, false, common.NewError("another client already uses this email")
		}
	}
	if updated.SubID != "" && updated.SubID != rec.SubID {
		var subTaken int64
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("sub_id = ? AND id <> ?", updated.SubID, rec.Id).
			Count(&subTaken).Error; err != nil {
			return true, false, err
		}
		if subTaken > 0 {
			return true, false, common.NewError("subId already in use:", updated.SubID)
		}
	}
	if err := validateClientsNames([]model.Client{updated}); err != nil {
		return true, false, err
	}
	if err := validateClientRenewal(updated); err != nil {
		return true, false, err
	}
	if err := validateClientResetMax(updated.ResetMax); err != nil {
		return true, false, err
	}
	if err := validateClientTrafficReset(updated.TrafficReset, updated.TrafficResetDay); err != nil {
		return true, false, err
	}
	normalizeClientTrafficReset(&updated)
	for _, id := range ids {
		var inbound model.Inbound
		if err := database.GetDB().Select("id", "protocol").First(&inbound, id).Error; err != nil {
			return true, false, err
		}
		if err := validateClientRequiredCredentials(inbound.Protocol, updated); err != nil {
			return true, false, err
		}
	}
	now := time.Now().UnixMilli()
	record := updated.ToRecord()
	updates := map[string]any{
		"email": record.Email, "sub_id": record.SubID, "uuid": record.UUID, "password": record.Password, "auth": record.Auth,
		"flow": record.Flow, "security": record.Security, "limit_ip": record.LimitIP, "limit_hwid": limitHwid,
		"total_gb": record.TotalGB, "expiry_time": record.ExpiryTime, "enable": record.Enable,
		"tg_id": record.TgID, "group_name": record.Group, "comment": record.Comment,
		"reset": record.Reset, "reset_day": record.ResetDay, "reset_weekday": record.ResetWeekday,
		"reset_max": record.ResetMax, "traffic_reset": record.TrafficReset, "traffic_reset_day": record.TrafficResetDay,
		"client_host_rule_ids": model.EncodeClientHostRuleIds(updated.ClientHostRuleIds), "reverse": record.Reverse,
		"updated_at": now,
	}
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).Updates(updates).Error; err != nil {
			return err
		}
		if updated.Email != rec.Email {
			if err := renameClientHistoryTx(tx, rec.Email, updated.Email, clientChangeSourcePanel, true); err != nil {
				return err
			}
		}
		return (&InboundService{}).UpdateClientStat(tx, updated.Email, &updated)
	}); err != nil {
		return true, false, err
	}
	return true, false, s.RefreshVirtualInbounds(ids)
}

func (s *ClientService) DeleteVirtualClientContext(ctx context.Context, email string, keepTraffic bool) (bool, error) {
	if email == "" {
		return false, nil
	}
	rec, ids, onlyVirtual, err := s.virtualOnlyLinks(email)
	if err != nil || !onlyVirtual {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := tx.Where("client_id = ?", rec.Id).Delete(&model.ClientInbound{}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&model.ClientRecord{}, rec.Id).Error; err != nil {
			return err
		}
		return nil
	}); err != nil {
		return true, err
	}
	if !keepTraffic {
		_ = database.GetDB().Exec("DELETE FROM client_traffics WHERE email = ?", email).Error
	}
	return true, s.RefreshVirtualInbounds(ids)
}

// AttachVirtualClient adds virtual inbounds to a client that only has virtual links.
func (s *ClientService) AttachVirtualClient(email string, inboundIDs []int) (bool, error) {
	rec, _, onlyVirtual, err := s.virtualOnlyLinks(email)
	if err != nil || !onlyVirtual {
		return false, err
	}
	if len(inboundIDs) == 0 {
		return true, nil
	}
	deltas := make([]inboundClientDelta, 0, len(inboundIDs))
	for _, id := range uniqueInts(inboundIDs) {
		var inbound model.Inbound
		if err := database.GetDB().Select("id", "protocol").First(&inbound, id).Error; err != nil {
			return true, err
		}
		if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			return false, nil
		}
		// setProtocol is not a column; meta carries the protocol to syncInboundDeltas.
		deltas = append(deltas, inboundClientDelta{inboundId: id, protocol: inbound.Protocol, hasMeta: true, changed: []model.Client{*rec.ToClient()}})
	}
	if err := runSerializedTx(func(tx *gorm.DB) error { return s.syncInboundDeltas(tx, deltas, false, nil) }); err != nil {
		return true, err
	}
	ids := append([]int(nil), inboundIDs...)
	return true, s.RefreshVirtualInbounds(ids)
}

// DetachVirtualClient removes virtual inbounds from a client that only has virtual links.
func (s *ClientService) DetachVirtualClient(email string, inboundIDs []int) (bool, error) {
	rec, currentIDs, onlyVirtual, err := s.virtualOnlyLinks(email)
	if err != nil || !onlyVirtual {
		return false, err
	}
	deltas := make([]inboundClientDelta, 0, len(inboundIDs))
	for _, id := range uniqueInts(inboundIDs) {
		if !slices.Contains(currentIDs, id) {
			continue
		}
		var inbound model.Inbound
		if err := database.GetDB().Select("id", "protocol").First(&inbound, id).Error; err != nil {
			return true, err
		}
		if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			return false, nil
		}
		deltas = append(deltas, inboundClientDelta{inboundId: id, protocol: inbound.Protocol, hasMeta: true, detachEmails: []string{rec.Email}})
	}
	if len(deltas) == 0 {
		return true, nil
	}
	if err := runSerializedTx(func(tx *gorm.DB) error { return s.syncInboundDeltas(tx, deltas, false, nil) }); err != nil {
		return true, err
	}
	return true, s.RefreshVirtualInbounds(inboundIDs)
}
