package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// recordNodeInboundDeleteTx notes that ib's node must drop its copy, and in ib which one it is, in the
// transaction that deletes the row and before the link goes: absence alone does not tell a deletion.
func recordNodeInboundDeleteTx(tx *gorm.DB, ib *model.Inbound) error {
	return storeNodeInboundDeleteTx(tx, ib, 0)
}

// recordNodeInboundMovedTx notes, while ib is still on its node, that the move takes the copy away from there:
// a backup of the node from before the move would run it again.
func recordNodeInboundMovedTx(tx *gorm.DB, ib *model.Inbound) error {
	return storeNodeInboundDeleteTx(tx, ib, time.Now().UnixMilli())
}

func storeNodeInboundDeleteTx(tx *gorm.DB, ib *model.Inbound, settledAt int64) error {
	if ib.NodeID == nil || ib.Tag == "" {
		return nil
	}
	var link model.NodeInboundLink
	if err := tx.Where("inbound_id = ? AND node_id = ?", ib.Id, *ib.NodeID).Limit(1).Find(&link).Error; err != nil {
		return err
	}
	ib.RemoteId = link.RemoteId
	listener := listenerOf(ib)
	row := model.NodePendingInboundDelete{
		NodeId: *ib.NodeID, RemoteId: link.RemoteId, RemoteTag: link.RemoteTag, IdHolds: link.IdHolds, Tag: ib.Tag,
		Port: listener.port, Protocol: listener.protocol, Listen: listener.listen,
		Identity: inboundIdentity(ib), Origin: ib.OriginNodeGuid, SettledAt: settledAt,
	}
	if link.Tag != "" {
		row.Tag = link.Tag
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "node_id"}, {Name: "remote_id"}, {Name: "tag"}},
		DoUpdates: clause.AssignmentColumns([]string{"remote_tag", "id_holds", "port", "protocol", "listen", "identity", "origin", "settled_at"}),
	}).Create(&row).Error
}

// reopenMovedInboundDeleteTx asks for what recordNodeInboundMovedTx noted, when the move that was to do it ended.
func reopenMovedInboundDeleteTx(tx *gorm.DB, nodeID, remoteID int, tag string) error {
	return tx.Model(&model.NodePendingInboundDelete{}).
		Where("node_id = ? AND settled_at > 0 AND (tag = ? OR remote_id = ? AND remote_id > 0)", nodeID, tag, remoteID).
		Update("settled_at", 0).Error
}

func loadNodeInboundDeletes(db *gorm.DB, nodeID int) ([]model.NodePendingInboundDelete, error) {
	var rows []model.NodePendingInboundDelete
	err := db.Where("node_id = ? AND settled_at = 0", nodeID).Order("id").Find(&rows).Error
	return rows, err
}

// settleNodeInboundDeleteTx closes a deletion the node has taken or has nothing left for. A copy the node
// had an id for stays on file: a backup of the node may bring it back.
func settleNodeInboundDeleteTx(tx *gorm.DB, row model.NodePendingInboundDelete, remoteID int) error {
	if remoteID == 0 {
		return tx.Delete(&model.NodePendingInboundDelete{}, row.Id).Error
	}
	if err := tx.Where("node_id = ? AND remote_id = ? AND tag = ? AND id <> ?", row.NodeId, remoteID, row.Tag, row.Id).
		Delete(&model.NodePendingInboundDelete{}).Error; err != nil {
		return err
	}
	return tx.Model(&model.NodePendingInboundDelete{}).Where("id = ?", row.Id).Updates(map[string]any{
		"remote_id": remoteID, "settled_at": time.Now().UnixMilli(),
	}).Error
}

// reopenNodeInboundDeletesTx asks again for every deletion the node had taken before it went back in time.
func reopenNodeInboundDeletesTx(tx *gorm.DB, nodeID int) error {
	return tx.Model(&model.NodePendingInboundDelete{}).Where("node_id = ? AND settled_at > 0", nodeID).
		Update("settled_at", 0).Error
}

// carryNodeInboundDeletesTx keeps what the previous server of a node, oldGuid, never took: its data may be on
// the one that answers now. The old ids mean nothing there, so a copy has to show the deleted config.
func carryNodeInboundDeletesTx(tx *gorm.DB, nodeID int, oldGuid string) error {
	rows, err := loadNodeInboundDeletes(tx, nodeID)
	if err != nil {
		return err
	}
	if err := tx.Where("node_id = ?", nodeID).Delete(&model.NodePendingInboundDelete{}).Error; err != nil {
		return err
	}
	rows = slices.DeleteFunc(rows, func(row model.NodePendingInboundDelete) bool { return row.Identity == "" })
	if len(rows) == 0 {
		return nil
	}
	for i := range rows {
		rows[i].Id, rows[i].RemoteId = 0, 0
		if rows[i].Origin == oldGuid {
			rows[i].Origin = ""
		}
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, 50).Error
}

// isDeletedCopy reports that ref, an inbound of the node, is the one row deletes. The node's id says so if it
// holds, or with the tag or the listener; with only one of the two its config has to, which held reads.
func (l nodeInboundLinks) isDeletedCopy(row *model.NodePendingInboundDelete, ref nodeInboundRef, held func() (*model.Inbound, error)) (bool, error) {
	if _, inUse := l.byRemote[ref.id]; inUse || row.Tag == "" {
		return false, nil
	}
	if names(model.NodeInboundLink{RemoteId: row.RemoteId, RemoteTag: row.RemoteTag, IdHolds: row.IdHolds}, ref.id, ref.tag) {
		return true, nil
	}
	deleted := &model.Inbound{OriginNodeGuid: row.Origin}
	if l.elsewhere(deleted, ref.origin) {
		return false, nil
	}
	named := row.RemoteId > 0 && row.RemoteId == ref.id
	alike := l.sameTag(ref.tag, row.Tag) || ref.nodeMoveListener == nodeMoveListener{row.Port, row.Protocol, row.Listen}
	if named && (alike || ref.tag == asideTag(ref.id)) {
		return true, nil
	}
	if !named && !alike || row.Identity == "" {
		return false, nil
	}
	copied, err := held()
	if err != nil || copied == nil || l.elsewhere(deleted, copied.OriginNodeGuid) {
		return false, err
	}
	return hasInboundIdentity(row.Identity, copied), nil
}

// owedInboundDelete reports a snapshot entry this panel has already deleted, so it is not adopted again.
func (l nodeInboundLinks) owedInboundDelete(rows []model.NodePendingInboundDelete, reported *model.Inbound) bool {
	return slices.ContainsFunc(rows, func(row model.NodePendingInboundDelete) bool {
		deleted, _ := l.isDeletedCopy(&row, refOfInbound(reported), func() (*model.Inbound, error) { return reported, nil })
		return deleted
	})
}

// deliverNodeInboundDeletes drops the deleted inbounds from the node before anything is pushed, so what
// replaces one finds its tag and port free. It returns the ids the node still holds.
func (s *InboundService) deliverNodeInboundDeletes(ctx context.Context, rt *runtime.Remote, view *nodeInboundView,
	rows []model.NodePendingInboundDelete, recheck func() error,
) (owed map[int]struct{}, failed error, stale error) {
	settle := func(row model.NodePendingInboundDelete, remoteID int) error {
		return runSerializedTxContextThen(ctx, func(tx *gorm.DB) error { return settleNodeInboundDeleteTx(tx, row, remoteID) }, nil)
	}
	owed = make(map[int]struct{})
	var errs []error
	for _, row := range rows {
		if row.Tag == "" || view.fences.protects(row.Tag, row.Port, row.Protocol, row.Listen) {
			continue
		}
		held, err := view.deletedCopy(ctx, &row)
		if err != nil {
			errs = append(errs, fmt.Errorf("reconcile delete %q: %w", row.Tag, err))
			continue
		}
		if err := recheck(); err != nil {
			return owed, errors.Join(errs...), err
		}
		remoteID := row.RemoteId
		if held != nil {
			remoteID = held.Id
			if err := rt.DropInbound(ctx, held.Id, held.Tag); err != nil {
				errs = append(errs, fmt.Errorf("reconcile delete %q: %w", held.Tag, err))
				owed[held.Id] = struct{}{}
				continue
			}
			view.drop(held.Id)
		}
		if err := settle(row, remoteID); err != nil {
			errs = append(errs, err)
		}
	}
	return owed, errors.Join(errs...), nil
}

// recordUnrecordedDeletes replaces the row an upgrade left on a node that was still owed config: every
// inbound there that serves this panel's clients and belongs to none of its inbounds was deleted here.
func (s *InboundService) recordUnrecordedDeletes(ctx context.Context, n *model.Node, view *nodeInboundView,
	inbounds []*model.Inbound, rows []model.NodePendingInboundDelete,
) ([]model.NodePendingInboundDelete, error) {
	at := slices.IndexFunc(rows, func(row model.NodePendingInboundDelete) bool { return row.Tag == "" })
	if at < 0 {
		return rows, nil
	}
	taken := make(map[int]struct{}, len(inbounds))
	for _, match := range view.match(ctx, inbounds) {
		if match.err != nil {
			return rows, nil
		}
		for _, held := range []*runtime.RemoteInboundOption{match.at, match.blocked} {
			if held != nil {
				taken[held.Id] = struct{}{}
			}
		}
	}
	db := database.GetDB().WithContext(ctx)
	origins := make(map[string]string, len(view.remote))
	for _, held := range view.remote {
		origins[held.Tag] = held.OriginNodeGuid
	}
	picked := nodeSelectionOf(n).picks(n, origins)
	var found []model.NodePendingInboundDelete
	for _, held := range view.remote {
		if _, inUse := taken[held.Id]; inUse || view.fences.protectsRemote(held) {
			continue
		}
		if _, managed := picked[held.Tag]; !managed {
			continue
		}
		copied, err := view.content(ctx, held.Id)
		if err != nil {
			return rows, err
		}
		// What a server below the node runs was never this panel's to put there.
		if copied == nil || n.ServerBelow(copied.OriginNodeGuid) != "" {
			continue
		}
		served, err := servesPanelClient(db, copied)
		if err != nil {
			return rows, err
		}
		if served {
			ref := refOfOption(held)
			found = append(found, model.NodePendingInboundDelete{
				NodeId: n.Id, RemoteId: held.Id, RemoteTag: held.Tag, Tag: held.Tag, Port: ref.port, Protocol: ref.protocol, Listen: ref.listen,
				Identity: inboundIdentity(copied),
			})
		}
	}
	if err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
		if err := tx.Delete(&model.NodePendingInboundDelete{}, rows[at].Id).Error; err != nil || len(found) == 0 {
			return err
		}
		return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(found, 50).Error
	}, nil); err != nil {
		return rows, err
	}
	return loadNodeInboundDeletes(db, n.Id)
}

// servesPanelClient reports that a client of the node's inbound holds the credential its panel record has.
func servesPanelClient(db *gorm.DB, held *model.Inbound) (bool, error) {
	clients, err := ParseInboundSettingsClients(held.Settings)
	if err != nil {
		return false, nil
	}
	credentials := make(map[string]string, len(clients))
	emails := make([]string, 0, len(clients))
	for _, c := range clients {
		if credential := rosterCredential(held.Protocol, c); c.Email != "" && credential != "" {
			credentials[c.Email] = credential
			emails = append(emails, c.Email)
		}
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var records []model.ClientRecord
		if err := db.Where("email IN ?", batch).Find(&records).Error; err != nil {
			return false, err
		}
		for i := range records {
			if rosterCredential(held.Protocol, *records[i].ToClient()) == credentials[records[i].Email] {
				return true, nil
			}
		}
	}
	return false, nil
}
