package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
)

// A reused tag must not silently send checks through a different proxy or inherit its results.
func (c probeCatalog) routeHash(tag string) string {
	chain := c.chain(tag)
	if len(chain) == 0 || !outbound.HasTransferEndpoint(chain[0]) {
		return ""
	}
	data, err := json.Marshal(chain)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func transferOwners(db *gorm.DB) (map[string]*model.Node, error) {
	var nodes []*model.Node
	err := db.Select("id", "guid", "enable", "status", "last_heartbeat", "traffic_probe_tag",
		"traffic_check_interval", "traffic_failure_threshold", "traffic_check_state").
		Where("traffic_check_interval > 0 AND traffic_probe_tag <> ''").Order("id").Find(&nodes).Error
	if err != nil {
		return nil, err
	}
	owners := make(map[string]*model.Node)
	for _, n := range nodes {
		old := owners[n.TrafficProbeTag]
		if old == nil || (!old.Enable && n.Enable) {
			owners[n.TrafficProbeTag] = n
		}
	}
	return owners, nil
}

func (m *monitorSample) status(now time.Time) *NodeTrafficCheck {
	if m.state.Started == 0 || now.After(m.state.next(m.row.IntervalSeconds).Add(nodeTelemetryFreshness)) {
		return &NodeTrafficCheck{Tag: m.row.Tag, Status: "unknown"}
	}
	return &m.state.NodeTrafficCheck
}

func (s *XraySettingService) OutboundTrafficChecks() ([]OutboundTrafficCheck, error) {
	db := database.GetDB()
	template, err := new(SettingService).GetXrayConfigTemplate()
	if err != nil {
		return nil, err
	}
	owners, err := transferOwners(db)
	if err != nil {
		return nil, err
	}
	var rows []model.OutboundMonitor
	if err = db.Find(&rows).Error; err != nil {
		return nil, err
	}
	byTag := make(map[string]model.OutboundMonitor, len(rows))
	for _, row := range rows {
		byTag[row.Tag] = row
	}
	catalog := transferCatalog(template)
	now := time.Now()
	checks := make([]OutboundTrafficCheck, 0)
	for _, raw := range catalog.Outbounds {
		var target outboundTarget
		if json.Unmarshal(raw, &target) != nil {
			continue
		}
		tag := target.Tag
		hash := catalog.routeHash(tag)
		if hash == "" {
			continue
		}
		view := OutboundTrafficCheck{Tag: tag, TrafficFailureThreshold: 10}
		if n := owners[tag]; n != nil {
			view.ManagedByNode = true
			view.NodeId = n.Id
			if n.Enable {
				view.TrafficCheckInterval = n.TrafficCheckInterval
				view.TrafficFailureThreshold = n.TrafficFailureThreshold
				view.TrafficCheck = nodeTrafficStatus(n, now)
			}
		} else if row := byTag[tag]; row.RouteHash == hash {
			sample := readMonitor(row)
			view.TrafficCheckInterval = row.IntervalSeconds
			view.TrafficFailureThreshold = row.FailureThreshold
			view.TrafficCheck = sample.status(now)
		}
		checks = append(checks, view)
	}
	return checks, nil
}

func (s *XraySettingService) SetOutboundTrafficCheck(req OutboundTrafficRequest) error {
	if req.Tag == "" {
		return common.NewError("missing outbound tag")
	}
	if err := validateTransferSchedule(req.TrafficCheckInterval, req.TrafficFailureThreshold); err != nil {
		return err
	}
	db := database.GetDB()
	if req.TrafficCheckInterval == 0 {
		return db.Where("tag = ?", req.Tag).Delete(&model.OutboundMonitor{}).Error
	}
	template, err := new(SettingService).GetXrayConfigTemplate()
	if err != nil {
		return err
	}
	hash := transferCatalog(template).routeHash(req.Tag)
	if hash == "" {
		return common.NewError("select an enabled proxy outbound with a server endpoint")
	}
	owners, err := transferOwners(db)
	if err != nil {
		return err
	}
	if owners[req.Tag] != nil {
		return common.NewError("this transfer check is managed in Nodes")
	}
	row := model.OutboundMonitor{Tag: req.Tag, RouteHash: hash, IntervalSeconds: req.TrafficCheckInterval, FailureThreshold: req.TrafficFailureThreshold}
	// Keep an outstanding recovery on schedule edits, but never across proxy changes.
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("tag = ? AND route_hash <> ?", row.Tag, hash).Delete(&model.OutboundMonitor{}).Error; err != nil {
			return err
		}
		return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "tag"}}, DoUpdates: clause.AssignmentColumns([]string{"interval_seconds", "failure_threshold"})}).Create(&row).Error
	})
}

type monitorSample struct {
	row   model.OutboundMonitor
	state nodeTransferState
}

func readMonitor(row model.OutboundMonitor) monitorSample {
	var state nodeTransferState
	if json.Unmarshal([]byte(row.State), &state) != nil || state.Tag != row.Tag {
		state = nodeTransferState{NodeTrafficCheck: NodeTrafficCheck{Tag: row.Tag, Status: "unknown"}}
	}
	return monitorSample{row, state}
}

func RunOutboundTransferChecks(ctx context.Context) {
	if err := runOutboundTransfers(ctx, outbound.ProbeTransfers); err != nil && ctx.Err() == nil {
		logger.Warningf("outbound transfer checks: %v", err)
	}
}

func runOutboundTransfers(ctx context.Context, probe transferProbe) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	gen := database.ConnectionGeneration()
	db := database.GetDB().WithContext(ctx)
	var rows []model.OutboundMonitor
	if err := db.Order("id").Find(&rows).Error; err != nil || len(rows) == 0 {
		return err
	}
	settings := new(SettingService)
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		return err
	}
	catalog := transferCatalog(template)
	owners, err := transferOwners(db)
	if err != nil {
		return err
	}
	start := time.Now()
	var due []transferCandidate[monitorSample]
	for _, row := range rows {
		if owners[row.Tag] != nil || catalog.routeHash(row.Tag) != row.RouteHash {
			// Drop only the obsolete enrollment, never a concurrent replacement.
			if err = db.Delete(&model.OutboundMonitor{}, row.ID).Error; err != nil {
				return err
			}
			continue
		}
		sample := readMonitor(row)
		if next := sample.state.next(row.IntervalSeconds); !start.Before(next) {
			due = append(due, transferCandidate[monitorSample]{sample, next, sample.state.Reason == "tester"})
		}
	}
	if len(due) == 0 {
		return nil
	}
	batch := transferBatch(due)
	tags := make([]string, len(batch))
	for i, sample := range batch {
		tags[i] = sample.row.Tag
	}
	results := catalog.measure(ctx, tags, probe)
	current, err := settings.GetXrayConfigTemplate()
	if err != nil || ctx.Err() != nil || current != template || gen != database.ConnectionGeneration() {
		return err
	}
	for _, sample := range batch {
		row := sample.row
		state, event := sample.state.advance(row.FailureThreshold, row.Tag, start, time.Now(), results[row.Tag], eventbus.EventOutboundTrafficFailed, eventbus.EventOutboundTrafficRecovered)
		raw, err := json.Marshal(state)
		if err != nil {
			return err
		}
		saved := db.Model(&model.OutboundMonitor{}).
			Where("id = ? AND route_hash = ? AND state = ?", row.ID, row.RouteHash, row.State).
			Where("interval_seconds = ? AND failure_threshold = ?", row.IntervalSeconds, row.FailureThreshold).
			Where("NOT EXISTS (?)", db.Model(&model.Node{}).Select("1").Where("traffic_probe_tag = ? AND traffic_check_interval > 0", row.Tag)).
			UpdateColumn("state", string(raw))
		if saved.Error != nil {
			return saved.Error
		}
		if saved.RowsAffected == 1 && event != nil && eventBus != nil {
			eventBus.Publish(*event)
		}
	}
	return nil
}
