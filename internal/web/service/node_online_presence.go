package service

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

var errStaleNodePresence = errors.New("node presence scope changed")

type nodePresenceInbound struct {
	ID                                                        int
	Port                                                      int
	Protocol                                                  model.Protocol
	Listen                                                    string
	Tag, OriginNodeGuid, SnapshotRevision, MembershipRevision string
}

type NodePresencePoll struct {
	move   NodeMovePollStamp
	scope  []nodePresenceInbound
	online xray.NodeOnlinePoll
}

func (*InboundService) HeartbeatOnlineReport(guid string, now time.Time) xray.NodeOnlineReport {
	return currentXrayProcess().NodeOnlineReport(guid, now, onlineGracePeriodMs)
}

func readPresenceInbounds(db *gorm.DB, nodeID int) ([]nodePresenceInbound, error) {
	var rows []nodePresenceInbound
	err := db.Table("inbounds ib").
		Select("ib.id, ib.tag, ib.port, ib.protocol, ib.listen, ib.origin_node_guid, ib.snapshot_revision, COALESCE(m.revision, '') AS membership_revision").
		Joins("LEFT JOIN inbound_membership_revisions m ON m.inbound_id = ib.id").
		Where("ib.node_id = ?", nodeID).Order("ib.id").Scan(&rows).Error
	return rows, err
}

func (*InboundService) BeginNodePresencePoll(ctx context.Context, nodeID int) (NodePresencePoll, error) {
	end, ok := BeginDatabaseWork()
	if !ok {
		return NodePresencePoll{}, ErrDatabaseRestoring
	}
	defer end()
	poll := NodePresencePoll{online: currentXrayProcess().BeginNodeOnlinePresencePoll(nodeID)}
	err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(tx *gorm.DB) error {
		var err error
		poll.move, err = readNodeMovePollStamp(tx, nodeID)
		if err != nil {
			return err
		}
		poll.scope, err = readPresenceInbounds(tx, nodeID)
		return err
	})
	return poll, err
}

// PublishNodePresence serializes only the final scope check and publication with local writes.
func (*InboundService) PublishNodePresence(ctx context.Context, sampled *model.Node, poll NodePresencePoll, guid string, report *xray.NodeOnlineReport, sent time.Time) error {
	err := submitTrafficWriteContext(ctx, func() error {
		process := currentXrayProcess()
		var tree, active map[string][]string
		var times map[string]time.Time
		var self string
		var total int
		var partial bool
		var masterGuid string
		if report != nil {
			var err error
			masterGuid, err = (&SettingService{}).GetPanelGuid()
			if err != nil {
				return err
			}
		}
		err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(db *gorm.DB) error {
			node, err := loadNodeMergeScope(db, sampled.Id, sampled)
			if err != nil {
				return err
			}
			current, err := readNodeMovePollStamp(db, node.Id)
			if err != nil {
				return err
			}
			if current.nodeID != poll.move.nodeID || current.generation != poll.move.generation || !slices.Equal(current.jobs, poll.move.jobs) {
				return errStaleNodePresence
			}
			if report == nil {
				return nil
			}
			if guid == "" || guid != node.Guid || time.Since(sent) >= xray.NodeOnlineMaxAge {
				return errStaleNodePresence
			}
			scope, err := readPresenceInbounds(db, node.Id)
			if err != nil {
				return err
			}
			if !slices.Equal(scope, poll.scope) {
				return errStaleNodePresence
			}
			for _, ib := range scope {
				if !trustedPresenceRevision(ib.SnapshotRevision) || !trustedPresenceRevision(ib.MembershipRevision) {
					return errStaleNodePresence
				}
			}
			fences, err := readNodeMoveFences(db, node.Id)
			if err != nil {
				return err
			}
			self, err = effectiveNodeKeyWithDB(db, &node, masterGuid)
			if err != nil {
				return err
			}
			tree, active, times, total, partial, err = validatedPresence(db, &node, self, scope, fences, report, sent)
			return err
		})
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if report == nil {
			poll.online.AllowLegacy(process)
		} else {
			poll.online.PublishPresence(process, tree, active, self, total, sent, times, partial)
		}
		return nil
	}, true)
	if err != nil && report != nil {
		poll.online.Fail(currentXrayProcess(), "unavailable")
	}
	return err
}

func trustedPresenceRevision(s string) bool {
	var token [16]byte
	if len(s) != 2*len(token) {
		return false
	}
	_, err := hex.Decode(token[:], []byte(s))
	return err == nil
}

func validatedPresence(db *gorm.DB, node *model.Node, self string, scope []nodePresenceInbound, fences nodeMoveFences, report *xray.NodeOnlineReport, sent time.Time) (
	tree, active map[string][]string, times map[string]time.Time, total int, partial bool, err error,
) {
	ids := make(map[string][]int)
	tags := make(map[string]map[string]string)
	prefix := nodeTagPrefix(&node.Id)
	skip := unmanagedTagPredicate(node)
	moving := false
	var aliases map[string]string
	if mgr := runtime.GetManager(); mgr != nil {
		aliases = mgr.NodeOnlineTagAliases(node)
	}
	for _, ib := range scope {
		if skip(ib.Tag) {
			continue
		}
		if _, fenced := fences.inbounds[ib.ID]; fenced || fences.protects(ib.Tag, ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)) {
			moving = true
			continue
		}
		key := ib.OriginNodeGuid
		if key == "" || key == node.Guid {
			key = self
		}
		ids[key] = append(ids[key], ib.ID)
		if tags[key] == nil {
			tags[key] = make(map[string]string)
		}
		tags[key][ib.Tag] = ib.Tag
		tags[key][strings.TrimPrefix(ib.Tag, prefix)] = ib.Tag
		if alias := aliases[ib.Tag]; alias != "" {
			tags[key][alias] = ib.Tag
		}
	}
	tree, active, times = make(map[string][]string), make(map[string][]string), make(map[string]time.Time)
	fencedIDs := slices.Collect(maps.Keys(fences.inbounds))
	for guid, host := range report.Hosts {
		key := guid
		if guid == node.Guid {
			key = self
		} else if guid == self || len(ids[key]) == 0 {
			continue
		}
		if host.AgeMs < 0 || host.AgeMs >= xray.NodeOnlineMaxAge.Milliseconds() {
			continue
		}
		at := sent.Add(-time.Duration(host.AgeMs) * time.Millisecond)
		if time.Since(at) >= xray.NodeOnlineMaxAge {
			continue
		}
		times[key] = at
		if host.Coverage {
			active[key] = nil
		}
		if host.Active != nil {
			active[key] = []string{}
		}
		seenTags := make(map[string]struct{}, len(host.Active))
		gap := key == self && (host.Emails == nil || host.Active == nil)
		for _, tag := range host.Active {
			central := tags[key][tag]
			if central == "" && tag != xray.PartialInboundActivityTag && skip(tag) {
				continue
			}
			if central == "" {
				gap = true
				continue
			}
			if _, seen := seenTags[central]; !seen {
				active[key] = append(active[key], central)
				seenTags[central] = struct{}{}
			}
		}
		if gap || moving {
			active[key] = append(active[key], xray.PartialInboundActivityTag)
		}
		if key == self {
			partial = moving || gap
		}
		if host.Emails == nil {
			continue
		}
		emails := uniqueNonEmptyStrings(host.Emails)
		if key == self {
			total = len(emails)
		}
		tree[key] = []string{}
		if len(ids[key]) == 0 {
			continue
		}
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var attached []string
			query := db.Table("clients c").Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
				Where("ci.inbound_id IN ? AND c.email IN ?", ids[key], batch)
			if len(fencedIDs) != 0 {
				query = query.Where("NOT EXISTS (SELECT 1 FROM client_inbounds moving WHERE moving.client_id = c.id AND moving.inbound_id IN ?)", fencedIDs)
			}
			if err := query.Distinct().Pluck("c.email", &attached).Error; err != nil {
				return nil, nil, nil, 0, false, err
			}
			tree[key] = append(tree[key], attached...)
		}
	}
	return tree, active, times, total, partial, nil
}
