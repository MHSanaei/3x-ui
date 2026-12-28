package service

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

const (
	resetZoneSetting  = "trafficResetZone"
	resetsRunSetting  = "trafficResetsRunAt"
	resetsOwedSetting = "trafficResetsOwed"
	zoneOffsetLayout  = "-07:00"
	systemZoneFile    = "/etc/localtime"
)

// ResetZoneName names loc so that another server can run a reset schedule by it: as an IANA zone, or by its
// offset at now where the system does not tell its zone.
func ResetZoneName(loc *time.Location, now time.Time) string {
	return resetZoneName(loc, now, systemZoneFile)
}

func resetZoneName(loc *time.Location, now time.Time, zoneFile string) string {
	name := loc.String()
	if name == "Local" {
		if target, err := filepath.EvalSymlinks(zoneFile); err == nil {
			name = filepath.ToSlash(target)
		}
	}
	if _, inZoneinfo, found := strings.Cut(name, "/zoneinfo"); found {
		_, name, _ = strings.Cut(inZoneinfo, "/")
		name = strings.TrimPrefix(name, "posix/")
	}
	if name != "Local" && name != "" {
		if _, err := time.LoadLocation(name); err == nil {
			return name
		}
	}
	return now.In(loc).Format(zoneOffsetLayout)
}

// ResetZoneLocation reads a name made by ResetZoneName, on this server or on another.
func ResetZoneLocation(name string) (*time.Location, error) {
	if strings.HasPrefix(name, "+") || strings.HasPrefix(name, "-") {
		at, err := time.Parse(zoneOffsetLayout, name)
		if err != nil {
			return nil, err
		}
		_, offset := at.Zone()
		return time.FixedZone(name, offset), nil
	}
	return time.LoadLocation(name)
}

func ownResetZone() (string, error) {
	loc, err := (&SettingService{}).GetTimeLocation()
	if err != nil {
		return "", err
	}
	return ResetZoneName(loc, time.Now()), nil
}

// setOwnResetZone has an inbound created on this panel follow its clock, wherever it runs.
func setOwnResetZone(inbound *model.Inbound) (err error) {
	inbound.TrafficResetZone = ""
	if inbound.NodeID != nil {
		inbound.TrafficResetZone, err = ownResetZone()
	}
	return err
}

// GetResetZones lists the time zones that reset schedules run by here; empty is this panel's own.
func (s *InboundService) GetResetZones() ([]string, error) {
	zones := []string{""}
	var others []string
	err := database.GetDB().Model(&model.Inbound{}).Where("traffic_reset_zone <> ''").Distinct().Pluck("traffic_reset_zone", &others).Error
	return append(zones, others...), err
}

// OwedTrafficResets are the scheduled resets that failed when their period began.
type OwedTrafficResets struct {
	// Inbounds owe the reset of their own counters, InboundClients that of their clients'.
	Inbounds       []int `json:"inbounds,omitempty"`
	InboundClients []int `json:"inboundClients,omitempty"`
	// Clients with a period of their own.
	Clients []string `json:"clients,omitempty"`
}

// LastTrafficResets is when the reset schedules were last looked at, zero if they never were, and what is
// still owed from then.
func LastTrafficResets() (at time.Time, owed OwedTrafficResets, err error) {
	var stored []model.Setting
	if err := database.GetDB().Where("key IN ?", []string{resetsRunSetting, resetsOwedSetting}).Find(&stored).Error; err != nil {
		return at, owed, err
	}
	for _, setting := range stored {
		switch {
		case setting.Value == "":
		case setting.Key == resetsOwedSetting:
			err = json.Unmarshal([]byte(setting.Value), &owed)
		default:
			var ms int64
			ms, err = strconv.ParseInt(setting.Value, 10, 64)
			at = time.UnixMilli(ms)
		}
		if err != nil {
			return time.Time{}, OwedTrafficResets{}, fmt.Errorf("%s: %w", setting.Key, err)
		}
	}
	return at, owed, nil
}

func SaveTrafficResets(at time.Time, owed OwedTrafficResets) error {
	raw, err := json.Marshal(owed)
	if err != nil {
		return err
	}
	return runSerializedTx(func(tx *gorm.DB) error {
		if err := saveSettingOn(tx, resetsOwedSetting, string(raw)); err != nil {
			return err
		}
		return saveSettingOn(tx, resetsRunSetting, strconv.FormatInt(at.UnixMilli(), 10))
	})
}

// AlignResetZones has the inbounds this panel manages on its nodes reset by this panel's clock, and again
// after its time zone changed. One that follows another panel's keeps doing so.
func (s *InboundService) AlignResetZones() error {
	own, err := ownResetZone()
	if err != nil {
		return err
	}
	var stored model.Setting
	if err := database.GetDB().Where("key = ?", resetZoneSetting).Limit(1).Find(&stored).Error; err != nil {
		return err
	}
	behind, _, err := inboundsBehindResetZone(database.GetDB(), stored.Value, own)
	if err != nil || len(behind) == 0 && stored.Value == own {
		return err
	}
	return runSerializedTx(func(tx *gorm.DB) error {
		behind, nodeIDs, err := inboundsBehindResetZone(tx, stored.Value, own)
		if err != nil {
			return err
		}
		for _, batch := range chunkInts(behind, sqlInChunk) {
			if err := tx.Model(&model.Inbound{}).Where("id IN ?", batch).Update("traffic_reset_zone", own).Error; err != nil {
				return err
			}
		}
		for _, id := range nodeIDs {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, id); err != nil {
				return err
			}
		}
		return saveSettingOn(tx, resetZoneSetting, own)
	})
}

// inboundsBehindResetZone lists the inbounds of this panel's nodes that do not follow its clock yet, and the
// nodes. One that runs further down follows the panel in between, which may have been in the same zone.
func inboundsBehindResetZone(db *gorm.DB, last, own string) (ids, nodeIDs []int, err error) {
	var rows []model.Inbound
	if err := db.Select("id", "node_id", "origin_node_guid").
		Where("node_id IS NOT NULL AND traffic_reset_zone IN ? AND traffic_reset_zone <> ?", []string{"", last}, own).
		Order("node_id, id").Find(&rows).Error; err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	var nodes []model.Node
	if err := db.Select("id", "guid").Find(&nodes).Error; err != nil {
		return nil, nil, err
	}
	hosts := make(map[int]*model.Node, len(nodes))
	for i := range nodes {
		hosts[nodes[i].Id] = &nodes[i]
	}
	for _, row := range rows {
		if node := hosts[*row.NodeID]; node == nil || node.ServerBelow(row.OriginNodeGuid) != "" {
			continue
		}
		ids = append(ids, row.Id)
		if len(nodeIDs) == 0 || nodeIDs[len(nodeIDs)-1] != *row.NodeID {
			nodeIDs = append(nodeIDs, *row.NodeID)
		}
	}
	return ids, nodeIDs, nil
}
