package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
)

// The master persists observations with the node so a heartbeat gap or
// a restart cannot lose an outstanding recovery notification.
type nodeTransferState struct {
	NodeTrafficCheck
	Guid     string
	Started  int64
	Notified bool
	Retried  bool
}

func transferEligible(n *model.Node, now time.Time) bool {
	if n == nil || !n.Enable || n.Transitive || n.TrafficCheckInterval <= 0 || n.Status != "online" || n.TrafficProbeTag == "" {
		return false
	}
	age := now.Sub(time.Unix(n.LastHeartbeat, 0))
	return age >= 0 && age < nodeTelemetryFreshness
}

func transferState(n *model.Node) nodeTransferState {
	var s nodeTransferState
	if n.TrafficCheckState != "" && json.Unmarshal([]byte(n.TrafficCheckState), &s) == nil && s.Tag == n.TrafficProbeTag && s.Guid == n.Guid {
		return s
	}
	return nodeTransferState{Guid: n.Guid, NodeTrafficCheck: NodeTrafficCheck{Tag: n.TrafficProbeTag, Status: "unknown"}}
}

func (s nodeTransferState) next(interval int) time.Time {
	if s.Reason == "tester" && !s.Retried {
		interval = 15
	}
	return time.Unix(s.Started+int64(interval), 0)
}

func nodeTrafficStatus(n *model.Node, now time.Time) *NodeTrafficCheck {
	if !n.Enable || n.Transitive || n.TrafficCheckInterval == 0 {
		return nil
	}
	s := transferState(n)
	if !transferEligible(n, now) || now.After(s.next(n.TrafficCheckInterval).Add(nodeTelemetryFreshness)) {
		return &NodeTrafficCheck{Tag: n.TrafficProbeTag, Status: "unknown"}
	}
	return &s.NodeTrafficCheck
}

type transferCandidate[T any] struct {
	item    T
	next    time.Time
	isolate bool
}

// Prioritize overdue checks. Retry a local startup failure alone so a broken
// proxy cannot prevent the rest of its batch from running.
func transferBatch[T any](due []transferCandidate[T]) []T {
	slices.SortStableFunc(due, func(a, b transferCandidate[T]) int { return a.next.Compare(b.next) })
	var batch []T
	for _, candidate := range due {
		if candidate.isolate && len(batch) > 0 {
			continue
		}
		batch = append(batch, candidate.item)
		if candidate.isolate || len(batch) >= outbound.TransferBatchSize {
			break
		}
	}
	return batch
}

func DueNodeTransfers(nodes []*model.Node, now time.Time) []*model.Node {
	var due []transferCandidate[*model.Node]
	for _, n := range nodes {
		if !transferEligible(n, now) {
			continue
		}
		s := transferState(n)
		if next := s.next(n.TrafficCheckInterval); !now.Before(next) {
			due = append(due, transferCandidate[*model.Node]{n, next, s.Reason == "tester"})
		}
	}
	batch := transferBatch(due)
	for i, n := range batch {
		snapshot := *n
		batch[i] = &snapshot
	}
	return batch
}

func nextTransfer(n *model.Node, start, now time.Time, result outbound.TransferResult) (nodeTransferState, *eventbus.Event) {
	return transferState(n).advance(n.TrafficFailureThreshold, n.Name, start, now, result, eventbus.EventNodeTrafficFailed, eventbus.EventNodeTrafficRecovered)
}

func (s nodeTransferState) advance(threshold int, source string, start, now time.Time, result outbound.TransferResult, failed, recovered eventbus.EventType) (nodeTransferState, *eventbus.Event) {
	s.Retried = s.Reason == "tester" && result.Reason == "tester"
	s.Started, s.LastCheck = start.Unix(), now.Unix()
	s.Reason, s.HTTPStatus = result.Reason, result.HTTPStatus
	kind := failed
	switch s.Reason {
	case "":
		s.Status, s.LastSuccess, s.Failures = "healthy", now.Unix(), 0
		if !s.Notified {
			return s, nil
		}
		s.Notified = false
		kind = recovered
	case "timeout", "connection", "partial":
		s.Failures++
		if s.Failures < threshold && !s.Notified {
			s.Status = "pending"
			return s, nil
		}
		s.Status = "failed"
		if s.Notified {
			return s, nil
		}
		s.Notified = true
	default:
		// Local errors and unexpected responses from the test host are inconclusive.
		s.Status = "unknown"
		return s, nil
	}
	return s, &eventbus.Event{Type: kind, Source: source, Timestamp: now, Data: &eventbus.NodeTrafficData{Tag: s.Tag, Failures: s.Failures, Reason: s.Reason}}
}

func sameTransfer(sampled, n *model.Node, now time.Time, gen uint64) bool {
	return gen == database.ConnectionGeneration() && transferEligible(n, now) && runtime.SameNodeEnrollment(sampled, n) &&
		sampled.Id == n.Id && sampled.Guid == n.Guid && sampled.TrafficProbeTag == n.TrafficProbeTag &&
		sampled.TrafficCheckInterval == n.TrafficCheckInterval && sampled.TrafficFailureThreshold == n.TrafficFailureThreshold && sampled.TrafficCheckState == n.TrafficCheckState
}

func saveTransfer(ctx context.Context, sampled *model.Node, gen uint64, start time.Time, result outbound.TransferResult) error {
	db := database.GetDB().WithContext(ctx)
	var n model.Node
	if err := db.Take(&n, sampled.Id).Error; err != nil {
		return err
	}
	token := n.ApiToken
	decryptToken(&n)
	now := time.Now()
	if !sameTransfer(sampled, &n, now, gen) {
		return nil
	}
	state, e := nextTransfer(&n, start, now, result)
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	// Commit only to the same online enrollment and publish each transition once.
	saved := nodeEnrollmentWhere(db, n, token).
		Where("status = ? AND last_heartbeat > ? AND COALESCE(guid, '') = ?", "online", now.Add(-nodeTelemetryFreshness).Unix(), n.Guid).
		Where("traffic_probe_tag = ? AND traffic_check_interval = ? AND traffic_failure_threshold = ?", n.TrafficProbeTag, n.TrafficCheckInterval, n.TrafficFailureThreshold).
		Where("COALESCE(traffic_check_state, '') = ?", n.TrafficCheckState).
		UpdateColumn("traffic_check_state", string(raw))
	if saved.Error != nil || saved.RowsAffected != 1 {
		return saved.Error
	}
	if result.Reason != "" {
		logger.Warningf("node %d transfer check: %s (reason=%s, http=%d)", n.Id, state.Status, result.Reason, result.HTTPStatus)
	}
	if e != nil && eventBus != nil {
		eventBus.Publish(*e)
	}
	return nil
}

// RunNodeTransferChecks runs off the polling and accounting lanes.
func RunNodeTransferChecks(ctx context.Context, batch []*model.Node) {
	runNodeTransferChecks(ctx, batch, outbound.ProbeTransfers)
}

type transferProbe func(context.Context, []string, []any, json_util.RawMessage) map[string]outbound.TransferResult

func runNodeTransferChecks(ctx context.Context, batch []*model.Node, probe transferProbe) {
	start := time.Now()
	gen := database.ConnectionGeneration()
	if len(batch) == 0 || ctx.Err() != nil {
		return
	}
	settings := new(SettingService)
	template, err := settings.GetXrayConfigTemplate()
	if err != nil {
		return
	}
	catalog := transferCatalog(template)
	requested := make([]string, 0, len(batch))
	for _, n := range batch {
		requested = append(requested, n.TrafficProbeTag)
	}
	watches := make([]context.Context, len(batch))
	for i, n := range batch {
		watch, cancel := WatchNodeHealthEnrollment(ctx, n.Id)
		defer cancel()
		watches[i] = watch
	}
	results := catalog.measure(ctx, requested, probe)
	current, err := settings.GetXrayConfigTemplate()
	if ctx.Err() != nil || err != nil || current != template {
		return
	}
	for i, item := range batch {
		if watches[i].Err() != nil {
			continue
		}
		result := results[item.TrafficProbeTag]
		if err := saveTransfer(watches[i], item, gen, start, result); err != nil && ctx.Err() == nil {
			logger.Warningf("node %d: could not save transfer check: %v", item.Id, err)
		}
	}
}

func (c probeCatalog) measure(ctx context.Context, requested []string, probe transferProbe) map[string]outbound.TransferResult {
	selected := map[string]bool{}
	var tags []string
	var routes []any
	for _, tag := range requested {
		if slices.Contains(tags, tag) {
			continue
		}
		chain := c.chain(tag)
		if len(chain) == 0 {
			continue
		}
		tags = append(tags, tag)
		for _, ob := range chain {
			name := ob["tag"].(string)
			if !selected[name] {
				routes = append(routes, ob)
				selected[name] = true
			}
		}
	}
	results := probe(ctx, tags, routes, c.DNS)
	if results == nil {
		results = make(map[string]outbound.TransferResult)
	}
	for _, tag := range requested {
		if !slices.Contains(tags, tag) {
			results[tag] = outbound.TransferResult{Reason: "route"}
		} else if _, ok := results[tag]; !ok {
			results[tag] = outbound.TransferResult{Reason: "tester"}
		}
	}
	return results
}

type probeCatalog struct {
	DNS       json_util.RawMessage `json:"dns"`
	Outbounds []json.RawMessage    `json:"outbounds"`
	byTag     map[string]json.RawMessage
}

func transferCatalog(template string) probeCatalog {
	var c probeCatalog
	if json.Unmarshal([]byte(template), &c) != nil {
		return probeCatalog{}
	}
	c.byTag = make(map[string]json.RawMessage)
	for _, raw := range c.Outbounds {
		var ob outboundTarget
		if json.Unmarshal(raw, &ob) != nil || ob.Tag == "" {
			continue
		}
		if _, dup := c.byTag[ob.Tag]; dup || ob.Enabled != nil && !*ob.Enabled {
			c.byTag[ob.Tag] = nil
			continue
		}
		c.byTag[ob.Tag] = raw
	}
	return c
}

// Keep unrelated, disabled and ambiguous routes out of the temporary core.
// Missing dialer dependencies must not silently turn a chain into a direct dial.
func (c probeCatalog) chain(tag string) []map[string]any {
	var chain []map[string]any
	seen := map[string]bool{}
	var add func(string) bool
	add = func(name string) bool {
		if done, visited := seen[name]; visited {
			return done
		}
		seen[name] = false
		raw := c.byTag[name]
		var ob map[string]any
		if len(raw) == 0 || json.Unmarshal(raw, &ob) != nil || ob["tag"] != name {
			return false
		}
		protocol, _ := ob["protocol"].(string)
		switch strings.ToLower(protocol) {
		case "vless", "vmess", "trojan", "shadowsocks", "http", "socks", "wireguard", "hysteria", "hysteria2", "tuic":
		case "freedom":
			if name == tag {
				return false
			}
		default:
			return false
		}
		delete(ob, "enabled")
		chain = append(chain, ob)
		for _, child := range outboundDialerTargets(raw) {
			if !add(child) {
				return false
			}
		}
		if proxy, ok := ob["proxySettings"].(map[string]any); ok {
			if child, _ := proxy["tag"].(string); child != "" && !add(child) {
				return false
			}
		}
		seen[name] = true
		return true
	}
	if !add(tag) {
		return nil
	}
	return chain
}

func validateTrafficProbeTag(tag string) error {
	template, err := new(SettingService).GetXrayConfigTemplate()
	if err != nil {
		return err
	}
	var count int64
	if err := database.GetDB().Model(&model.OutboundMonitor{}).Where("tag = ?", tag).Count(&count).Error; err != nil {
		return err
	}
	if count != 0 {
		return common.NewError("disable the independent outbound check before assigning it to a node")
	}
	if len(transferCatalog(template).chain(tag)) == 0 {
		return common.NewError("trafficProbeTag must name an enabled proxy outbound on the master")
	}
	return nil
}
