package service

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// NodeLimitInput is one row of the limits a client is given.
type NodeLimitInput struct {
	NodeID int   `json:"nodeId" example:"7"`
	Total  int64 `json:"total" example:"53687091200"`
}

// SetNodeLimitsByEmail replaces the limits of a client. One that stays keeps its usage, and a new one starts from
// what the client used on the node since its last traffic reset.
func (s *ClientService) SetNodeLimitsByEmail(email string, inputs []NodeLimitInput) error {
	totals := make(map[int]int64, len(inputs))
	for _, in := range inputs {
		if in.Total <= 0 {
			return common.NewErrorf("the traffic limit on node %d must be above 0 bytes", in.NodeID)
		}
		if _, twice := totals[in.NodeID]; twice {
			return common.NewErrorf("node %d has two traffic limits", in.NodeID)
		}
		totals[in.NodeID] = in.Total
	}
	return runSerializedTx(func(tx *gorm.DB) error {
		rec, err := s.GetRecordByEmail(tx, email)
		if err != nil {
			return err
		}
		var stored []model.ClientNodeLimit
		if err := tx.Where("client_id = ?", rec.Id).Find(&stored).Error; err != nil {
			return err
		}
		limits := make(map[int]model.ClientNodeLimit, len(stored))
		// The nodes where this switches the client on or off.
		var affected []int
		for _, limit := range stored {
			limits[limit.NodeId] = limit
			if _, kept := totals[limit.NodeId]; kept {
				continue
			}
			if err := tx.Delete(&limit).Error; err != nil {
				return err
			}
			if limit.UsedUp() {
				affected = append(affected, limit.NodeId)
			}
		}
		for nodeID, total := range totals {
			limit, known := limits[nodeID]
			if !known {
				if limit, err = newNodeLimitTx(tx, rec, nodeID); err != nil {
					return err
				}
			}
			wasOff := limit.UsedUp()
			limit.Total = total
			if err := tx.Save(&limit).Error; err != nil {
				return err
			}
			if limit.UsedUp() != wasOff {
				affected = append(affected, nodeID)
			}
		}
		slices.Sort(affected)
		for _, nodeID := range affected {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, nodeID); err != nil {
				return err
			}
		}
		return nil
	})
}

// newNodeLimitTx reads what the node counted since the last reset. That can include usage from before this panel ran
// the client there, which its own counter leaves out.
func newNodeLimitTx(tx *gorm.DB, rec *model.ClientRecord, nodeID int) (model.ClientNodeLimit, error) {
	limit := model.ClientNodeLimit{ClientId: rec.Id, NodeId: nodeID}
	var nodes int64
	if err := tx.Model(&model.Node{}).Where("id = ?", nodeID).Count(&nodes).Error; err != nil {
		return limit, err
	}
	if nodes == 0 {
		return limit, common.NewErrorf("node %d does not exist", nodeID)
	}
	var there []model.NodeClientTraffic
	if err := tx.Where("node_id = ? AND email = ?", nodeID, rec.Email).Find(&there).Error; err != nil {
		return limit, err
	}
	var own []xray.ClientTraffic
	if err := tx.Where("email = ?", rec.Email).Find(&own).Error; err != nil {
		return limit, err
	}
	if len(there) > 0 && len(own) > 0 {
		limit.Up, limit.Down = min(there[0].Up, own[0].Up), min(there[0].Down, own[0].Down)
	}
	return limit, nil
}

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
	// renewed are the clients whose period the node ended, and owesNode is that one may be on there again.
	renewed  []int
	owesNode bool
}

// loadNodeLimitMeter also has the pacing of switch-offs forget the clients with usage left: once that is gone too,
// it is no repeat of the last time.
func loadNodeLimitMeter(tx *gorm.DB, nodeID int, authority *NodeSnapshotAuthority) (*nodeLimitMeter, error) {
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
	if authority != nil {
		maps.DeleteFunc(authority.fence.overLimit.keptOff, func(email string, _ time.Time) bool { return !m.usedUp(email) })
	}
	return m, nil
}

// count adds what a report credits to the clients themselves. Every path that writes such credits has to pass here:
// the baseline moves on with them, so what is left out once is never counted.
func (m *nodeLimitMeter) count(writes []nodeClientTrafficWrite) {
	for _, write := range writes {
		if write.renewed {
			m.renew(write.stats.Email, write.canon)
		} else {
			m.add(write.stats.Email, write.deltaUp, write.deltaDown)
		}
	}
}

func (m *nodeLimitMeter) add(email string, up, down int64) {
	if limit := m.limits[email]; limit != nil && (up > 0 || down > 0) {
		limit.Up, limit.Down = clampTrafficCounter(limit.Up+up), clampTrafficCounter(limit.Down+down)
		sum := m.added[email]
		m.added[email] = nodeTrafficCounter{Up: sum.Up + up, Down: sum.Down + down}
	}
}

// renew starts the period the node has begun by itself, with what it counted in it.
func (m *nodeLimitMeter) renew(email string, counted nodeTrafficCounter) {
	if limit := m.limits[email]; limit != nil {
		wasOff := limit.UsedUp()
		limit.Up, limit.Down = 0, 0
		delete(m.added, email)
		m.add(email, counted.Up, counted.Down)
		m.renewed = append(m.renewed, limit.ClientId)
		m.owesNode = m.owesNode || wasOff && !limit.UsedUp()
	}
}

// endRenewedPeriods clears what the renewed clients used here before recordRenewedPeriodsTx would, which marks each
// node that keeps one off: a mark on this node during its own merge makes the report look out of date.
func (m *nodeLimitMeter) endRenewedPeriods(tx *gorm.DB) error {
	for _, batch := range chunkInts(m.renewed, sqlInChunk) {
		if err := tx.Model(&model.ClientNodeLimit{}).Where("node_id = ? AND client_id IN ?", m.nodeID, batch).
			Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
			return err
		}
	}
	return nil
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
	if len(m.added) == 0 {
		return nil
	}
	rows := make([]model.ClientNodeLimit, 0, len(m.added))
	for _, email := range slices.Sorted(maps.Keys(m.added)) {
		limit, added := m.limits[email], m.added[email]
		rows = append(rows, model.ClientNodeLimit{ClientId: limit.ClientId, NodeId: m.nodeID, Total: limit.Total, Up: added.Up, Down: added.Down})
	}
	plus := func(column string) clause.Assignment {
		sum := strings.Replace(database.ClampedAddExpr("client_node_limits."+column), "?", "excluded."+column, 1)
		return clause.Assignment{Column: clause.Column{Name: column}, Value: gorm.Expr(sum)}
	}
	// The rows are there, so this only adds: one statement for many clients, on every report of the node.
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "client_id"}, {Name: "node_id"}},
		DoUpdates: clause.Set{plus("up"), plus("down")},
	}).CreateInBatches(rows, sqliteMaxVars/5).Error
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
