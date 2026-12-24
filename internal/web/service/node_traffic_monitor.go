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

// DueNodeTransfers prioritizes the oldest checks. Retry local startup failures
// individually so a broken outbound cannot keep its batch from running.
func DueNodeTransfers(nodes []*model.Node, now time.Time) []*model.Node {
	type candidate struct {
		node    *model.Node
		next    time.Time
		isolate bool
	}
	var due []candidate
	for _, n := range nodes {
		if !transferEligible(n, now) {
			continue
		}
		s := transferState(n)
		next := s.next(n.TrafficCheckInterval)
		if !now.Before(next) {
			due = append(due, candidate{n, next, s.Reason == "tester"})
		}
	}
	slices.SortStableFunc(due, func(a, b candidate) int { return a.next.Compare(b.next) })
	var batch []*model.Node
	for _, item := range due {
		if item.isolate && len(batch) > 0 {
			continue
		}
		snapshot := *item.node
		batch = append(batch, &snapshot)
		if item.isolate || len(batch) >= outbound.TransferBatchSize {
			break
		}
	}
	return batch
}

func nextTransfer(n *model.Node, start, now time.Time, result outbound.TransferResult) (nodeTransferState, *eventbus.Event) {
	s := transferState(n)
	s.Retried = s.Reason == "tester" && result.Reason == "tester"
	s.Started, s.LastCheck = start.Unix(), now.Unix()
	s.Reason, s.HTTPStatus = result.Reason, result.HTTPStatus
	kind := eventbus.EventNodeTrafficFailed
	switch s.Reason {
	case "":
		s.Status, s.LastSuccess, s.Failures = "healthy", now.Unix(), 0
		if !s.Notified {
			return s, nil
		}
		s.Notified = false
		kind = eventbus.EventNodeTrafficRecovered
	case "timeout", "connection", "partial":
		s.Failures++
		if s.Failures < n.TrafficFailureThreshold && !s.Notified {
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
	return s, &eventbus.Event{Type: kind, Source: n.Name, Timestamp: now, Data: &eventbus.NodeTrafficData{Tag: s.Tag, Failures: s.Failures, Reason: s.Reason}}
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
	selected := map[string]bool{}
	var tags []string
	var routes []any
	for _, item := range batch {
		tag := item.TrafficProbeTag
		if slices.Contains(tags, tag) {
			continue
		}
		chain := catalog.chain(tag)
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
	watches := make([]context.Context, len(batch))
	for i, n := range batch {
		watch, cancel := WatchNodeHealthEnrollment(ctx, n.Id)
		defer cancel()
		watches[i] = watch
	}
	results := probe(ctx, tags, routes, catalog.DNS)
	current, err := settings.GetXrayConfigTemplate()
	if ctx.Err() != nil || err != nil || current != template {
		return
	}
	for i, item := range batch {
		if watches[i].Err() != nil {
			continue
		}
		result, observed := results[item.TrafficProbeTag]
		if !slices.Contains(tags, item.TrafficProbeTag) {
			result.Reason = "route"
		} else if !observed {
			result.Reason = "tester"
		}
		if err := saveTransfer(watches[i], item, gen, start, result); err != nil && ctx.Err() == nil {
			logger.Warningf("node %d: could not save transfer check: %v", item.Id, err)
		}
	}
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
	if len(transferCatalog(template).chain(tag)) == 0 {
		return common.NewError("trafficProbeTag must name an enabled proxy outbound on the master")
	}
	return nil
}
