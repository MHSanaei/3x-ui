package service

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"

	"gorm.io/gorm"
)

type GroupSummary struct {
	Id           int      `json:"id"`
	Name         string   `json:"name"`
	ClientCount  int      `json:"clientCount"`
	HostGroupIds []string `json:"hostGroupIds"`
	TrafficUsed  int64    `json:"trafficUsed"`
	Up           int64    `json:"up"`
	Down         int64    `json:"down"`
}

func (s *ClientService) ListGroups() ([]GroupSummary, error) {
	db := database.GetDB()
	// email is unique in both clients and client_traffics, so the LEFT JOIN
	// never double-counts a client's traffic.
	derived, err := sumGroupTraffic(db, "c.group_name <> ''")
	if err != nil {
		return nil, err
	}
	var stored []model.ClientGroup
	if err := db.Find(&stored).Error; err != nil {
		return nil, err
	}
	var bindings []model.HostGroupClientGroup
	if err := db.Order("host_group_id ASC").Find(&bindings).Error; err != nil {
		return nil, err
	}
	hostGroups := make(map[int][]string, len(bindings))
	for _, binding := range bindings {
		hostGroups[binding.ClientGroupId] = append(hostGroups[binding.ClientGroupId], binding.HostGroupId)
	}
	type groupAgg struct {
		count int
		up    int64
		down  int64
	}
	baseUp := make(map[string]int64, len(stored))
	baseDown := make(map[string]int64, len(stored))
	groupIDs := make(map[string]int, len(stored))
	merged := make(map[string]groupAgg, len(derived)+len(stored))
	for _, g := range stored {
		merged[g.Name] = groupAgg{}
		baseUp[g.Name] = g.ResetUp
		baseDown[g.Name] = g.ResetDown
		groupIDs[g.Name] = g.Id
	}
	for name, g := range derived {
		merged[name] = groupAgg{count: g.clients, up: g.up, down: g.down}
	}
	out := make([]GroupSummary, 0, len(merged))
	for name, agg := range merged {
		up := max(clampedTrafficAdd(agg.up, -baseUp[name]), 0)
		down := max(clampedTrafficAdd(agg.down, -baseDown[name]), 0)
		hostGroupIDs := hostGroups[groupIDs[name]]
		if hostGroupIDs == nil {
			hostGroupIDs = []string{}
		}
		out = append(out, GroupSummary{Id: groupIDs[name], Name: name, ClientCount: agg.count, HostGroupIds: hostGroupIDs, TrafficUsed: clampedTrafficAdd(up, down), Up: up, Down: down})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// adjustGroupBaselinesForRemovedTraffic shifts group baselines down by the clients'
// current counters so ListGroups totals survive a traffic reset or client delete (#5675).
func adjustGroupBaselinesForRemovedTraffic(tx *gorm.DB, emails []string) error {
	return shiftGroupBaselines(tx, emails, -1)
}

func adjustAllGroupBaselinesForRemovedTraffic(tx *gorm.DB) error {
	totals, err := sumGroupTraffic(tx, "c.group_name <> '' AND c.email NOT IN (?)", tsubasaClientEmails(tx))
	if err != nil {
		return err
	}
	return applyGroupBaselineShift(tx, totals, -1)
}

// adjustGroupBaselinesForRestoredTraffic shifts group baselines up by counters an
// import restored, so usage from before the import never enters a group total.
func adjustGroupBaselinesForRestoredTraffic(tx *gorm.DB, emails []string) error {
	return shiftGroupBaselines(tx, emails, 1)
}

func shiftGroupBaselines(tx *gorm.DB, emails []string, sign int64) error {
	if len(emails) == 0 {
		return nil
	}
	totals := make(map[string]*groupCounters)
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		part, err := sumGroupTraffic(tx, "c.group_name <> '' AND c.email IN ?", batch)
		if err != nil {
			return err
		}
		for name, p := range part {
			if agg, ok := totals[name]; ok {
				agg.up = clampedTrafficAdd(agg.up, p.up)
				agg.down = clampedTrafficAdd(agg.down, p.down)
			} else {
				totals[name] = p
			}
		}
	}
	return applyGroupBaselineShift(tx, totals, sign)
}

func applyGroupBaselineShift(tx *gorm.DB, totals map[string]*groupCounters, sign int64) error {
	for name, d := range totals {
		if d.up == 0 && d.down == 0 {
			continue
		}
		var group model.ClientGroup
		err := tx.Where("name = ?", name).First(&group).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		group.Name = name
		group.ResetUp = clampedTrafficAdd(group.ResetUp, sign*d.up)
		group.ResetDown = clampedTrafficAdd(group.ResetDown, sign*d.down)
		if err := tx.Save(&group).Error; err != nil {
			return err
		}
	}
	return nil
}

func (s *ClientService) EmailsByGroup(name string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return []string{}, nil
	}
	db := database.GetDB()
	var emails []string
	if err := db.Model(&model.ClientRecord{}).
		Where("group_name = ?", name).
		Order("email ASC").
		Pluck("email", &emails).Error; err != nil {
		return nil, err
	}
	if emails == nil {
		emails = []string{}
	}
	return emails, nil
}

func (s *ClientService) ResetGroupTraffic(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return common.NewError("group name is required")
	}
	db := database.GetDB()
	totals, err := sumGroupTraffic(db, "c.group_name = ?", name)
	if err != nil {
		return err
	}
	agg := groupCounters{}
	if t := totals[name]; t != nil {
		agg = *t
	}
	var count int64
	if err := db.Model(&model.ClientGroup{}).Where("name = ?", name).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return db.Create(&model.ClientGroup{Name: name, ResetUp: agg.up, ResetDown: agg.down}).Error
	}
	return db.Model(&model.ClientGroup{}).Where("name = ?", name).
		Updates(map[string]any{"reset_up": agg.up, "reset_down": agg.down}).Error
}

func (s *ClientService) CreateGroup(name string, hostGroupIDs []string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return common.NewError("group name is required")
	}
	hostGroupIDs = normalizeHostGroupIDs(hostGroupIDs)
	db := database.GetDB()
	return db.Transaction(func(tx *gorm.DB) error {
		if err := validateHostGroupIDs(tx, hostGroupIDs); err != nil {
			return err
		}
		var count int64
		if err := tx.Model(&model.ClientGroup{}).Where("LOWER(name) = LOWER(?)", name).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return common.NewError("group already exists")
		}
		group := &model.ClientGroup{Name: name}
		if err := tx.Create(group).Error; err != nil {
			return err
		}
		return replaceGroupHostGroups(tx, group.Id, hostGroupIDs)
	})
}

func (s *ClientService) RenameGroup(oldName, newName string) (int, error) {
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if oldName == "" {
		return 0, common.NewError("old group name is required")
	}
	if newName == "" {
		return 0, common.NewError("new group name is required")
	}
	if oldName == newName {
		return 0, nil
	}
	return s.replaceGroupValue(oldName, newName, nil)
}

// UpdateGroup renames a group and replaces its host rules in one transaction.
// Keeping the name unchanged updates only the host rules.
func (s *ClientService) UpdateGroup(oldName, newName string, hostGroupIDs []string) (int, error) {
	oldName = strings.TrimSpace(oldName)
	newName = strings.TrimSpace(newName)
	if oldName == "" {
		return 0, common.NewError("old group name is required")
	}
	if newName == "" {
		return 0, common.NewError("new group name is required")
	}
	if oldName == newName {
		var count int64
		if err := database.GetDB().Model(&model.ClientRecord{}).
			Where("group_name = ?", oldName).Count(&count).Error; err != nil {
			return 0, err
		}
		if _, err := s.SetGroupHostGroups(oldName, hostGroupIDs); err != nil {
			return 0, err
		}
		return int(count), nil
	}
	return s.replaceGroupValue(oldName, newName, &hostGroupIDs)
}

func (s *ClientService) DeleteGroup(name string) (int, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, common.NewError("group name is required")
	}
	return s.replaceGroupValue(name, "", nil)
}

// SetGroupHostGroups replaces the host rules attached to one client group.
func (s *ClientService) SetGroupHostGroups(name string, hostGroupIDs []string) ([]string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, common.NewError("group name is required")
	}
	hostGroupIDs = normalizeHostGroupIDs(hostGroupIDs)
	db := database.GetDB()
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := validateHostGroupIDs(tx, hostGroupIDs); err != nil {
			return err
		}
		group, err := database.EnsureClientGroup(tx, name)
		if err != nil {
			return err
		}
		return replaceGroupHostGroups(tx, group.Id, hostGroupIDs)
	})
	if err != nil {
		return nil, err
	}
	return hostGroupIDs, nil
}

func validateHostGroupIDs(db *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var found int64
	if err := db.Model(&model.Host{}).
		Where("group_id IN ?", ids).
		Distinct("group_id").Count(&found).Error; err != nil {
		return err
	}
	if int(found) != len(ids) {
		return common.NewError("host group not found")
	}
	return nil
}

func replaceGroupHostGroups(tx *gorm.DB, clientGroupID int, hostGroupIDs []string) error {
	if err := tx.Where("client_group_id = ?", clientGroupID).
		Delete(&model.HostGroupClientGroup{}).Error; err != nil {
		return err
	}
	if len(hostGroupIDs) == 0 {
		return nil
	}
	rows := make([]model.HostGroupClientGroup, 0, len(hostGroupIDs))
	for _, hostGroupID := range hostGroupIDs {
		rows = append(rows, model.HostGroupClientGroup{
			HostGroupId: hostGroupID, ClientGroupId: clientGroupID,
		})
	}
	return tx.Create(&rows).Error
}

func normalizeHostGroupIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func (s *ClientService) RemoveFromGroup(emails []string) (int, error) {
	return s.AddToGroup(emails, "")
}

func (s *ClientService) AddToGroup(emails []string, group string) (int, error) {
	group = strings.TrimSpace(group)
	if len(emails) == 0 {
		return 0, nil
	}
	var affected int
	err := runSerializedTx(func(tx *gorm.DB) error {
		if group != "" {
			record, err := database.EnsureClientGroup(tx, group)
			if err != nil {
				return err
			}
			group = record.Name
		}
		var err error
		affected, err = applyClientGroup(tx, emails, group)
		return err
	})
	return affected, err
}

func applyClientGroup(tx *gorm.DB, emails []string, group string) (int, error) {
	var affectedEmails []string
	var affected int64
	inboundIDs := make(map[int]struct{})
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var changed []string
		if err := tx.Model(&model.ClientRecord{}).
			Where("email IN ? AND (group_name IS NULL OR group_name <> ?)", batch, group).
			Pluck("email", &changed).Error; err != nil {
			return 0, err
		}
		if len(changed) == 0 {
			continue
		}
		result := tx.Model(&model.ClientRecord{}).Where("email IN ?", changed).UpdateColumn("group_name", group)
		if result.Error != nil {
			return 0, result.Error
		}
		affected += result.RowsAffected
		affectedEmails = append(affectedEmails, changed...)

		var ids []int
		if err := tx.Table("client_inbounds").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("clients.email IN ?", changed).
			Distinct("client_inbounds.inbound_id").
			Pluck("inbound_id", &ids).Error; err != nil {
			return 0, err
		}
		for _, id := range ids {
			inboundIDs[id] = struct{}{}
		}
	}
	emailSet := make(map[string]struct{}, len(affectedEmails))
	for _, email := range affectedEmails {
		emailSet[email] = struct{}{}
	}
	dirtyNodes := make(map[int]struct{})
	for _, id := range sortedInboundIds(inboundIDs) {
		var ib model.Inbound
		if err := tx.Select("id", "settings", "node_id").First(&ib, id).Error; err != nil {
			return 0, err
		}
		settings, changed, err := patchInboundClientGroup(ib.Settings, emailSet, group)
		if err != nil {
			return 0, err
		}
		if changed {
			if err := tx.Model(&ib).UpdateColumn("settings", settings).Error; err != nil {
				return 0, err
			}
			serializedTxOf(tx).markSettingsDirty(ib.Id)
			if ib.NodeID != nil {
				dirtyNodes[*ib.NodeID] = struct{}{}
			}
		}
	}
	for _, id := range sortedInboundIds(dirtyNodes) {
		if err := (&NodeService{}).MarkNodeDirtyTx(tx, id); err != nil {
			return 0, err
		}
	}
	return int(affected), nil
}

func patchInboundClientGroup(raw string, emails map[string]struct{}, group string) (string, bool, error) {
	settings, entries, ok := splitSettingsClients(raw)
	if !ok {
		return "", false, common.NewError("invalid inbound client settings")
	}
	groupValue, err := json.Marshal(group)
	if err != nil {
		return "", false, err
	}
	changed := false
	for i, entry := range entries {
		client, ok := readSettingsClient(entry)
		if !ok {
			continue
		}
		if _, match := emails[client.Email]; !match {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return "", false, err
		}
		if group == "" {
			delete(fields, "group")
		} else {
			fields["group"] = groupValue
		}
		entries[i], err = json.Marshal(fields)
		if err != nil {
			return "", false, err
		}
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	out, ok := joinSettingsClients(raw, settings, entries)
	if !ok {
		return "", false, common.NewError("invalid inbound client settings")
	}
	return out, true, nil
}

func (s *ClientService) replaceGroupValue(oldName, newName string, hostGroupIDs *[]string) (int, error) {
	affected := 0
	err := runSerializedTx(func(tx *gorm.DB) error {
		var hostGroupValues []string
		if hostGroupIDs != nil {
			hostGroupValues = normalizeHostGroupIDs(*hostGroupIDs)
			if err := validateHostGroupIDs(tx, hostGroupValues); err != nil {
				return err
			}
		}
		var group model.ClientGroup
		groupErr := tx.Where("name = ?", oldName).First(&group).Error
		if groupErr != nil && !errors.Is(groupErr, gorm.ErrRecordNotFound) {
			return groupErr
		}
		groupID := 0
		if groupErr == nil {
			groupID = group.Id
			if newName == "" {
				if err := tx.Where("client_group_id = ?", group.Id).
					Delete(&model.HostGroupClientGroup{}).Error; err != nil {
					return err
				}
				if err := tx.Delete(&group).Error; err != nil {
					return err
				}
				groupID = 0
			} else if err := tx.Model(&group).Update("name", newName).Error; err != nil {
				return err
			}
		} else if newName != "" {
			record, err := database.EnsureClientGroup(tx, newName)
			if err != nil {
				return err
			}
			groupID = record.Id
		}

		if hostGroupIDs != nil && newName != "" {
			if err := replaceGroupHostGroups(tx, groupID, hostGroupValues); err != nil {
				return err
			}
		}

		var records []model.ClientRecord
		if err := tx.Where("group_name = ?", oldName).Find(&records).Error; err != nil {
			return err
		}
		affected = len(records)
		if len(records) == 0 {
			return nil
		}
		affectedEmails := make([]string, 0, len(records))
		for _, r := range records {
			affectedEmails = append(affectedEmails, r.Email)
		}
		if err := tx.Model(&model.ClientRecord{}).
			Where("group_name = ?", oldName).
			UpdateColumn("group_name", newName).Error; err != nil {
			return err
		}

		var inboundIDs []int
		inboundIDSeen := make(map[int]struct{})
		for _, batch := range chunkStrings(affectedEmails, sqlInChunk) {
			var ids []int
			if err := tx.Table("client_inbounds").
				Joins("JOIN clients ON clients.id = client_inbounds.client_id").
				Where("clients.email IN ?", batch).
				Distinct("client_inbounds.inbound_id").
				Pluck("inbound_id", &ids).Error; err != nil {
				return err
			}
			for _, id := range ids {
				if _, ok := inboundIDSeen[id]; !ok {
					inboundIDSeen[id] = struct{}{}
					inboundIDs = append(inboundIDs, id)
				}
			}
		}

		emailSet := make(map[string]struct{}, len(affectedEmails))
		for _, email := range affectedEmails {
			emailSet[email] = struct{}{}
		}
		for _, ibID := range inboundIDs {
			var ib model.Inbound
			if err := tx.First(&ib, ibID).Error; err != nil {
				return err
			}
			var settings map[string]any
			if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
				continue
			}
			clients, ok := settings["clients"].([]any)
			if !ok {
				continue
			}
			modified := false
			for i := range clients {
				cm, ok := clients[i].(map[string]any)
				if !ok {
					continue
				}
				email, _ := cm["email"].(string)
				if _, hit := emailSet[email]; !hit {
					continue
				}
				// The clients row may have been canonicalized without rewriting the
				// settings JSON, so match by member rather than by stored spelling.
				if newName == "" {
					delete(cm, "group")
				} else {
					cm["group"] = newName
				}
				clients[i] = cm
				modified = true
			}
			if modified {
				settings["clients"] = clients
				newSettings, err := json.Marshal(settings)
				if err != nil {
					continue
				}
				ib.Settings = string(newSettings)
				if err := tx.Save(&ib).Error; err != nil {
					return err
				}
				serializedTxOf(tx).markSettingsDirty(ib.Id)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// groupCounters is a group's summed traffic, held within ±TrafficMax.
type groupCounters struct {
	clients  int
	up, down int64
}

// clampedTrafficAdd adds two counters, saturating at ±TrafficMax: stored counters reach
// the cap, and SQL SUM over two of them overflowed and failed the whole query.
func clampedTrafficAdd(a, b int64) int64 {
	switch {
	case b > 0 && a > database.TrafficMax-b:
		return database.TrafficMax
	case b < 0 && a < -database.TrafficMax-b:
		return -database.TrafficMax
	}
	return a + b
}

// sumGroupTraffic reads one row per grouped client matching where and adds them up in Go.
func sumGroupTraffic(tx *gorm.DB, where string, args ...any) (map[string]*groupCounters, error) {
	var rows []struct {
		Name     string
		Up, Down int64
	}
	if err := tx.Table("clients AS c").
		Select("c.group_name AS name, COALESCE(ct.up, 0) AS up, COALESCE(ct.down, 0) AS down").
		Joins("LEFT JOIN client_traffics ct ON ct.email = c.email").
		Where(where, args...).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	totals := make(map[string]*groupCounters)
	for _, r := range rows {
		agg := totals[r.Name]
		if agg == nil {
			agg = &groupCounters{}
			totals[r.Name] = agg
		}
		agg.clients++
		agg.up = clampedTrafficAdd(agg.up, r.Up)
		agg.down = clampedTrafficAdd(agg.down, r.Down)
	}
	return totals, nil
}
