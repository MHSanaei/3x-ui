package service

import (
	"errors"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// nodeInboundLinks are the links of one node's inbounds, by the id of either side.
type nodeInboundLinks struct {
	prefix    string
	byInbound map[int]model.NodeInboundLink
	byRemote  map[int]model.NodeInboundLink
}

func loadNodeInboundLinks(db *gorm.DB, nodeID int) (nodeInboundLinks, error) {
	var rows []model.NodeInboundLink
	if err := db.Where("node_id = ?", nodeID).Find(&rows).Error; err != nil {
		return nodeInboundLinks{}, err
	}
	links := nodeInboundLinks{
		prefix:    nodeTagPrefix(&nodeID),
		byInbound: make(map[int]model.NodeInboundLink, len(rows)),
		byRemote:  make(map[int]model.NodeInboundLink, len(rows)),
	}
	for _, row := range rows {
		links.byInbound[row.InboundId] = row
		if row.RemoteId > 0 {
			links.byRemote[row.RemoteId] = row
		}
	}
	return links, nil
}

// nodeTag is the panel's tag the node has for ib; an edit it has not taken leaves it behind ib's own.
func (l nodeInboundLinks) nodeTag(ib *model.Inbound) string {
	if link, ok := l.byInbound[ib.Id]; ok && link.Tag != "" {
		return link.Tag
	}
	return ib.Tag
}

func (l nodeInboundLinks) renaming(ib *model.Inbound) bool { return l.nodeTag(ib) != ib.Tag }

// sameTag compares two tags of the node's inbounds: either side may carry the n<id>- form.
func (l nodeInboundLinks) sameTag(a, b string) bool {
	return strings.TrimPrefix(a, l.prefix) == strings.TrimPrefix(b, l.prefix)
}

// vouches reports that the node's inbound under ib's linked id is still its copy. The id alone is no
// proof: a node that went back to a backup gives the same ids out again.
func (l nodeInboundLinks) vouches(ib *model.Inbound, remote nodeInboundRef) bool {
	link, ok := l.byInbound[ib.Id]
	return ok && link.RemoteId > 0 && link.RemoteId == remote.id &&
		(l.sameTag(remote.tag, link.Tag) || l.sameTag(remote.tag, ib.Tag) || remote.tag == asideTag(remote.id) ||
			remote.nodeMoveListener == listenerOf(ib))
}

// index finds the panel's inbounds by the tag the node has for them. An exact tag wins over the same
// tag in its other n<id>- form.
func (l nodeInboundLinks) index(central []model.Inbound) map[string]*model.Inbound {
	byTag := make(map[string]*model.Inbound, len(central)*2)
	for i := range central {
		tag := l.nodeTag(&central[i])
		if bare, prefixed := strings.CutPrefix(tag, l.prefix); prefixed {
			byTag[bare] = &central[i]
		} else {
			byTag[l.prefix+tag] = &central[i]
		}
	}
	for i := range central {
		byTag[l.nodeTag(&central[i])] = &central[i]
	}
	return byTag
}

// nodeInboundRef is what the node's catalog and its snapshots both say about an inbound.
type nodeInboundRef struct {
	id  int
	tag string
	nodeMoveListener
}

func refOfInbound(ib *model.Inbound) nodeInboundRef {
	return nodeInboundRef{id: ib.Id, tag: ib.Tag, nodeMoveListener: listenerOf(ib)}
}

func refOfOption(ib runtime.RemoteInboundOption) nodeInboundRef {
	return nodeInboundRef{id: ib.Id, tag: ib.Tag, nodeMoveListener: nodeMoveListener{ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)}}
}

func listenerOf(ib *model.Inbound) nodeMoveListener {
	return nodeMoveListener{ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)}
}

// saveNodeInboundLinks stores the links that differ from the known ones. An id belongs to one inbound,
// and one in use again no longer names the deleted inbound that had it.
func saveNodeInboundLinks(tx *gorm.DB, nodeID int, known nodeInboundLinks, reported []model.NodeInboundLink) error {
	var changed []model.NodeInboundLink
	var ids []int
	for _, link := range reported {
		if link.RemoteId > 0 && known.byInbound[link.InboundId] != link {
			changed = append(changed, link)
			ids = append(ids, link.RemoteId)
		}
	}
	for _, batch := range chunkInts(ids, sqlInChunk) {
		if err := tx.Where("node_id = ? AND remote_id IN ?", nodeID, batch).Delete(&model.NodeInboundLink{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ? AND remote_id IN ? AND settled_at > 0", nodeID, batch).
			Delete(&model.NodePendingInboundDelete{}).Error; err != nil {
			return err
		}
	}
	if len(changed) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "inbound_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"node_id", "remote_id", "tag"}),
	}).CreateInBatches(changed, sqliteMaxVars/4).Error
}

// keepNodeInboundTagTx notes the tag an edit is about to take from ib, unless an older one is still
// waiting for the node: the copy is found by it and changed in place.
func keepNodeInboundTagTx(tx *gorm.DB, ib *model.Inbound) error {
	if ib.NodeID == nil {
		return nil
	}
	return tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "inbound_id"}}, DoNothing: true}).
		Create(&model.NodeInboundLink{InboundId: ib.Id, NodeId: *ib.NodeID, Tag: ib.Tag}).Error
}

// nodeHoldsTag reports that the inbound's tag names its copy on the node. Before that a push resolved by
// tag could change an inbound the node runs for itself, or add a second copy; the reconcile goes by id.
func nodeHoldsTag(db *gorm.DB, inboundID int) (bool, error) {
	var ib model.Inbound
	if err := db.Select("id", "tag", "origin_node_guid", "node_delivered_fp").Where("id = ?", inboundID).
		Limit(1).Find(&ib).Error; err != nil || ib.Id == 0 {
		return false, err
	}
	if !ib.KnownToNode() || ib.NodeDeliveredFp == restoredNodeFingerprint {
		return false, nil
	}
	var link model.NodeInboundLink
	if err := db.Where("inbound_id = ?", inboundID).Limit(1).Find(&link).Error; err != nil {
		return false, err
	}
	return link.InboundId == 0 || link.Tag == ib.Tag, nil
}

// linkedOnNode finds the panel inbound a snapshot reports under a tag the panel does not know.
func (l nodeInboundLinks) linkedOnNode(central []model.Inbound, reportedTags map[string]struct{}, reported *model.Inbound) *model.Inbound {
	link, linked := l.byRemote[reported.Id]
	if !linked {
		return nil
	}
	for i := range central {
		c := &central[i]
		if c.Id != link.InboundId {
			continue
		}
		if _, elsewhere := reportedTags[l.nodeTag(c)]; elsewhere {
			return nil
		}
		if l.vouches(c, refOfInbound(reported)) || sharesInboundIdentity(c, reported) {
			return c
		}
	}
	return nil
}

// followNodeRename gives a panel inbound the tag its node now uses, keeping the n<id>- form it had.
// A taken tag leaves the row as it is: the listener still pairs the two.
func followNodeRename(tx *gorm.DB, nodeID int, c *model.Inbound, reportedTag string) (oldTag string, err error) {
	prefix := nodeTagPrefix(&nodeID)
	tag := reportedTag
	if strings.HasPrefix(c.Tag, prefix) && !strings.HasPrefix(tag, prefix) {
		tag = prefix + tag
	}
	var owner model.Inbound
	if err := tx.Select("id").Where("tag = ?", tag).Take(&owner).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	if err := tx.Model(&model.Inbound{}).Where("id = ?", c.Id).Update("tag", tag).Error; err != nil {
		return "", err
	}
	if err := (&NodeService{}).EnsureInboundTagAllowedTx(tx, nodeID, tag); err != nil {
		return "", err
	}
	oldTag, c.Tag = c.Tag, tag
	return oldTag, nil
}

// withInboundTag is the node as the merge that just added tag to its selection leaves it, so the merge
// does not take its own write for a changed scope.
func withInboundTag(n *model.Node, tag string) *model.Node {
	if n == nil || n.InboundSyncMode != "selected" || slices.Contains(n.InboundTags, tag) {
		return n
	}
	grown := *n
	grown.InboundTags = append(slices.Clone(n.InboundTags), tag)
	return &grown
}
