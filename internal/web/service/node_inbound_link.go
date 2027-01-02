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
	db        *gorm.DB
	node      model.Node
	prefix    string
	byInbound map[int]model.NodeInboundLink
	byRemote  map[int]model.NodeInboundLink
	// ownKey is what an inbound of the node itself is stored under.
	ownKey string
}

func loadNodeInboundLinks(db *gorm.DB, nodeID int) (nodeInboundLinks, error) {
	var rows []model.NodeInboundLink
	if err := db.Where("node_id = ?", nodeID).Find(&rows).Error; err != nil {
		return nodeInboundLinks{}, err
	}
	links := nodeInboundLinks{
		db:        db,
		node:      model.Node{Id: nodeID},
		prefix:    model.NodeTagPrefix(nodeID),
		byInbound: make(map[int]model.NodeInboundLink, len(rows)),
		byRemote:  make(map[int]model.NodeInboundLink, len(rows)),
	}
	for _, row := range rows {
		links.byInbound[row.InboundId] = row
		if row.RemoteId > 0 {
			links.byRemote[row.RemoteId] = row
		}
	}
	if err := db.Model(&model.Node{}).Select("guid").Where("id = ?", nodeID).Limit(1).Scan(&links.node.Guid).Error; err != nil {
		return links, err
	}
	var panelGuid string
	if err := db.Model(&model.Setting{}).Select("value").Where("key = ?", "panelGuid").Limit(1).Scan(&panelGuid).Error; err != nil {
		return links, err
	}
	var err error
	links.ownKey, err = effectiveNodeKeyWithDB(db, &links.node, panelGuid)
	return links, err
}

// to is the link to a copy the node has under remoteID, 0 while it is not known, as of mark. tag is the panel's.
func (l nodeInboundLinks) to(inboundID, remoteID int, remoteTag, tag string, mark model.ConfigMark) model.NodeInboundLink {
	return model.NodeInboundLink{
		InboundId: inboundID, NodeId: l.node.Id, RemoteId: remoteID, RemoteTag: remoteTag, Tag: tag,
		IdHolds: remoteID > 0 && mark.KeepsIDs(),
	}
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

// elsewhere reports that an inbound the node lists with origin cannot be ib: one of the two runs on the node
// itself, the other on a server below it. An older build could store node:<id> for either.
func (l nodeInboundLinks) elsewhere(ib *model.Inbound, origin string) bool {
	if key := model.SyntheticNodeGuid(l.node.Id); ib.OriginNodeGuid == key && l.ownKey != key {
		return false
	}
	_, possible := runtime.SameNodeServer(&l.node, ib.OriginNodeGuid, origin)
	return origin != "" && !possible
}

// names reports that the node lists the copy of link's inbound under id: whatever changed about it, the server
// it runs on included, it is the same one.
func names(link model.NodeInboundLink, id int, tag string) bool {
	return link.RemoteId > 0 && link.RemoteId == id && (link.IdHolds || link.RemoteTag == tag)
}

// vouches reports that the node's inbound under ib's linked id is still its copy. Unless the id holds it is no
// proof alone: a node that went back to a backup gives the same ids out again.
func (l nodeInboundLinks) vouches(ib *model.Inbound, remote nodeInboundRef) bool {
	link, ok := l.byInbound[ib.Id]
	if ok && names(link, remote.id, remote.tag) {
		return true
	}
	return ok && link.RemoteId > 0 && link.RemoteId == remote.id && !l.elsewhere(ib, remote.origin) &&
		(l.sameTag(remote.tag, link.Tag) || l.sameTag(remote.tag, ib.Tag) || remote.tag == asideTag(remote.id) ||
			remote.nodeMoveListener == listenerOf(ib))
}

// moved reports that the node gave the copy of ib another tag. The old one may be an inbound of its own now.
func (l nodeInboundLinks) moved(ib, reported *model.Inbound) bool {
	if l.elsewhere(ib, reported.OriginNodeGuid) || reported.Settings == "" {
		return false
	}
	var whole model.Inbound
	err := l.db.Select("protocol", "settings", "stream_settings").Where("id = ?", ib.Id).Take(&whole).Error
	return err == nil && sharesInboundIdentity(&whole, reported)
}

// pair finds the panel's inbound behind each one a snapshot reports: by its id there, then by its tag there
// and its server. n<id>-x is pushed as x, so only what is left is matched the way older builds did.
func (l nodeInboundLinks) pair(central []model.Inbound, reported []*model.Inbound) map[string]*model.Inbound {
	byTag := make(map[string][]*model.Inbound, len(central))
	for i := range central {
		tag := l.nodeTag(&central[i])
		byTag[tag] = append(byTag[tag], &central[i])
	}
	pairs := make(map[string]*model.Inbound, len(reported))
	taken := make(map[int]struct{}, len(reported))
	byID := make(map[int]*model.Inbound, len(central))
	for i := range central {
		byID[central[i].Id] = &central[i]
	}
	for _, ib := range reported {
		if ib == nil {
			continue
		}
		link, linked := l.byRemote[ib.Id]
		if c := byID[link.InboundId]; linked && c != nil && (names(link, ib.Id, ib.Tag) || l.moved(c, ib)) {
			pairs[ib.Tag], taken[c.Id] = c, struct{}{}
		}
	}
	for _, panelTag := range []func(tag, bare string) string{
		func(tag, bare string) string {
			if tag != bare {
				return ""
			}
			return tag
		},
		func(tag, _ string) string { return l.prefix + tag },
		func(tag, _ string) string { return tag },
		func(_, bare string) string { return bare },
	} {
		for _, ib := range reported {
			if ib == nil || pairs[ib.Tag] != nil {
				continue
			}
			for _, c := range byTag[panelTag(ib.Tag, strings.TrimPrefix(ib.Tag, l.prefix))] {
				if _, used := taken[c.Id]; !used && !l.elsewhere(c, ib.OriginNodeGuid) {
					pairs[ib.Tag], taken[c.Id] = c, struct{}{}
					break
				}
			}
		}
	}
	return pairs
}

// nodeInboundRef is what the node's catalog and its snapshots both say about an inbound.
type nodeInboundRef struct {
	id  int
	tag string
	// origin is empty while the node has not told which server the inbound runs on.
	origin string
	nodeMoveListener
}

func refOfInbound(ib *model.Inbound) nodeInboundRef {
	return nodeInboundRef{id: ib.Id, tag: ib.Tag, origin: ib.OriginNodeGuid, nodeMoveListener: listenerOf(ib)}
}

func refOfOption(ib runtime.RemoteInboundOption) nodeInboundRef {
	return nodeInboundRef{id: ib.Id, tag: ib.Tag, origin: ib.OriginNodeGuid, nodeMoveListener: nodeMoveListener{ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)}}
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
		if known.byInbound[link.InboundId] == link {
			continue
		}
		changed = append(changed, link)
		if link.RemoteId > 0 {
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
		DoUpdates: clause.AssignmentColumns([]string{"node_id", "remote_id", "remote_tag", "tag", "id_holds"}),
	}).CreateInBatches(changed, sqliteMaxVars/6).Error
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

// unselectUntakenTagTx takes the tag ib gives up out of its node's selection again if the node never had an
// inbound of the panel under it: an inbound of the node's own with that tag would be taken over otherwise.
func unselectUntakenTagTx(tx *gorm.DB, ib *model.Inbound) error {
	if ib.NodeID == nil {
		return nil
	}
	// Older builds deleted a node and left its inbounds; one that is gone has nothing selected.
	var node model.Node
	if err := tx.Select("id", "guid", "inbound_sync_mode", "inbound_tags").Limit(1).Find(&node, *ib.NodeID).Error; err != nil {
		return err
	}
	tag := node.TagThere(ib.Tag)
	if node.InboundSyncMode != "selected" || !slices.Contains(node.InboundTags, tag) {
		return nil
	}
	links, err := loadNodeInboundLinks(tx, node.Id)
	if err != nil {
		return err
	}
	_, linked := links.byInbound[ib.Id]
	inUse := !linked && ib.KnownToNode()
	for _, link := range links.byInbound {
		// The link of one the node never confirmed only says what the panel called it.
		called := node.TagThere(link.Tag) == tag && (link.InboundId != ib.Id || ib.KnownToNode())
		inUse = inUse || called || link.RemoteTag == tag
	}
	var others int64
	if err := tx.Model(&model.Inbound{}).Where("node_id = ? AND id <> ? AND tag IN ?", node.Id, ib.Id, []string{tag, links.prefix + tag}).
		Count(&others).Error; err != nil {
		return err
	}
	if inUse || others > 0 {
		return nil
	}
	node.InboundTags = slices.DeleteFunc(node.InboundTags, func(selected string) bool { return selected == tag })
	return tx.Model(&node).Select("InboundTags").Updates(&node).Error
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
func (l nodeInboundLinks) linkedOnNode(central []model.Inbound, paired map[int]struct{}, reported *model.Inbound) *model.Inbound {
	link, linked := l.byRemote[reported.Id]
	if !linked {
		return nil
	}
	for i := range central {
		c := &central[i]
		if c.Id != link.InboundId {
			continue
		}
		if _, reportedToo := paired[c.Id]; reportedToo {
			return nil
		}
		if l.vouches(c, refOfInbound(reported)) || !l.elsewhere(c, reported.OriginNodeGuid) && sharesInboundIdentity(c, reported) {
			return c
		}
	}
	return nil
}

// misnames reports that c needs the tag that follows from the node's: the node renamed it together with its
// listener, or an older build stored an n<id>- tag of the node as if this panel had made it.
func (l nodeInboundLinks) misnames(c, reported *model.Inbound, reportedTags map[string]struct{}) bool {
	if !l.sameTag(c.Tag, reported.Tag) {
		return listenerOf(c) != listenerOf(reported)
	}
	bare, prefixed := strings.CutPrefix(reported.Tag, l.prefix)
	_, ambiguous := reportedTags[bare]
	return prefixed && c.Tag != l.prefix+reported.Tag && (ambiguous || l.node.ServerBelow(reported.OriginNodeGuid) != "")
}

// followNodeRename gives a panel inbound the tag its node now uses, keeping the n<id>- form it had.
// A taken tag leaves the row as it is: the listener still pairs the two.
func followNodeRename(tx *gorm.DB, nodeID int, c *model.Inbound, reportedTag string) (oldTag string, err error) {
	prefix := model.NodeTagPrefix(nodeID)
	tag := reportedTag
	if strings.HasPrefix(c.Tag, prefix) || strings.HasPrefix(tag, prefix) {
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
	if n == nil {
		return n
	}
	tag = n.TagThere(tag)
	if n.InboundSyncMode != "selected" || slices.Contains(n.InboundTags, tag) {
		return n
	}
	grown := *n
	grown.InboundTags = append(slices.Clone(n.InboundTags), tag)
	return &grown
}

// syncNodeFallbackParents reconciles read-only fallback parent links reported by
// the node without writing master-owned inbound_fallbacks rows (#7952).
func syncNodeFallbackParents(
	tx *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot, tagToCentral map[string]*model.Inbound,
	links nodeInboundLinks, central []model.Inbound, swept map[int]struct{}, degraded map[int]string,
	fences nodeMoveFences, dirty bool,
) (bool, error) {
	if dirty {
		return false, nil
	}
	surviving := make(map[int]struct{}, len(central))
	for i := range central {
		if _, gone := swept[central[i].Id]; !gone {
			surviving[central[i].Id] = struct{}{}
		}
	}
	remoteToCentral := make(map[int]int, len(links.byRemote)+len(snap.Inbounds))
	for remoteID, link := range links.byRemote {
		if _, ok := surviving[link.InboundId]; ok && remoteID > 0 {
			remoteToCentral[remoteID] = link.InboundId
		}
	}
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil || snapIb.Id <= 0 {
			continue
		}
		if c := tagToCentral[snapIb.Tag]; c != nil {
			remoteToCentral[snapIb.Id] = c.Id
		}
	}

	observed := make(map[int]struct{}, len(snap.Inbounds))
	desired := make(map[int]model.NodeInboundFallbackParent)
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		c := tagToCentral[snapIb.Tag]
		if c == nil || fences.protectsInbound(c) {
			continue
		}
		if _, skip := degraded[c.Id]; skip {
			continue
		}
		observed[c.Id] = struct{}{}
		if snapIb.FallbackParent == nil || snapIb.FallbackParent.MasterId <= 0 {
			continue
		}
		masterID := remoteToCentral[snapIb.FallbackParent.MasterId]
		if masterID > 0 && masterID != c.Id {
			desired[c.Id] = model.NodeInboundFallbackParent{
				ChildId:  c.Id,
				NodeId:   nodeID,
				MasterId: masterID,
				Path:     snapIb.FallbackParent.Path,
			}
		}
	}

	var stored []model.NodeInboundFallbackParent
	if err := tx.Where("node_id = ?", nodeID).Find(&stored).Error; err != nil {
		return false, err
	}
	existing := make(map[int]model.NodeInboundFallbackParent, len(stored))
	for _, row := range stored {
		existing[row.ChildId] = row
	}

	var toUpsert []model.NodeInboundFallbackParent
	for childID, want := range desired {
		if cur, ok := existing[childID]; !ok || cur != want {
			toUpsert = append(toUpsert, want)
		}
	}
	var toDelete []int
	for childID := range observed {
		if _, want := desired[childID]; !want {
			if _, had := existing[childID]; had {
				toDelete = append(toDelete, childID)
			}
		}
	}
	if len(toDelete) == 0 && len(toUpsert) == 0 {
		return false, nil
	}
	slices.Sort(toDelete)
	for _, batch := range chunkInts(toDelete, sqlInChunk) {
		if err := tx.Where("child_id IN ?", batch).Delete(&model.NodeInboundFallbackParent{}).Error; err != nil {
			return false, err
		}
	}
	if len(toUpsert) > 0 {
		slices.SortFunc(toUpsert, func(a, b model.NodeInboundFallbackParent) int { return a.ChildId - b.ChildId })
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "child_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"node_id", "master_id", "path"}),
		}).CreateInBatches(toUpsert, sqliteMaxVars/4).Error; err != nil {
			return false, err
		}
	}
	return true, nil
}
