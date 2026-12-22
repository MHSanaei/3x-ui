package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// GetInboundSummaries returns one compact row per owned inbound.
func (s *InboundService) GetInboundSummaries(ctx context.Context, userID int) ([]inboundsummary.Row, error) {
	var rows []inboundsummary.Row
	err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(db *gorm.DB) error {
		var err error
		rows, err = s.readInboundSummaries(db, userID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s *InboundService) readInboundSummaries(db *gorm.DB, userID int) ([]inboundsummary.Row, error) {
	settings, err := readInboundSummarySettings(db)
	if err != nil {
		return nil, err
	}
	var inbounds []*model.Inbound
	if err := db.Omit("Settings").Where("user_id = ?", userID).
		Order(inboundListOrderSQL(settings.order, "")).Find(&inbounds).Error; err != nil {
		return nil, err
	}
	rows := make([]inboundsummary.Row, 0, len(inbounds))
	if len(inbounds) == 0 {
		return rows, nil
	}
	if err := s.annotateFallbackParents(db, inbounds); err != nil {
		return nil, err
	}
	now := db.NowFunc()
	onlineByGUID, activeByGUID := inboundSummaryPresence(settings.guid)
	onlineGroups := make(map[string]int)
	presence := make(map[int]int)
	online := make([][]string, 0)
	var groupGUIDs []string
	ids := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		row := inboundSummaryMetadata(ib)
		row.ObservedAt = now.UnixMilli()
		guid := row.OriginNodeGUID
		if guid == "" {
			if ib.NodeID != nil {
				guid = synthNodeGuid(*ib.NodeID)
			} else {
				guid = settings.guid
				row.OriginNodeGUID = guid
			}
		}
		tracked := inboundSummaryTracksClients(ib.Protocol)
		if tracked || ib.Protocol == model.Tunnel || ib.Protocol == model.Mixed {
			ids = append(ids, ib.Id)
		}
		if tracked {
			active, observed := activeByGUID[guid]
			emails, hasEmails := onlineByGUID[guid]
			includeOnline, attribution := inboundSummaryOnline(ib, observed, active, hasEmails)
			row.OnlineAttribution = attribution
			if includeOnline {
				row.Online = new(int)
				if ib.Enable && len(emails) > 0 && (active == nil || slices.Contains(active, ib.Tag)) {
					group, ok := onlineGroups[guid]
					if !ok {
						group = len(online)
						onlineGroups[guid] = group
						groupGUIDs = append(groupGUIDs, guid)
						uniq := make([]string, 0, len(emails))
						for _, email := range emails {
							if !strings.ContainsRune(email, 0) {
								uniq = append(uniq, email)
							}
						}
						slices.Sort(uniq)
						online = append(online, slices.Compact(uniq))
					}
					presence[ib.Id] = group
				}
			}
		}
		rows = append(rows, row)
	}

	started := time.Now()
	aggregates, err := readInboundSummaryAggregates(db, userID, ids, presence, online, now, settings)
	if err != nil {
		return nil, err
	}
	normalizedTime := time.Since(started)
	started = time.Now()
	var fallbackCount int
	fallbacks := make(map[string]int)
	for i, ib := range inbounds {
		if err := db.Statement.Context.Err(); err != nil {
			return nil, err
		}
		agg, ok := aggregates[ib.Id]
		if !ok {
			continue
		}
		row := &rows[i]
		if agg.Fallback != "" {
			fallbackCount++
			fallbacks[agg.Fallback]++
			var emails []string
			if group, seen := presence[ib.Id]; seen {
				emails = onlineByGUID[groupGUIDs[group]]
			}
			if err := fillLegacySummary(db, ib, row, emails, now, settings); err != nil {
				return nil, err
			}
			continue
		}
		switch ib.Protocol {
		case model.Shadowsocks:
			row.Network = agg.Network
		case model.Tunnel:
			row.Network = agg.AllowedNetwork
		case model.Mixed:
			row.UDPSupported = agg.UDP
		}
		if inboundSummaryTracksClients(ib.Protocol) {
			row.Counts, row.NextRefreshAt = agg.Counts, agg.NextRefreshAt
			if row.Online != nil {
				*row.Online = agg.Online
			}
		}
	}
	logger.Debugf("inbound summary aggregation_ms=%d fallback_ms=%d fallback_count=%d fallbacks_by_reason=%v", normalizedTime.Milliseconds(), time.Since(started).Milliseconds(), fallbackCount, fallbacks)
	return rows, db.Statement.Context.Err()
}

// Scope compatibility materialization to one inbound and one read view.
func fillLegacySummary(db *gorm.DB, ib *model.Inbound, row *inboundsummary.Row, emails []string, now time.Time, settings inboundSummarySettings) error {
	var projection struct{ Settings string }
	if err := db.Model(&model.Inbound{}).Select("settings").Where("id = ? AND user_id = ?", ib.Id, ib.UserId).Take(&projection).Error; err != nil {
		return err
	}
	copyInbound := *ib
	copyInbound.Settings = slimSettingsClients(projection.Settings)
	hints := inboundSummaryMetadata(&copyInbound)
	row.Network, row.Security, row.UDPSupported = hints.Network, hints.Security, hints.UDPSupported
	if !inboundSummaryTracksClients(ib.Protocol) {
		return nil
	}
	var byInbound map[int]map[string]inboundsummary.Traffic
	if ib.Enable {
		var err error
		byInbound, err = indexInboundDisplayTraffic(db, []int{ib.Id}, globalTrafficFreshSince(now))
		if err != nil {
			return err
		}
	}
	set := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		set[email] = struct{}{}
	}
	counts, online, next := inboundsummary.ObserveIndexed(ib.Enable, inboundSummaryMemberships(copyInbound.Settings), byInbound[ib.Id], set, now.UnixMilli(), settings.expireDiff, settings.trafficDiff)
	row.Counts, row.NextRefreshAt = counts, next
	if row.Online != nil {
		*row.Online = online
	}
	return nil
}

type inboundSummarySettings struct {
	order, guid             string
	expireDiff, trafficDiff int64
}

func readInboundSummarySettings(db *gorm.DB) (inboundSummarySettings, error) {
	keys := []string{"inboundListOrder", "panelGuid", "expireDiff", "trafficDiff"}
	var rows []model.Setting
	if err := db.Select("key", "value").Where("key IN ?", keys).Find(&rows).Error; err != nil {
		return inboundSummarySettings{}, err
	}
	values := make(map[string]string, len(keys))
	for _, key := range keys {
		values[key] = defaultValueMap[key]
	}
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	expire, expiryErr := strconv.ParseInt(effectiveSettingValue("expireDiff", values["expireDiff"]), 10, 64)
	traffic, trafficErr := strconv.ParseInt(effectiveSettingValue("trafficDiff", values["trafficDiff"]), 10, 64)
	if err := errors.Join(expiryErr, trafficErr); err != nil {
		return inboundSummarySettings{}, fmt.Errorf("inbound summary thresholds: %w", err)
	}
	return inboundSummarySettings{
		order: values["inboundListOrder"], guid: values["panelGuid"],
		expireDiff: expire * (24 * time.Hour).Milliseconds(), trafficDiff: traffic << 30,
	}, nil
}

func inboundSummaryPresence(guid string) (map[string][]string, map[string][]string) {
	process := currentXrayProcess()
	if process == nil {
		return nil, nil
	}
	online, active := process.GetMergedNodeTrees(), process.GetMergedActiveInboundTrees()
	localEmails, localTags := process.LocalOnlineSnapshot(time.Now().UnixMilli(), onlineGracePeriodMs)
	if guid != "" && localEmails != nil {
		online[guid] = mergeEmails(online[guid], localEmails)
	}
	if guid != "" && localTags != nil {
		active[guid] = mergeEmails(active[guid], localTags)
	}
	return online, active
}

func inboundSummaryTracksClients(protocol model.Protocol) bool {
	switch protocol {
	case model.VMESS, model.VLESS, model.Trojan, model.Shadowsocks, model.Hysteria, model.WireGuard,
		model.MTProto, model.AmneziaWG, model.TUIC, model.MASQUE:
		return true
	default:
		return false
	}
}

func inboundSummaryMemberships(settings string) []inboundsummary.Membership {
	rawSettings := []byte(settings)
	var typed struct {
		Clients []inboundsummary.Membership `json:"clients"`
	}
	// A zero entry can be null or a real object that still contributes to the total.
	if err := json.Unmarshal(rawSettings, &typed); err == nil && !slices.Contains(typed.Clients, inboundsummary.Membership{}) {
		return typed.Clients
	}
	// Decode ambiguous entries individually and preserve legacy enable values.
	var projection struct {
		Clients []json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(rawSettings, &projection); err != nil {
		return nil
	}
	members := make([]inboundsummary.Membership, 0, len(projection.Clients))
	for _, raw := range projection.Clients {
		if member, ok := decodeSummaryMembership(raw); ok {
			members = append(members, member)
		}
	}
	return members
}

func decodeSummaryMembership(raw json.RawMessage) (inboundsummary.Membership, bool) {
	// Slim settings discard non-object members; a malformed email still counts in the total.
	if len(raw) == 0 || raw[0] != '{' {
		return inboundsummary.Membership{}, false
	}
	var fields struct {
		Email   string `json:"email"`
		Enabled any    `json:"enable"`
	}
	_ = json.Unmarshal(raw, &fields)
	enabled := true
	switch value := fields.Enabled.(type) {
	case nil:
		enabled = false
	case bool:
		enabled = value
	case float64:
		enabled = value != 0
	case string:
		enabled = value != ""
	}
	return inboundsummary.Membership{Email: fields.Email, Enabled: enabled}, true
}

func inboundSummaryOnline(ib *model.Inbound, observed bool, tags []string, hasEmails bool) (bool, string) {
	switch {
	case !ib.Enable:
		return true, "inbound"
	case !observed:
		return false, "unavailable"
	case tags == nil && !hasEmails:
		return false, "unsupported"
	case tags == nil:
		return true, "node"
	case !hasEmails || ib.Tag == "":
		return false, "unavailable"
	case !slices.Contains(tags, ib.Tag) && slices.Contains(tags, xray.PartialInboundActivityTag):
		return false, "unavailable"
	default:
		return true, "inbound"
	}
}

func inboundSummaryMetadata(ib *model.Inbound) inboundsummary.Row {
	row := inboundsummary.Row{
		ID: ib.Id, Remark: ib.Remark, Enable: ib.Enable, Port: ib.Port, Protocol: string(ib.Protocol),
		Tag: ib.Tag, Listen: ib.Listen, SubSortIndex: ib.SubSortIndex,
		TrafficReset: ib.TrafficReset, TrafficResetDay: ib.TrafficResetDay, LastResetTime: ib.LastTrafficResetTime,
		ExcludeFromSub: ib.ExcludeFromSub, ShareAddrStrategy: ib.ShareAddrStrategy, ShareAddr: ib.ShareAddr,
		NodeID: ib.NodeID, OriginNodeGUID: ib.OriginNodeGuid, Up: ib.Up, Down: ib.Down, Total: ib.Total,
		ExpiryTime: ib.ExpiryTime, OnlineAttribution: "unsupported",
	}
	if parent := ib.FallbackParent; parent != nil {
		row.FallbackParent = &inboundsummary.InboundSummaryFallback{MasterID: parent.MasterId, Path: parent.Path}
	}
	var stream struct {
		Network  string `json:"network"`
		Security string `json:"security"`
	}
	_ = json.Unmarshal([]byte(ib.StreamSettings), &stream)
	row.Network, row.Security = stream.Network, stream.Security
	switch ib.Protocol {
	case model.Shadowsocks, model.Tunnel, model.Mixed:
		var settings struct {
			Network        string `json:"network"`
			AllowedNetwork string `json:"allowedNetwork"`
			UDP            bool   `json:"udp"`
		}
		_ = json.Unmarshal([]byte(ib.Settings), &settings)
		switch ib.Protocol {
		case model.Shadowsocks:
			row.Network = settings.Network
		case model.Tunnel:
			row.Network = settings.AllowedNetwork
		case model.Mixed:
			row.UDPSupported = settings.UDP
		}
	}
	return row
}
