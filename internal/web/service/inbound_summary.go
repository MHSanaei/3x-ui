package service

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/inboundsummary"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// GetInboundSummaries returns one compact row per owned inbound.
func (s *InboundService) GetInboundSummaries(ctx context.Context, userID int) ([]inboundsummary.Row, error) {
	db := database.GetDB()
	inbounds, err := loadSlimInboundRows(ctx, db, userID, inboundListOrderSQL(s.listOrder(), ""))
	if err != nil {
		return nil, err
	}
	rows := make([]inboundsummary.Row, 0, len(inbounds))
	if len(inbounds) == 0 {
		return rows, nil
	}
	db = db.WithContext(ctx)
	tracked := make([]*model.Inbound, 0, len(inbounds))
	for _, ib := range inbounds {
		if inboundSummaryTracksClients(ib.Protocol) {
			tracked = append(tracked, ib)
		}
	}
	columns := []string{"inbound_id", "email", "up", "down", "total", "expiry_time"}
	if err = attachClientStats(db, tracked, columns...); err != nil {
		return nil, err
	}
	if _, err = s.loadBackfilledClientStats(db, tracked, columns...); err != nil {
		return nil, err
	}
	s.overlayInboundsClientStats(db, tracked)
	s.annotateFallbackParents(db, inbounds)
	s.annotateLocalOriginGuid(inbounds)

	settings := &SettingService{}
	expireDays, err := settings.GetExpireDiff()
	if err != nil {
		return nil, err
	}
	trafficGiB, err := settings.GetTrafficDiff()
	if err != nil {
		return nil, err
	}
	now := db.NowFunc().UnixMilli()
	expireDiff := int64(expireDays) * (24 * time.Hour).Milliseconds()
	trafficDiff := int64(trafficGiB) << 30
	onlineByGUID, activeByGUID := s.GetOnlineClientsByGuid(), s.GetActiveInboundsByGuid()
	onlineSets := make(map[string]map[string]struct{}, len(onlineByGUID))
	for _, ib := range inbounds {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		row := inboundSummaryMetadata(ib)
		if inboundSummaryTracksClients(ib.Protocol) {
			active, observed := activeByGUID[ib.OriginNodeGuid]
			emails, hasEmails := onlineByGUID[ib.OriginNodeGuid]
			includeOnline, attribution := inboundSummaryOnline(ib, observed, active, hasEmails)
			var online map[string]struct{}
			if includeOnline && (active == nil || slices.Contains(active, ib.Tag)) {
				online = onlineSets[ib.OriginNodeGuid]
				if online == nil {
					online = make(map[string]struct{}, len(emails))
					for _, email := range emails {
						online[email] = struct{}{}
					}
					onlineSets[ib.OriginNodeGuid] = online
				}
			}
			traffic := make([]inboundsummary.Traffic, len(ib.ClientStats))
			for i, stats := range ib.ClientStats {
				traffic[i] = inboundsummary.Traffic{
					Email: stats.Email, Up: stats.Up, Down: stats.Down,
					Total: stats.Total, ExpiryTime: stats.ExpiryTime,
				}
			}
			counts, onlineCount := inboundsummary.RollupOnline(ib.Enable, inboundSummaryMemberships(ib.Settings), traffic, online, now, expireDiff, trafficDiff)
			row.Counts, row.OnlineAttribution = counts, attribution
			if includeOnline {
				row.Online = new(onlineCount)
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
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
	if err := json.Unmarshal(rawSettings, &typed); err == nil {
		return typed.Clients
	}
	// Older settings can carry non-boolean enable values.
	var projection struct {
		Clients []json.RawMessage `json:"clients"`
	}
	if err := json.Unmarshal(rawSettings, &projection); err != nil {
		return nil
	}
	members := make([]inboundsummary.Membership, 0, len(projection.Clients))
	for _, raw := range projection.Clients {
		var fields struct {
			Email   string          `json:"email"`
			Enabled json.RawMessage `json:"enable"`
		}
		// Slim settings discard non-object members; a malformed email still counts in the total.
		if len(raw) == 0 || raw[0] != '{' {
			continue
		}
		_ = json.Unmarshal(raw, &fields)
		switch string(fields.Enabled) {
		case "", "false", "null", "0", `""`:
			members = append(members, inboundsummary.Membership{Email: fields.Email})
		default:
			members = append(members, inboundsummary.Membership{Email: fields.Email, Enabled: true})
		}
	}
	return members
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
