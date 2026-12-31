package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

func usedUpNodeLimits(tx *gorm.DB) *gorm.DB {
	return tx.Table("client_node_limits l").Joins("JOIN clients c ON c.id = l.client_id").
		Where("l.total > 0 AND l.up + l.down >= l.total")
}

// NodesOverLimitForSubID lists, by email, the nodes that refuse a client of the subscription for its limit there.
func NodesOverLimitForSubID(tx *gorm.DB, subID string) (map[string][]int, error) {
	var rows []struct {
		Email  string
		NodeID int
	}
	if err := usedUpNodeLimits(tx).Select("c.email, l.node_id").Where("c.sub_id = ?", subID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	nodes := make(map[string][]int, len(rows))
	for _, row := range rows {
		nodes[row.Email] = append(nodes[row.Email], row.NodeID)
	}
	return nodes, nil
}

// clientsOverNodeLimit names the clients that used up what they may use on the node. They stay on here and are
// off only there: a node drops a client that a push leaves out, and this panel would then drop it too.
func clientsOverNodeLimit(tx *gorm.DB, nodeID int) (map[string]struct{}, error) {
	var emails []string
	if err := usedUpNodeLimits(tx).Where("l.node_id = ?", nodeID).Pluck("c.email", &emails).Error; err != nil {
		return nil, err
	}
	over := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		over[email] = struct{}{}
	}
	return over, nil
}

// nodeLimitMeter counts one report of a node toward the limits that clients have on it.
type nodeLimitMeter struct {
	nodeID int
	limits map[string]*model.ClientNodeLimit
	added  map[string]nodeTrafficCounter
	// on are the clients with a limit that the node runs.
	on map[string]struct{}
}

func loadNodeLimitMeter(tx *gorm.DB, nodeID int) (*nodeLimitMeter, error) {
	var rows []struct {
		model.ClientNodeLimit
		Email string
	}
	if err := tx.Table("client_node_limits l").Select("l.*, c.email AS email").Joins("JOIN clients c ON c.id = l.client_id").
		Where("l.node_id = ?", nodeID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	m := &nodeLimitMeter{
		nodeID: nodeID, limits: make(map[string]*model.ClientNodeLimit, len(rows)),
		added: map[string]nodeTrafficCounter{}, on: map[string]struct{}{},
	}
	for i := range rows {
		m.limits[rows[i].Email] = &rows[i].ClientNodeLimit
	}
	return m, nil
}

func (m *nodeLimitMeter) add(email string, up, down int64) {
	if limit := m.limits[email]; limit != nil && (up > 0 || down > 0) {
		limit.Up, limit.Down = clampTrafficCounter(limit.Up+up), clampTrafficCounter(limit.Down+down)
		sum := m.added[email]
		m.added[email] = nodeTrafficCounter{Up: sum.Up + up, Down: sum.Down + down}
	}
}

// renew starts the period the node has begun by itself, with what it counted in it. The stored usage of the last
// one goes with recordRenewedPeriodsTx, so save has to come after that.
func (m *nodeLimitMeter) renew(email string, counted nodeTrafficCounter) {
	if limit := m.limits[email]; limit != nil {
		limit.Up, limit.Down = 0, 0
		delete(m.added, email)
		m.add(email, counted.Up, counted.Down)
	}
}

func (m *nodeLimitMeter) seenOn(email string) {
	if m.limits[email] != nil {
		m.on[email] = struct{}{}
	}
}

func (m *nodeLimitMeter) usedUp(email string) bool {
	limit := m.limits[email]
	return limit != nil && limit.UsedUp()
}

// toSwitchOff names the clients that the node runs although nothing of their limit is left.
func (m *nodeLimitMeter) toSwitchOff() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(m.on)), func(email string) bool { return !m.usedUp(email) })
}

func (m *nodeLimitMeter) save(tx *gorm.DB) error {
	for _, email := range slices.Sorted(maps.Keys(m.added)) {
		if err := tx.Exec(
			fmt.Sprintf("UPDATE client_node_limits SET up = %s, down = %s WHERE client_id = ? AND node_id = ?",
				database.ClampedAddExpr("up"), database.ClampedAddExpr("down")),
			m.added[email].Up, m.added[email].Down, m.limits[email].ClientId, m.nodeID,
		).Error; err != nil {
			return err
		}
	}
	return nil
}

// lowerNodeLimitUsageTx takes what clients, nil being all, used of their node limits down to up and down, as it is
// part of their own usage. A node that keeps one off for its limit is marked to hear that it may be on again.
func lowerNodeLimitUsageTx(tx *gorm.DB, emails []string, up, down int64) error {
	batches := [][]string{nil}
	if emails != nil {
		batches = chunkStrings(emails, sqlInChunk)
	}
	for _, batch := range batches {
		scope := func() *gorm.DB {
			q := tx.Model(&model.ClientNodeLimit{}).Where("(up > ? OR down > ?)", up, down)
			if batch != nil {
				q = q.Where("client_id IN (?)", tx.Model(&model.ClientRecord{}).Select("id").Where("email IN ?", batch))
			}
			return q
		}
		var nodeIDs []int
		if err := scope().Where("total > 0 AND up + down >= total").Distinct().Order("node_id").Pluck("node_id", &nodeIDs).Error; err != nil {
			return err
		}
		if err := scope().Updates(map[string]any{
			"up":   gorm.Expr("CASE WHEN up > ? THEN ? ELSE up END", up, up),
			"down": gorm.Expr("CASE WHEN down > ? THEN ? ELSE down END", down, down),
		}).Error; err != nil {
			return err
		}
		for _, id := range nodeIDs {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// withNodeLimits is inbound as its node has to run it. It is for what this panel sends only: what a node reports
// has to stay as reported, or a client that is on there against its limit goes unnoticed.
func withNodeLimits(tx *gorm.DB, inbound *model.Inbound) (*model.Inbound, error) {
	if inbound == nil || inbound.NodeID == nil {
		return inbound, nil
	}
	over, err := clientsOverNodeLimit(tx, *inbound.NodeID)
	if err != nil || len(over) == 0 {
		return inbound, err
	}
	settings, _, ok := switchOffInSettings(inbound.Settings, over, 0)
	if !ok {
		return inbound, nil
	}
	limited := *inbound
	limited.Settings = settings
	return &limited, nil
}

// sentAroundEdit is inbound as its node was sent it before and after an edit of its settings.
func sentAroundEdit(tx *gorm.DB, inbound *model.Inbound, before, after string) (previous, next *model.Inbound, err error) {
	was, is := *inbound, *inbound
	was.Settings, is.Settings = before, after
	if previous, err = withNodeLimits(tx, &was); err != nil {
		return nil, nil, err
	}
	next, err = withNodeLimits(tx, &is)
	return previous, next, err
}

// switchOffInSettings turns the entries of these clients off, stamping them as edited at editedAt unless it is 0.
// ok is false for settings that do not parse.
func switchOffInSettings(settings string, emails map[string]struct{}, editedAt int64) (result string, changed, ok bool) {
	members, entries, ok := splitSettingsClients(settings)
	if !ok {
		return settings, false, false
	}
	for i, entry := range entries {
		c, ok := readSettingsClient(entry)
		if !ok {
			continue
		}
		if _, hit := emails[c.Email]; !hit {
			continue
		}
		var enabled bool
		if json.Unmarshal(c.Enable, &enabled) != nil || !enabled {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil {
			continue
		}
		fields["enable"] = json.RawMessage("false")
		if editedAt > 0 {
			fields["updated_at"] = json.RawMessage(strconv.FormatInt(editedAt, 10))
		}
		rewritten, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		entries[i], changed = rewritten, true
	}
	if !changed {
		return settings, false, true
	}
	result, changed = joinSettingsClients(settings, members, entries)
	return result, changed, true
}

// deleteClientExtras removes what belongs to client records that go for good, apart from their usage.
func deleteClientExtras(tx *gorm.DB, ids []int) error {
	for _, batch := range chunkInts(ids, sqlInChunk) {
		for _, row := range []any{&model.ClientExternalLink{}, &model.ClientNodeLimit{}} {
			if err := tx.Where("client_id IN ?", batch).Delete(row).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
