package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// GetInboundSummaries returns one compact row per owned inbound.
func (s *InboundService) GetInboundSummaries(ctx context.Context, userID int) ([]inboundsummary.Row, error) {
	db := database.GetDB()
	settings, err := readInboundSummarySettings(db.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	inbounds, err := loadSlimInboundRows(ctx, db, userID, inboundListOrderSQL(settings.order, ""))
	if err != nil {
		return nil, err
	}
	rows := make([]inboundsummary.Row, 0, len(inbounds))
	if len(inbounds) == 0 {
		return rows, nil
	}
	db = db.WithContext(ctx)
	tracked := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		if ib.Enable && inboundSummaryTracksClients(ib.Protocol) {
			tracked = append(tracked, ib.Id)
		}
	}
	now := db.NowFunc()
	trafficByInbound, err := indexInboundDisplayTraffic(db, tracked, globalTrafficFreshSince(now))
	if err != nil {
		return nil, err
	}
	virtualMembers := map[int][]inboundsummary.Membership{}
	if ids := virtualInboundIDs(inbounds); len(ids) > 0 {
		members, err := loadVirtualInboundMembers(db, ids)
		if err != nil {
			return nil, err
		}
		virtualMembers = virtualInboundMemberships(members)
	}
	s.annotateFallbackParents(db, inbounds)

	onlineByGUID, activeByGUID := inboundSummaryPresence(settings.guid)
	onlineSets := make(map[string]map[string]struct{}, len(onlineByGUID))
	virtualOnlineEmails, virtualOnlineTags, virtualOnlineErr := virtualtunnel.OpenVPNOnline()
	if virtualOnlineErr != nil {
		logger.Warning("OpenVPN online attribution:", virtualOnlineErr)
	}
	virtualOnlineSet := make(map[string]struct{}, len(virtualOnlineEmails))
	for _, email := range virtualOnlineEmails {
		virtualOnlineSet[email] = struct{}{}
	}
	for _, ib := range inbounds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row := inboundSummaryMetadata(ib)
		row.ObservedAt = now.UnixMilli()
		effectiveGUID := row.OriginNodeGUID
		if effectiveGUID == "" {
			if ib.NodeID != nil {
				effectiveGUID = synthNodeGuid(*ib.NodeID)
			} else {
				effectiveGUID = settings.guid
				row.OriginNodeGUID = effectiveGUID
			}
		}
		if inboundSummaryTracksClients(ib.Protocol) {
			if virtualtunnel.IsVirtualInboundProtocol(ib.Protocol) {
				var online map[string]struct{}
				attribution := "unsupported"
				if ib.Protocol == model.OpenVPN {
					attribution = "inbound"
					online = map[string]struct{}{}
					if slices.Contains(virtualOnlineTags, ib.Tag) {
						online = virtualOnlineSet
					}
				}
				counts, onlineCount, next := inboundsummary.ObserveIndexed(ib.Enable, virtualMembers[ib.Id], trafficByInbound[ib.Id], online, now.UnixMilli(), settings.expireDiff, settings.trafficDiff)
				row.Counts, row.NextRefreshAt, row.OnlineAttribution = counts, next, attribution
				if attribution == "inbound" {
					row.Online = new(onlineCount)
				}
				rows = append(rows, row)
				continue
			}
			active, observed := activeByGUID[effectiveGUID]
			emails, hasEmails := onlineByGUID[effectiveGUID]
			includeOnline, attribution := inboundSummaryOnline(ib, observed, active, hasEmails)
			var online map[string]struct{}
			if includeOnline && (active == nil || slices.Contains(active, ib.Tag)) {
				online = onlineSets[effectiveGUID]
				if online == nil {
					online = make(map[string]struct{}, len(emails))
					for _, email := range emails {
						online[email] = struct{}{}
					}
					onlineSets[effectiveGUID] = online
				}
			}
			counts, onlineCount, next := inboundsummary.ObserveIndexed(ib.Enable, inboundSummaryMemberships(ib.Settings), trafficByInbound[ib.Id], online, now.UnixMilli(), settings.expireDiff, settings.trafficDiff)
			row.Counts, row.OnlineAttribution, row.NextRefreshAt = counts, attribution, next
			if includeOnline {
				row.Online = new(onlineCount)
			}
		}
		rows = append(rows, row)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return rows, nil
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
		model.MTProto, model.AmneziaWG, model.TUIC, model.MASQUE,
		model.OpenVPN, model.L2TP, model.PPTP, model.IKEv2, model.AnyConnect:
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
