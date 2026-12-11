package service

import (
	"context"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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

// NodePresenceSource fences the online source observed before a lightweight heartbeat.
type NodePresenceSource struct {
	move   NodeMovePollStamp
	online xray.NodeOnlinePoll
}

func (*InboundService) CaptureNodePresenceSource(ctx context.Context, nodeID int) (NodePresenceSource, error) {
	online, exists := currentXrayProcess().CurrentNodeOnlinePresencePoll(nodeID)
	if !exists {
		return NodePresenceSource{}, nil
	}
	end, ok := BeginDatabaseWork()
	if !ok {
		return NodePresenceSource{}, ErrDatabaseRestoring
	}
	defer end()
	move, err := ReadNodeMovePollStamp(ctx, nodeID)
	return NodePresenceSource{move: move, online: online}, err
}

// AllowLegacyNodePresence accepts capability loss only for the binding that was probed.
func (*InboundService) AllowLegacyNodePresence(ctx context.Context, node *model.Node, source NodePresenceSource, guid string) NodePresenceAttempt {
	attempt := NodePresenceAttempt{Phase: "legacy_scope", Outcome: xray.PresenceLegacyNoFence}
	if source.move.nodeID == 0 {
		return attempt
	}
	err := submitNodePresence(ctx, source.move.nodeID, source.online.Generation(), &attempt, "legacy_", func() error {
		return readNodeSnapshot(database.GetDB().WithContext(ctx), func(db *gorm.DB) error {
			_, err := validatePresenceSource(db, node, source.move, guid)
			return err
		})
	}, func() xray.NodePresenceOutcome {
		return source.online.AllowLegacy(currentXrayProcess())
	})
	attempt.ClassifyContextError(err)
	return attempt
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

type preparedNodePresence struct {
	tree, active map[string][]string
	times        map[string]time.Time
	clients      map[int]string
	aliases      map[string]string
	self         string
	total        int
	partial      bool
}

// PublishNodePresence prepares membership outside the writer and fences the prepared evidence before publishing.
func (*InboundService) PublishNodePresence(ctx context.Context, sampled *model.Node, poll NodePresencePoll, guid string, report *xray.NodeOnlineReport, sent time.Time) (NodePresenceAttempt, error) {
	attempt := NodePresenceAttempt{Phase: "prepare", Outcome: "db_read"}
	if report != nil {
		attempt.Hosts = len(report.Hosts)
		if host, ok := report.Hosts[guid]; ok && host.AgeMs >= 0 && host.AgeMs < xray.NodeOnlineMaxAge.Milliseconds() {
			attempt.SampleAt = sent.Add(-time.Duration(host.AgeMs) * time.Millisecond)
		}
		if time.Since(sent) >= xray.NodeOnlineMaxAge {
			attempt.Outcome = xray.PresenceExpired
			return attempt, context.DeadlineExceeded
		}
	}
	err := prepareAndPublishNodePresence(ctx, sampled, poll, guid, report, sent, &attempt)
	if presenceScopeChanged(err) {
		poll.online.Fail(currentXrayProcess(), "unavailable")
	}
	if attempt.Outcome == xray.PresenceUnavailable && report != nil {
		if host, ok := report.Hosts[guid]; ok && (host.AgeMs >= xray.NodeOnlineMaxAge.Milliseconds() || !attempt.SampleAt.IsZero()) {
			attempt.Outcome = xray.PresenceExpired
		}
	}
	if errors.Is(err, context.DeadlineExceeded) && !attempt.SampleAt.IsZero() && time.Since(attempt.SampleAt) >= xray.NodeOnlineMaxAge {
		attempt.Outcome = xray.PresenceExpired
	}
	attempt.ClassifyContextError(err)
	return attempt, err
}

func readPresencePanelGuid(db *gorm.DB) (string, error) {
	// Use the panel GUID fallback without writing from the read-only poll.
	var panel model.Setting
	err := db.Select("value").Where("key = ?", "panelGuid").Take(&panel).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return defaultValueMap["panelGuid"], nil
	case err != nil:
		return "", err
	default:
		return panel.Value, nil
	}
}

func prepareAndPublishNodePresence(ctx context.Context, sampled *model.Node, poll NodePresencePoll, guid string, report *xray.NodeOnlineReport, sent time.Time, attempt *NodePresenceAttempt) error {
	start := time.Now()
	end, ok := BeginDatabaseWork()
	if !ok {
		return ErrDatabaseRestoring
	}
	defer end()
	var prepared preparedNodePresence
	if report != nil {
		if guid == "" {
			return errStaleNodePresence
		}
		err := readNodeSnapshot(database.GetDB().WithContext(ctx), func(db *gorm.DB) error {
			node, err := validatePresenceScope(db, sampled, poll, guid)
			if err != nil {
				return err
			}
			masterGuid, err := readPresencePanelGuid(db)
			if err != nil {
				return err
			}
			fences, err := readNodeMoveFences(db, node.Id)
			if err != nil {
				return err
			}
			self, err := effectiveNodeKeyWithDB(db, &node, masterGuid)
			if err != nil {
				return err
			}
			prepared, err = validatedPresence(db, &node, self, poll.scope, fences, report, sent)
			return err
		})
		attempt.Prepare = time.Since(start)
		if err != nil {
			return err
		}
		attempt.Matched = len(prepared.clients)
	}
	var process *xray.Process
	return submitNodePresence(ctx, sampled.Id, poll.online.Generation(), attempt, "", func() error {
		process = currentXrayProcess()
		return readNodeSnapshot(database.GetDB().WithContext(ctx), func(db *gorm.DB) error {
			node, err := validatePresenceScope(db, sampled, poll, guid)
			if err != nil || report == nil {
				return err
			}
			masterGuid, err := readPresencePanelGuid(db)
			if err != nil {
				return err
			}
			self, err := effectiveNodeKeyWithDB(db, &node, masterGuid)
			if err != nil {
				return err
			}
			if self != prepared.self {
				return errStaleNodePresence
			}
			var currentAliases map[string]string
			if mgr := runtime.GetManager(); mgr != nil {
				currentAliases = mgr.NodeOnlineTagAliases(&node)
			}
			if !maps.Equal(currentAliases, prepared.aliases) {
				return errStaleNodePresence
			}
			return recheckPresenceClients(db, prepared.clients)
		})
	}, func() xray.NodePresenceOutcome {
		if report == nil {
			return poll.online.AllowLegacy(process)
		}
		return poll.online.PublishPresence(process, prepared.tree, prepared.active, prepared.self, prepared.total, sent, prepared.times, prepared.partial)
	})
}

// submitNodePresence measures the same writer and cancellation boundaries for
// both a presence publication and a transition to the legacy source.
func submitNodePresence(ctx context.Context, nodeID int, generation uint64, attempt *NodePresenceAttempt, prefix string, recheck func() error, publish func() xray.NodePresenceOutcome) error {
	waitPhase := prefix + "writer_wait"
	attempt.Phase, attempt.Outcome = waitPhase, "writer_rejected"
	queuedAt := time.Now()
	err := submitTrafficWritePresenceContext(ctx, nodeID, generation, func() error {
		attempt.WriterWait = time.Since(queuedAt)
		attempt.Phase, attempt.Outcome = prefix+"recheck", "db_read"
		recheckAt := time.Now()
		err := recheck()
		attempt.Recheck = time.Since(recheckAt)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		attempt.Phase = prefix + "publish"
		publishAt := time.Now()
		attempt.Outcome = publish()
		attempt.Publish = time.Since(publishAt)
		return nil
	})
	if errors.Is(err, errPresenceWriteSuperseded) {
		attempt.WriterWait = time.Since(queuedAt)
		attempt.Phase, attempt.Outcome = prefix+"publish", xray.PresenceSuperseded
		return nil
	}
	// A request canceled before it runs cannot update the attempt after submission returns.
	if attempt.Phase == waitPhase {
		attempt.WriterWait = time.Since(queuedAt)
	}
	return err
}

func presenceScopeChanged(err error) bool {
	return errors.Is(err, errStaleNodePresence) || errors.Is(err, ErrIneligibleNodeSnapshot) || errors.Is(err, gorm.ErrRecordNotFound)
}

func validatePresenceScope(db *gorm.DB, sampled *model.Node, poll NodePresencePoll, guid string) (model.Node, error) {
	node, err := validatePresenceSource(db, sampled, poll.move, guid)
	if err != nil {
		return node, err
	}
	scope, err := readPresenceInbounds(db, node.Id)
	if err != nil {
		return node, err
	}
	if !slices.Equal(scope, poll.scope) {
		return node, errStaleNodePresence
	}
	for _, ib := range scope {
		if !trustedPresenceRevision(ib.SnapshotRevision) || !trustedPresenceRevision(ib.MembershipRevision) {
			return node, errStaleNodePresence
		}
	}
	return node, nil
}

func validatePresenceSource(db *gorm.DB, sampled *model.Node, stamp NodeMovePollStamp, guid string) (model.Node, error) {
	node, err := loadNodeMergeScope(db, sampled.Id, sampled)
	if err != nil {
		return node, err
	}
	current, err := readNodeMovePollStamp(db, node.Id)
	if err != nil {
		return node, err
	}
	if current.nodeID != stamp.nodeID || current.generation != stamp.generation || !slices.Equal(current.jobs, stamp.jobs) || guid != node.Guid {
		return node, errStaleNodePresence
	}
	return node, nil
}

type presenceClientRevision struct {
	ID                      int
	Email, SnapshotRevision string
}

func recheckPresenceClients(db *gorm.DB, expected map[int]string) error {
	for _, ids := range chunkInts(slices.Collect(maps.Keys(expected)), sqlInChunk) {
		var rows []presenceClientRevision
		if err := db.Table("clients").Select("id, snapshot_revision").Where("id IN ?", ids).Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) != len(ids) {
			return errStaleNodePresence
		}
		for _, row := range rows {
			if expected[row.ID] != row.SnapshotRevision {
				return errStaleNodePresence
			}
		}
	}
	return nil
}

func trustedPresenceRevision(s string) bool {
	var token [16]byte
	if len(s) != 2*len(token) {
		return false
	}
	_, err := hex.Decode(token[:], []byte(s))
	return err == nil
}

func validatedPresence(db *gorm.DB, node *model.Node, self string, scope []nodePresenceInbound, fences nodeMoveFences, report *xray.NodeOnlineReport, sent time.Time) (preparedNodePresence, error) {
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
	prepared := preparedNodePresence{
		tree: make(map[string][]string), active: make(map[string][]string), times: make(map[string]time.Time),
		clients: make(map[int]string), aliases: aliases, self: self,
	}
	tree, active, times := prepared.tree, prepared.active, prepared.times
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
			prepared.partial = moving || gap
		}
		if host.Emails == nil {
			continue
		}
		emails := uniqueNonEmptyStrings(host.Emails)
		if key == self {
			prepared.total = len(emails)
		}
		tree[key] = []string{}
		if len(ids[key]) == 0 {
			continue
		}
		queryEmails := emails
		if db.Name() == database.DialectPostgres {
			queryEmails = filterPostgresText(emails)
		}
		for _, batch := range chunkStrings(queryEmails, sqlInChunk) {
			var attached []presenceClientRevision
			query := db.Table("clients c").Select("c.id, c.email, c.snapshot_revision").
				Where("c.email IN ?", batch).
				Where("EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = c.id AND ci.inbound_id IN ?)", ids[key])
			if len(fencedIDs) != 0 {
				query = query.Where("NOT EXISTS (SELECT 1 FROM client_inbounds moving WHERE moving.client_id = c.id AND moving.inbound_id IN ?)", fencedIDs)
			}
			if err := query.Scan(&attached).Error; err != nil {
				return preparedNodePresence{}, err
			}
			for _, row := range attached {
				if !trustedPresenceRevision(row.SnapshotRevision) {
					return preparedNodePresence{}, errStaleNodePresence
				}
				prepared.clients[row.ID] = row.SnapshotRevision
				tree[key] = append(tree[key], row.Email)
			}
		}
	}
	return prepared, nil
}

func filterPostgresText(items []string) []string {
	var filtered []string
	for i, s := range items {
		if strings.IndexByte(s, 0) >= 0 || !utf8.ValidString(s) {
			if filtered == nil {
				filtered = make([]string, i, len(items))
				copy(filtered, items[:i])
			}
			continue
		}
		if filtered != nil {
			filtered = append(filtered, s)
		}
	}
	if filtered == nil {
		return items
	}
	return filtered
}
