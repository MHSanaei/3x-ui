package service

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
)

// Observations live only on the master. An operator explicitly binds each
// check to a proxy tag: the node's management outbound may be entirely different.
type nodeTrafficWatch struct {
	node     *model.Node
	check    NodeTrafficCheck
	next     time.Time
	notified bool
}

type nodeTrafficRegistry struct {
	sync.Mutex
	generation uint64
	watches    map[int]*nodeTrafficWatch
}

var nodeTraffic nodeTrafficRegistry

func transferEligible(n *model.Node, now time.Time) bool {
	if n == nil || !n.Enable || n.Transitive || n.TrafficCheckInterval <= 0 || n.Status != "online" || n.TrafficProbeTag == "" {
		return false
	}
	age := now.Sub(time.Unix(n.LastHeartbeat, 0))
	return age >= 0 && age < nodeTelemetryFreshness
}

func (w *nodeTrafficWatch) matches(n *model.Node) bool {
	return w != nil && runtime.SameNodeEnrollment(w.node, n) && w.node.Guid == n.Guid &&
		w.node.TrafficCheckInterval == n.TrafficCheckInterval && w.node.TrafficFailureThreshold == n.TrafficFailureThreshold &&
		w.node.TrafficProbeTag == n.TrafficProbeTag
}

func nodeTrafficStatus(n *model.Node, now time.Time) *NodeTrafficCheck {
	return nodeTraffic.status(n, now, database.ConnectionGeneration())
}

func (r *nodeTrafficRegistry) status(n *model.Node, now time.Time, gen uint64) *NodeTrafficCheck {
	if !n.Enable || n.Transitive || n.TrafficCheckInterval == 0 {
		return nil
	}
	r.Lock()
	defer r.Unlock()
	w := r.watches[n.Id]
	if r.generation != gen || !transferEligible(n, now) || !w.matches(n) || now.After(w.next.Add(nodeTelemetryFreshness)) {
		return &NodeTrafficCheck{Tag: n.TrafficProbeTag, Status: "unknown"}
	}
	result := w.check
	return &result
}

// Reconcile even during a running batch. A lost heartbeat invalidates in-flight
// checks and any preceding failure streak, so downtime has only one alarm.
func NodeTransferChecksDue(nodes map[int]*model.Node) bool {
	return nodeTraffic.reconcile(nodes, time.Now(), database.ConnectionGeneration())
}

func (r *nodeTrafficRegistry) reconcile(nodes map[int]*model.Node, now time.Time, gen uint64) bool {
	r.Lock()
	defer r.Unlock()
	if r.watches == nil || r.generation != gen {
		r.watches = make(map[int]*nodeTrafficWatch)
		r.generation = gen
	}
	for id, w := range r.watches {
		if !transferEligible(nodes[id], now) || !w.matches(nodes[id]) {
			delete(r.watches, id)
		}
	}
	due := false
	for id, n := range nodes {
		if !transferEligible(n, now) {
			continue
		}
		w := r.watches[id]
		if w == nil {
			w = &nodeTrafficWatch{node: n, check: NodeTrafficCheck{Tag: n.TrafficProbeTag, Status: "unknown"}}
			r.watches[id] = w
		}
		if !now.Before(w.next) {
			due = true
		}
	}
	return due
}

func (r *nodeTrafficRegistry) due(now time.Time) []*nodeTrafficWatch {
	r.Lock()
	defer r.Unlock()
	var batch []*nodeTrafficWatch
	for _, w := range r.watches {
		if !now.Before(w.next) {
			batch = append(batch, w)
		}
	}
	// Oldest first keeps a large fleet moving even when a batch times out.
	slices.SortFunc(batch, func(a, b *nodeTrafficWatch) int { return a.next.Compare(b.next) })
	return batch[:min(len(batch), outbound.TransferBatchSize)]
}

func (r *nodeTrafficRegistry) record(w *nodeTrafficWatch, n *model.Node, start, now time.Time, passed, observed bool) *eventbus.Event {
	r.Lock()
	defer r.Unlock()
	if r.watches[w.node.Id] != w {
		return nil
	}
	if !transferEligible(n, now) || !w.matches(n) {
		delete(r.watches, w.node.Id)
		return nil
	}
	p := &w.check
	w.next = start.Add(time.Duration(n.TrafficCheckInterval) * time.Second)
	if !observed {
		p.Status, p.Failures = "unknown", 0
		return nil
	}
	p.LastCheck = now.Unix()
	kind := eventbus.EventNodeTrafficFailed
	if passed {
		p.Status, p.LastSuccess, p.Failures = "healthy", now.Unix(), 0
		if !w.notified {
			return nil
		}
		w.notified = false
		kind = eventbus.EventNodeTrafficRecovered
	} else {
		p.Failures++
		if p.Failures < n.TrafficFailureThreshold {
			p.Status = "pending"
			return nil
		}
		p.Status = "failed"
		if w.notified {
			return nil
		}
		w.notified = true
	}
	return &eventbus.Event{Type: kind, Source: n.Name, Timestamp: now, Data: &eventbus.NodeTrafficData{Tag: p.Tag, Failures: p.Failures}}
}

// RunNodeTransferChecks runs off the polling and accounting lanes. A changed
// template or an edited/disabled node cannot inherit an old probe's result.
func RunNodeTransferChecks(ctx context.Context) {
	runNodeTransferChecks(ctx, outbound.ProbeTransfers)
}

func runNodeTransferChecks(ctx context.Context, probe func(context.Context, []string, []any, json_util.RawMessage) map[string]bool) {
	start := time.Now()
	batch := nodeTraffic.due(start)
	if len(batch) == 0 {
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
		tag := item.node.TrafficProbeTag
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
	results := probe(ctx, tags, routes, catalog.DNS)
	current, err := settings.GetXrayConfigTemplate()
	if ctx.Err() != nil || err != nil || current != template {
		return
	}
	for _, item := range batch {
		if ctx.Err() != nil {
			return
		}
		n, err := new(NodeService).GetById(item.node.Id)
		if err != nil {
			continue
		}
		passed, observed := results[item.node.TrafficProbeTag]
		if e := nodeTraffic.record(item, n, start, time.Now(), passed, observed); e != nil && eventBus != nil {
			eventBus.Publish(*e)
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
