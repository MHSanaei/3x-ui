package service

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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
	slices.SortFunc(out, func(a, b GroupSummary) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.Name, b.Name))
	})
	return out, nil
}

// adjustGroupBaselinesForRemovedTraffic shifts group baselines down by the clients'
// current counters so ListGroups totals survive a traffic reset or client delete (#5675).
func adjustGroupBaselinesForRemovedTraffic(tx *gorm.DB, emails []string) error {
	return shiftGroupBaselines(tx, emails, -1)
}

func adjustAllGroupBaselinesForRemovedTraffic(tx *gorm.DB) error {
	totals, err := sumGroupTraffic(tx, "c.group_name <> ''")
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

// groupMove is a client that changes its group; an empty name is no group.
type groupMove struct{ email, from, to string }

// moveGroupBaselines keeps the totals of both groups when clients change theirs: usage so far stays
// with the group a client leaves and does not count in the one it joins.
func moveGroupBaselines(tx *gorm.DB, moves []groupMove) error {
	moves = slices.DeleteFunc(moves, func(m groupMove) bool { return m.from == m.to })
	totals := make(map[string]*groupCounters)
	shift := func(name string, up, down int64) {
		if name == "" {
			return
		}
		agg, ok := totals[name]
		if !ok {
			agg = &groupCounters{}
			totals[name] = agg
		}
		agg.up = clampedTrafficAdd(agg.up, up)
		agg.down = clampedTrafficAdd(agg.down, down)
	}
	for batch := range slices.Chunk(moves, sqlInChunk) {
		emails := make([]string, len(batch))
		for i, m := range batch {
			emails[i] = m.email
		}
		var rows []xray.ClientTraffic
		if err := tx.Model(&xray.ClientTraffic{}).Select("email", "up", "down").
			Where("email IN ?", emails).Find(&rows).Error; err != nil {
			return err
		}
		used := make(map[string]xray.ClientTraffic, len(rows))
		for _, row := range rows {
			used[row.Email] = row
		}
		for _, m := range batch {
			u := used[m.email]
			shift(m.from, -u.Up, -u.Down)
			shift(m.to, u.Up, u.Down)
		}
	}
	return applyGroupBaselineShift(tx, totals, 1)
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
	return runSerializedTx(func(tx *gorm.DB) error {
		group, err := existingGroup(tx, name)
		if err != nil {
			return err
		}
		totals, err := sumGroupTraffic(tx, "c.group_name = ?", group.Name)
		if err != nil {
			return err
		}
		agg := groupCounters{}
		if t := totals[group.Name]; t != nil {
			agg = *t
		}
		return tx.Model(group).Updates(map[string]any{"reset_up": agg.up, "reset_down": agg.down}).Error
	})
}

var (
	errGroupNotFound = errors.New("group not found")
	errGroupExists   = errors.New("group already exists")
)

// existingGroup returns the row of a group a request changes. A label that clients carry is a group
// too, and gets the row it lacks; any other name is a mistake, not a new group.
func existingGroup(tx *gorm.DB, name string) (*model.ClientGroup, error) {
	var group model.ClientGroup
	// Older versions could store two names that differ only in case: the exact one is the one meant.
	err := tx.Where("LOWER(name) = LOWER(?)", name).
		Order(clause.OrderBy{Expression: clause.Expr{SQL: "CASE WHEN name = ? THEN 0 ELSE 1 END, id", Vars: []any{name}}}).
		Take(&group).Error
	if err == nil {
		return &group, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	var members int64
	if err := tx.Model(&model.ClientRecord{}).Where("group_name = ?", name).Count(&members).Error; err != nil {
		return nil, err
	}
	if members == 0 {
		return nil, errGroupNotFound
	}
	return database.EnsureClientGroup(tx, name)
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
			return errGroupExists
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
		group, err := existingGroup(tx, name)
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
		affected, err = moveClientsToGroup(tx, emails, group)
		return err
	})
	return affected, err
}

// moveClientsToGroup is applyClientGroup for clients that leave their group; one that is renamed or
// deleted keeps its members, or its total goes with it.
func moveClientsToGroup(tx *gorm.DB, emails []string, group string) (int, error) {
	moves := make([]groupMove, 0, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct{ Email, GroupName string }
		if err := tx.Model(&model.ClientRecord{}).Select("email, COALESCE(group_name, '') AS group_name").
			Where("email IN ?", batch).Scan(&rows).Error; err != nil {
			return 0, err
		}
		for _, row := range rows {
			moves = append(moves, groupMove{email: row.Email, from: row.GroupName, to: group})
		}
	}
	if err := moveGroupBaselines(tx, moves); err != nil {
		return 0, err
	}
	return applyClientGroup(tx, emails, group)
}

// setClientGroup writes the group of one client record.
func setClientGroup(tx *gorm.DB, id int, group string) error {
	var row struct{ Email, GroupName string }
	if err := tx.Model(&model.ClientRecord{}).Select("email, COALESCE(group_name, '') AS group_name").
		Where("id = ?", id).Scan(&row).Error; err != nil {
		return err
	}
	if row.GroupName == group {
		return nil
	}
	if err := moveGroupBaselines(tx, []groupMove{{email: row.Email, from: row.GroupName, to: group}}); err != nil {
		return err
	}
	return tx.Model(&model.ClientRecord{}).Where("id = ?", id).UpdateColumn("group_name", group).Error
}

// applyClientGroup moves clients to a group: in their records, in the entries of their inbounds and,
// through the next push, on the nodes that run those.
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
		group, err := existingGroup(tx, oldName)
		if newName == "" && errors.Is(err, errGroupNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		oldName := group.Name
		if newName == "" {
			if err := tx.Where("client_group_id = ?", group.Id).
				Delete(&model.HostGroupClientGroup{}).Error; err != nil {
				return err
			}
			if err := tx.Delete(group).Error; err != nil {
				return err
			}
		} else {
			var taken int64
			if err := tx.Model(&model.ClientGroup{}).Where("LOWER(name) = LOWER(?) AND id <> ?", newName, group.Id).
				Count(&taken).Error; err != nil {
				return err
			}
			if taken > 0 {
				return errGroupExists
			}
			if err := tx.Model(group).Update("name", newName).Error; err != nil {
				return err
			}
			if hostGroupIDs != nil {
				if err := replaceGroupHostGroups(tx, group.Id, hostGroupValues); err != nil {
					return err
				}
			}
		}

		var members []string
		if err := tx.Model(&model.ClientRecord{}).Where("group_name = ?", oldName).
			Pluck("email", &members).Error; err != nil {
			return err
		}
		affected, err = applyClientGroup(tx, members, newName)
		return err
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
