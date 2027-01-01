package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// applyClientRecordMerge is the one rule for persisting a client: quota and lifecycle fields always apply,
// credentials and subId only when non-blank. Email, UpdatedAt and Id are the caller's.
func applyClientRecordMerge(row *model.ClientRecord, incoming *model.ClientRecord) {
	if incoming.UUID != "" {
		row.UUID = incoming.UUID
	}
	if incoming.Password != "" {
		row.Password = incoming.Password
	}
	if incoming.Auth != "" {
		row.Auth = incoming.Auth
	}
	if incoming.Secret != "" {
		row.Secret = incoming.Secret
	}
	if incoming.AdTag != "" {
		row.AdTag = incoming.AdTag
	}
	row.Flow = incoming.Flow
	if incoming.Security != "" {
		row.Security = incoming.Security
	}
	// nil preserves the stored binding, empty clears it via Update's write.
	if ids := model.NormalizeClientHostRuleIds(incoming.ClientHostRuleIds); ids != nil {
		row.ClientHostRuleIds = ids
	}
	if incoming.Reverse != "" {
		row.Reverse = incoming.Reverse
	}
	if incoming.PrivateKey != "" {
		row.PrivateKey = incoming.PrivateKey
	}
	if incoming.PublicKey != "" {
		row.PublicKey = incoming.PublicKey
	}
	if incoming.AllowedIPs != "" {
		row.AllowedIPs = incoming.AllowedIPs
	}
	if incoming.WireguardDevices != nil {
		row.WireguardDevices = model.CloneWireguardDevices(incoming.WireguardDevices)
	}
	if incoming.WgDeviceLimit > 0 {
		row.WgDeviceLimit = incoming.WgDeviceLimit
	}
	row.PreSharedKey = incoming.PreSharedKey
	if incoming.KeepAlive != "" {
		row.KeepAlive = incoming.KeepAlive
	}
	// Guarded like Group: only an AmneziaWG entry is sure to carry the spec, and the record
	// is shared with every other inbound of the client.
	if incoming.ForwardedPorts != "" {
		row.ForwardedPorts = incoming.ForwardedPorts
	}
	// Create and Update never store a blank subId, so a blank one is a legacy
	// inbound entry; taking it would cut the client's subscription link.
	if strings.TrimSpace(incoming.SubID) != "" {
		row.SubID = incoming.SubID
	}
	row.LimitIP = incoming.LimitIP
	row.TotalGB = incoming.TotalGB
	row.ExpiryTime = incoming.ExpiryTime
	row.Enable = incoming.Enable
	row.TgID = incoming.TgID
	if incoming.Group != "" {
		row.Group = incoming.Group
	}
	row.Comment = incoming.Comment
	row.Reset = incoming.Reset
	row.ResetDay = incoming.ResetDay
	row.ResetWeekday = incoming.ResetWeekday
	row.ResetMax = incoming.ResetMax
	// Guarded like Group and AdTag: a node snapshot rebuilt from settings that
	// predate the cycle would otherwise silently erase it.
	if incoming.TrafficReset != "" {
		row.TrafficReset = incoming.TrafficReset
	}
	if incoming.TrafficResetDay > 0 {
		row.TrafficResetDay = incoming.TrafficResetDay
	}
	if incoming.CreatedAt > 0 && (row.CreatedAt == 0 || incoming.CreatedAt < row.CreatedAt) {
		row.CreatedAt = incoming.CreatedAt
	}
}

// dropPushedAway clears what the merge keeps when it comes blank but the master took away. A blank
// over a blank says nothing: the entry can lack what the record has from another inbound or panel.
func dropPushedAway(row, before, now *model.ClientRecord) {
	for _, field := range []struct {
		row         *string
		before, now string
	}{
		{&row.Reverse, before.Reverse, now.Reverse},
		{&row.Group, before.Group, now.Group},
		{&row.AdTag, before.AdTag, now.AdTag},
		{&row.ForwardedPorts, before.ForwardedPorts, now.ForwardedPorts},
	} {
		if field.before != "" && field.now == "" {
			*field.row = ""
		}
	}
}

// SyncInbound makes the inbound's client records and links match clients
// exactly: links for clients no longer in the set are removed.
func (s *ClientService) SyncInbound(tx *gorm.DB, inboundId int, clients []model.Client) error {
	return s.syncInboundClients(tx, inboundId, clients, nil, true, nil)
}

// withMergeSavepoint lets a caller go on without a step of the merge that failed, once the step is undone.
// Savepoint errors are fatal to the outer transaction, including release failures.
func withMergeSavepoint(tx *gorm.DB, step func() error) (rejected, fatal error) {
	if err := tx.Exec("SAVEPOINT xui_merge_step").Error; err != nil {
		return nil, fmt.Errorf("savepoint for a merge step: %w", err)
	}
	rejected = step()
	if rejected != nil {
		if err := tx.Exec("ROLLBACK TO SAVEPOINT xui_merge_step").Error; err != nil {
			return nil, errors.Join(rejected, fmt.Errorf("roll back a merge step: %w", err))
		}
	}
	if err := tx.Exec("RELEASE SAVEPOINT xui_merge_step").Error; err != nil {
		return nil, errors.Join(rejected, fmt.Errorf("release a merge savepoint: %w", err))
	}
	return rejected, nil
}

type inboundClientDelta struct {
	inboundId    int
	protocol     model.Protocol
	nodeID       *int
	hasMeta      bool
	changed      []model.Client
	detachEmails []string
}

type inboundClientMeta struct {
	protocol model.Protocol
	nodeID   *int
}

// ApplyInboundClientDelta persists only the changed and detached clients, so a one-client edit does not
// rewrite the inbound's whole membership (#6252).
func (s *ClientService) ApplyInboundClientDelta(tx *gorm.DB, inboundId int, changed []model.Client, detachEmails []string) error {
	return s.syncInboundClients(tx, inboundId, changed, detachEmails, false, nil)
}

// ApplyMultiInboundClientDelta persists per-inbound client deltas across multiple
// inbounds in one batched pass through the shared syncInboundDeltas engine.
func (s *ClientService) ApplyMultiInboundClientDelta(tx *gorm.DB, deltas []inboundClientDelta) error {
	return s.syncInboundDeltas(tx, deltas, false, nil)
}

type nodeInboundSyncResult struct {
	detached []int
}

func (s *ClientService) syncInboundClients(tx *gorm.DB, inboundId int, clients []model.Client, detachEmails []string, prune bool, node *nodeInboundSyncResult) error {
	return s.syncInboundDeltas(tx, []inboundClientDelta{{
		inboundId:    inboundId,
		changed:      clients,
		detachEmails: detachEmails,
	}}, prune, node)
}

type inboundLinkSpec struct {
	inboundId  int
	nodeID     *int
	wantedFlow map[int]string
	// wantedPassword stays empty for a protocol without passwords.
	wantedPassword map[int]string
	wantedIds      []int
	detachEmails   []string
}

func (s *ClientService) syncInboundDeltas(tx *gorm.DB, deltas []inboundClientDelta, prune bool, node *nodeInboundSyncResult) error {
	if len(deltas) == 0 {
		return nil
	}
	rootTx := tx == nil
	if rootTx {
		tx = database.GetDB()
	}

	metaByInbound := make(map[int]inboundClientMeta, len(deltas))
	var missingMetaIDs []int
	groupNames := make(map[string]string)
	for i := range deltas {
		if err := validateClientsRenewal(deltas[i].changed); err != nil {
			return err
		}
		for j := range deltas[i].changed {
			name := strings.TrimSpace(deltas[i].changed[j].Group)
			if name == "" {
				continue
			}
			canonical, ok := groupNames[name]
			if !ok {
				group, err := database.EnsureClientGroup(tx, name)
				if err != nil {
					return err
				}
				canonical = group.Name
				groupNames[name] = canonical
			}
			deltas[i].changed[j].Group = canonical
		}
		if deltas[i].hasMeta {
			metaByInbound[deltas[i].inboundId] = inboundClientMeta{
				protocol: deltas[i].protocol,
				nodeID:   deltas[i].nodeID,
			}
		} else if _, ok := metaByInbound[deltas[i].inboundId]; !ok {
			missingMetaIDs = append(missingMetaIDs, deltas[i].inboundId)
		}
	}
	if len(missingMetaIDs) > 0 {
		for _, batch := range chunkInts(uniqueInts(missingMetaIDs), sqlInChunk) {
			var rows []struct {
				Id       int
				Protocol model.Protocol
				NodeID   *int
			}
			if err := tx.Model(&model.Inbound{}).Select("id, protocol, node_id").Where("id IN ?", batch).Find(&rows).Error; err != nil {
				return err
			}
			for _, r := range rows {
				metaByInbound[r.Id] = inboundClientMeta{protocol: r.Protocol, nodeID: r.NodeID}
			}
		}
	}

	anyTUIC := false
	for i := range deltas {
		meta, ok := metaByInbound[deltas[i].inboundId]
		if !ok {
			return gorm.ErrRecordNotFound
		}
		if meta.protocol == model.TUIC {
			anyTUIC = true
		}
		if err := s.validateProtocolClients(tx, meta.protocol, deltas[i].inboundId, deltas[i].changed, deltas[i].detachEmails, prune); err != nil {
			return err
		}
	}

	emails := make([]string, 0)
	seen := make(map[string]struct{})
	for i := range deltas {
		for j := range deltas[i].changed {
			email := strings.TrimSpace(deltas[i].changed[j].Email)
			if email == "" {
				continue
			}
			if _, ok := seen[email]; ok {
				continue
			}
			seen[email] = struct{}{}
			emails = append(emails, email)
		}
	}

	existing := make(map[string]*model.ClientRecord, len(emails))
	const selectChunk = 400
	for start := 0; start < len(emails); start += selectChunk {
		end := min(start+selectChunk, len(emails))
		var rows []model.ClientRecord
		if err := tx.Where("email IN ?", emails[start:end]).Find(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			r := rows[i]
			existing[r.Email] = &r
		}
	}

	pushedOver := make(map[string]*model.ClientRecord, len(s.pushedOver))
	for i := range s.pushedOver {
		pushedOver[strings.TrimSpace(s.pushedOver[i].Email)] = s.pushedOver[i].ToRecord()
	}
	leftOver, err := loadUnattachedReplicas(tx, s.pushingMaster(), existing)
	if err != nil {
		return err
	}
	for email, record := range leftOver {
		before := *record
		pushedOver[email] = &before
	}

	owners, err := resolveTunnelClientOwners(tx, deltas, metaByInbound, existing, prune)
	if err != nil {
		return err
	}

	origin := s.effectiveWriteOrigin()
	fromNodeSnapshot := node != nil
	type inboundClientKey struct {
		inboundID int
		clientID  int
	}
	existingInboundLinks := make(map[inboundClientKey]struct{})
	if origin == ClientWriteOriginLocalOperator && prune && !fromNodeSnapshot {
		managedIDs := make([]int, 0)
		for _, row := range existing {
			if row.ReplicaOwnerGuid != "" {
				managedIDs = append(managedIDs, row.Id)
			}
		}
		if len(managedIDs) > 0 {
			deltaInboundIDs := make([]int, 0, len(deltas))
			for i := range deltas {
				deltaInboundIDs = append(deltaInboundIDs, deltas[i].inboundId)
			}
			for _, ibBatch := range chunkInts(uniqueInts(deltaInboundIDs), sqlInChunk) {
				for _, cidBatch := range chunkInts(uniqueInts(managedIDs), sqlInChunk) {
					var links []struct {
						InboundId int
						ClientId  int
					}
					if err := tx.Model(&model.ClientInbound{}).
						Select("inbound_id, client_id").
						Where("inbound_id IN ? AND client_id IN ?", ibBatch, cidBatch).
						Find(&links).Error; err != nil {
						return err
					}
					for _, link := range links {
						existingInboundLinks[inboundClientKey{inboundID: link.InboundId, clientID: link.ClientId}] = struct{}{}
					}
				}
			}
		}
	}

	idByEmail := make(map[string]int, len(emails))
	beforeByEmail := make(map[string]model.ClientRecord, len(existing))
	for em, row := range existing {
		beforeByEmail[em] = *row
	}
	touchedExisting := make([]string, 0, len(existing))
	touchedSeen := make(map[string]struct{}, len(existing))
	pending := make(map[string]*model.ClientRecord, len(emails))
	// offered are the passwords that differ from the record's; settleRecordPasswords says which one it gets.
	offered := make(map[int]string)
	toCreate := make([]*model.ClientRecord, 0, len(emails))

	for i := range deltas {
		ibID := deltas[i].inboundId

		for j := range deltas[i].changed {
			email := strings.TrimSpace(deltas[i].changed[j].Email)
			if email == "" {
				continue
			}
			incoming := deltas[i].changed[j].ToRecord()
			// ToRecord copies the raw email; store the trimmed key this function looks up by.
			incoming.Email = email
			incoming.ClientHostRuleIds = model.NormalizeClientHostRuleIds(incoming.ClientHostRuleIds)
			owns := owners[email].ownedBy(ibID)
			_, retained := s.retainedEmails[email]
			row, ok := existing[email]
			if !ok {
				// Pending rows have no previous owner; preserve the initial record
				// behavior for fields without any owning tunnel in this batch.
				owns = owns.orUnowned(owners[email])
				if prev, dup := pending[email]; !dup {
					keepTunnelOwnedFields(incoming, &model.ClientRecord{}, owns)
					stampNewClientProvenance(incoming, origin, s.MasterGuid, fromNodeSnapshot || retained)
					pending[email] = incoming
					toCreate = append(toCreate, incoming)
				} else {
					before := *prev
					applyClientRecordMerge(prev, incoming)
					keepTunnelOwnedFields(prev, &before, owns)
					prev.UpdatedAt = max(incoming.UpdatedAt, before.UpdatedAt)
				}
				continue
			}

			stepBefore := *row
			if node != nil {
				incoming.Comment = beforeByEmail[email].Comment
			}
			applyClientRecordMerge(row, incoming)
			if stepBefore.Password != "" && row.Password != stepBefore.Password {
				// What a node lists on an inbound without passwords is only left over from another inbound.
				if node == nil || metaByInbound[ibID].protocol.HasClientPassword() {
					offered[row.Id] = row.Password
				}
				row.Password = stepBefore.Password
			}
			if replaced := pushedOver[email]; replaced != nil {
				dropPushedAway(row, replaced, incoming)
			}
			keepLinkOwnedFields(row, &stepBefore, owns)
			_, alreadyAttached := existingInboundLinks[inboundClientKey{inboundID: ibID, clientID: row.Id}]
			transitionExistingClientProvenance(row, beforeByEmail[email], origin, s.MasterGuid, fromNodeSnapshot || retained, !prune, prune && !alreadyAttached)
			row.UpdatedAt = max(incoming.UpdatedAt, row.UpdatedAt)

			idByEmail[email] = row.Id
			if _, seenT := touchedSeen[email]; !seenT {
				touchedSeen[email] = struct{}{}
				touchedExisting = append(touchedExisting, email)
			}
		}
	}

	var rotatedSubIDs []string
	var moves []groupMove
	for _, email := range touchedExisting {
		row := existing[email]
		if reflect.DeepEqual(*row, beforeByEmail[email]) {
			continue
		}
		moves = append(moves, groupMove{email: email, from: beforeByEmail[email].Group, to: row.Group})
		if oldSub := strings.TrimSpace(beforeByEmail[email].SubID); oldSub != "" && oldSub != strings.TrimSpace(row.SubID) {
			rotatedSubIDs = append(rotatedSubIDs, oldSub)
		}
		// Keep GORM's save hooks and serializers while writing the agreed timestamp once.
		save := tx.Session(&gorm.Session{NowFunc: func() time.Time { return time.UnixMilli(row.UpdatedAt) }})
		if node != nil {
			// An operator can change the note while this node merge is open.
			save = save.Omit("Comment")
		}
		if err := save.Save(row).Error; err != nil {
			return err
		}
	}

	if node == nil {
		// A usage row can outlive its client; what a node reports of a new one was used in the group.
		for _, rec := range toCreate {
			moves = append(moves, groupMove{email: rec.Email, to: rec.Group})
		}
	}
	if err := moveGroupBaselines(tx, moves); err != nil {
		return err
	}

	if len(toCreate) > 0 {
		// Capture enable before Create: gorm default:true drops explicit false (#6478).
		// Restate disabled rows after CreateInBatches.
		wantEnable := make([]bool, len(toCreate))
		for i, rec := range toCreate {
			wantEnable[i] = rec.Enable
		}
		if err := tx.CreateInBatches(toCreate, 200).Error; err != nil {
			return err
		}
		disabledIDs := make([]int, 0)
		for i, rec := range toCreate {
			idByEmail[rec.Email] = rec.Id
			if !wantEnable[i] {
				disabledIDs = append(disabledIDs, rec.Id)
			}
		}
		for _, batch := range chunkInts(disabledIDs, sqlInChunk) {
			if err := tx.Model(&model.ClientRecord{}).Where("id IN ?", batch).
				UpdateColumn("enable", false).Error; err != nil {
				return err
			}
		}
	}
	if len(rotatedSubIDs) > 0 {
		var err error
		switch {
		case isSerializedTx(tx):
			err = deleteUnownedOrphanHWIDs(tx, rotatedSubIDs)
		case node != nil:
			// Node merges already run on the serial writer under LockPostgresWriter.
			err = deleteUnownedOrphanHWIDs(tx.WithContext(context.WithValue(tx.Statement.Context, serializedTxContextKey{}, &serializedTx{})), rotatedSubIDs)
		case rootTx:
			err = runSerializedTx(func(stx *gorm.DB) error { return deleteUnownedOrphanHWIDs(stx, rotatedSubIDs) })
		}
		if err != nil {
			return err
		}
	}

	specs := make([]inboundLinkSpec, len(deltas))
	inboundIDs := make([]int, 0, len(deltas))
	allWantedSet := make(map[int]struct{})
	allWantedIDs := make([]int, 0)
	for i := range deltas {
		d := deltas[i]
		meta := metaByInbound[d.inboundId]
		inboundIDs = append(inboundIDs, d.inboundId)
		wantedFlow := make(map[int]string, len(d.changed))
		wantedPassword := make(map[int]string)
		wantedIds := make([]int, 0, len(d.changed))
		for j := range d.changed {
			email := strings.TrimSpace(d.changed[j].Email)
			if email == "" {
				continue
			}
			id, ok := idByEmail[email]
			if !ok {
				continue
			}
			if _, dup := wantedFlow[id]; dup {
				continue
			}
			wantedFlow[id] = d.changed[j].Flow
			if meta.protocol.HasClientPassword() {
				wantedPassword[id] = d.changed[j].Password
			}
			wantedIds = append(wantedIds, id)
			if _, seenW := allWantedSet[id]; !seenW {
				allWantedSet[id] = struct{}{}
				allWantedIDs = append(allWantedIDs, id)
			}
		}
		specs[i] = inboundLinkSpec{
			inboundId:      d.inboundId,
			nodeID:         meta.nodeID,
			wantedFlow:     wantedFlow,
			wantedPassword: wantedPassword,
			wantedIds:      wantedIds,
			detachEmails:   d.detachEmails,
		}
	}

	relinked, detached, err := s.reconcileInboundLinksBatch(tx, specs, allWantedIDs, prune, node == nil)
	if err != nil {
		return err
	}
	if err := settleRecordFlows(tx, relinked); err != nil {
		return err
	}
	if err := settleRecordPasswords(tx, relinked, offered); err != nil {
		return err
	}
	for i := range deltas {
		if err := handOverTunnelFields(tx, deltas[i].inboundId, metaByInbound[deltas[i].inboundId], detached); err != nil {
			return err
		}
	}
	if node == nil {
		asked := slices.DeleteFunc(slices.Clone(relinked), func(id int) bool { return slices.Contains(detached, id) })
		if err := settlePasswordsOnOldNodes(tx, inboundIDs, allWantedIDs, asked); err != nil {
			return err
		}
	}
	if err := checkTuicDuplicateUUIDs(tx, uniqueInts(inboundIDs), allWantedIDs, anyTUIC); err != nil {
		return err
	}

	var marked []int
	for _, row := range existing {
		if row.SyncOrphanedAt > 0 {
			marked = append(marked, row.Id)
		}
	}
	if err := clearSyncOrphanMarks(tx, marked); err != nil {
		return err
	}

	// A failed validation can roll back the row while the outer transaction commits.
	for _, rec := range toCreate {
		liftTombstonesOnCommit(tx, rec.Email)
	}
	if node != nil {
		node.detached = detached
	}
	return nil
}

func checkTuicDuplicateUUIDs(tx *gorm.DB, inboundIDs, clientIDs []int, anyTUIC bool) error {
	if !anyTUIC && len(clientIDs) == 0 {
		return nil
	}
	if !anyTUIC {
		var hasTUIC int
		if err := tx.Model(&model.Inbound{}).Select("1").Where("protocol = ?", model.TUIC).Limit(1).Scan(&hasTUIC).Error; err != nil {
			return err
		}
		if hasTUIC != 1 {
			return nil
		}
	}
	affected := make(map[int]struct{}, len(inboundIDs))
	for _, id := range inboundIDs {
		affected[id] = struct{}{}
	}
	for _, ids := range chunkInts(clientIDs, sqlInChunk) {
		var linkedIDs []int
		if err := tx.Model(&model.ClientInbound{}).Distinct("inbound_id").Where("client_id IN ?", ids).Pluck("inbound_id", &linkedIDs).Error; err != nil {
			return err
		}
		for _, id := range linkedIDs {
			affected[id] = struct{}{}
		}
	}
	affectedIDs := make([]int, 0, len(affected))
	for id := range affected {
		affectedIDs = append(affectedIDs, id)
	}
	for _, ids := range chunkInts(affectedIDs, sqlInChunk) {
		var duplicateInbound int
		err := tx.Raw(`SELECT ci.inbound_id FROM clients c
            JOIN client_inbounds ci ON ci.client_id = c.id
            JOIN inbounds i ON i.id = ci.inbound_id
            WHERE i.protocol = ? AND c.uuid <> '' AND ci.inbound_id IN ?
            GROUP BY ci.inbound_id, LOWER(c.uuid) HAVING COUNT(*) > 1
            ORDER BY ci.inbound_id LIMIT 1`, model.TUIC, ids).Scan(&duplicateInbound).Error
		if err != nil {
			return err
		}
		if duplicateInbound != 0 {
			return &inboundClientValidationError{duplicateInbound, errTuicDuplicateUUID}
		}
	}
	return nil
}

// reconcileInboundLinksBatch writes only the client_inbounds rows that differ across
// one or many inbounds. Only single-inbound full sync (prune=true) drops absent links.
func (s *ClientService) reconcileInboundLinksBatch(tx *gorm.DB, specs []inboundLinkSpec, allWantedIDs []int, prune, authoritative bool) (relinked, detached []int, err error) {
	if len(specs) == 0 {
		return nil, nil, nil
	}
	inboundIDs := make([]int, 0, len(specs))
	detachEmailSet := make(map[string]struct{})
	detachEmailsAll := make([]string, 0)
	for _, sp := range specs {
		inboundIDs = append(inboundIDs, sp.inboundId)
		for _, em := range sp.detachEmails {
			if em == "" {
				continue
			}
			if _, ok := detachEmailSet[em]; !ok {
				detachEmailSet[em] = struct{}{}
				detachEmailsAll = append(detachEmailsAll, em)
			}
		}
	}
	uniqueIbIDs := uniqueInts(inboundIDs)

	var current []model.ClientInbound
	if prune {
		for _, batch := range chunkInts(uniqueIbIDs, sqlInChunk) {
			var rows []model.ClientInbound
			if err := tx.Where("inbound_id IN ?", batch).Find(&rows).Error; err != nil {
				return nil, nil, err
			}
			current = append(current, rows...)
		}
	} else if len(allWantedIDs) > 0 {
		for _, ibBatch := range chunkInts(uniqueIbIDs, sqlInChunk) {
			for _, cidBatch := range chunkInts(allWantedIDs, sqlInChunk) {
				var rows []model.ClientInbound
				if err := tx.Where("inbound_id IN ? AND client_id IN ?", ibBatch, cidBatch).Find(&rows).Error; err != nil {
					return nil, nil, err
				}
				current = append(current, rows...)
			}
		}
	}

	detachIDByEmail := make(map[string]int, len(detachEmailsAll))
	type detachLinkKey struct {
		inboundID int
		clientID  int
	}
	linkedForDetach := make(map[detachLinkKey]struct{})
	if len(detachEmailsAll) > 0 {
		detachIDs := make([]int, 0, len(detachEmailsAll))
		for _, batch := range chunkStrings(detachEmailsAll, sqlInChunk) {
			var rows []struct {
				Id    int
				Email string
			}
			if err := tx.Model(&model.ClientRecord{}).Select("id, email").Where("email IN ?", batch).Find(&rows).Error; err != nil {
				return nil, nil, err
			}
			for _, r := range rows {
				detachIDByEmail[r.Email] = r.Id
				detachIDs = append(detachIDs, r.Id)
			}
		}
		if !prune && len(detachIDs) > 0 {
			for _, ibBatch := range chunkInts(uniqueIbIDs, sqlInChunk) {
				for _, cidBatch := range chunkInts(uniqueInts(detachIDs), sqlInChunk) {
					var existingLinks []struct {
						InboundId int
						ClientId  int
					}
					if err := tx.Model(&model.ClientInbound{}).
						Select("inbound_id, client_id").
						Where("inbound_id IN ? AND client_id IN ?", ibBatch, cidBatch).
						Find(&existingLinks).Error; err != nil {
						return nil, nil, err
					}
					for _, link := range existingLinks {
						linkedForDetach[detachLinkKey{inboundID: link.InboundId, clientID: link.ClientId}] = struct{}{}
					}
				}
			}
		}
	}

	currentByIb := make(map[int][]model.ClientInbound, len(uniqueIbIDs))
	for _, link := range current {
		currentByIb[link.InboundId] = append(currentByIb[link.InboundId], link)
	}

	toDeleteByIb := make(map[int][]int)
	detachedByNode := make(map[int][]int)
	var toUpdate []model.ClientInbound
	toInsert := make([]model.ClientInbound, 0, len(allWantedIDs))
	reattachedByNode := make(map[int][]int)
	var allDeleted []int
	var allRelinked []int
	var rosterChanges []rosterChange

	for _, sp := range specs {
		have := make(map[int]struct{}, len(currentByIb[sp.inboundId]))
		var delIDs []int
		for _, link := range currentByIb[sp.inboundId] {
			have[link.ClientId] = struct{}{}
			flow, keep := sp.wantedFlow[link.ClientId]
			if !keep {
				if prune {
					delIDs = append(delIDs, link.ClientId)
				}
				continue
			}
			// Plain compare, not non-empty-wins: clearing a flow must persist "".
			if password := sp.wantedPassword[link.ClientId]; flow != link.FlowOverride || password != link.Password {
				link.FlowOverride, link.Password = flow, password
				toUpdate = append(toUpdate, link)
				allRelinked = append(allRelinked, link.ClientId)
			}
		}
		for _, em := range sp.detachEmails {
			if id, ok := detachIDByEmail[em]; ok {
				if _, keep := sp.wantedFlow[id]; !keep {
					linked := false
					if prune {
						_, linked = have[id]
					} else {
						_, linked = linkedForDetach[detachLinkKey{inboundID: sp.inboundId, clientID: id}]
					}
					if linked {
						delIDs = append(delIDs, id)
					}
				}
			}
		}
		change := rosterChange{inboundID: sp.inboundId}
		if sp.nodeID != nil && authoritative {
			change.removed = delIDs
			for _, em := range sp.detachEmails {
				if _, keep := sp.wantedFlow[detachIDByEmail[em]]; !keep {
					change.removedEmails = append(change.removedEmails, em)
				}
			}
		}
		// A rename back keeps its link, so the insert below would not see it.
		if sp.nodeID != nil && len(sp.detachEmails) > 0 {
			change.wanted = slices.Clone(sp.wantedIds)
		}
		if len(delIDs) > 0 {
			toDeleteByIb[sp.inboundId] = append(toDeleteByIb[sp.inboundId], delIDs...)
			if sp.nodeID != nil {
				detachedByNode[*sp.nodeID] = append(detachedByNode[*sp.nodeID], delIDs...)
			}
			allDeleted = append(allDeleted, delIDs...)
			allRelinked = append(allRelinked, delIDs...)
		}
		for _, id := range sp.wantedIds {
			if _, exists := have[id]; exists {
				continue
			}
			toInsert = append(toInsert, model.ClientInbound{
				ClientId:     id,
				InboundId:    sp.inboundId,
				FlowOverride: sp.wantedFlow[id],
				Password:     sp.wantedPassword[id],
			})
			allRelinked = append(allRelinked, id)
			if sp.nodeID != nil {
				change.wanted = append(change.wanted, id)
				reattachedByNode[*sp.nodeID] = append(reattachedByNode[*sp.nodeID], id)
			}
		}
		if len(change.removed)+len(change.removedEmails)+len(change.wanted) > 0 {
			rosterChanges = append(rosterChanges, change)
		}
	}

	allDeleted = uniqueInts(allDeleted)
	// A restored, still-attached client must lose its legacy mark before it loses its link.
	if err := clearSyncOrphanMarks(tx, allDeleted); err != nil {
		return nil, nil, err
	}
	for ibId, cids := range toDeleteByIb {
		for _, batch := range chunkInts(uniqueInts(cids), sqlInChunk) {
			if err := tx.Where("inbound_id = ? AND client_id IN ?", ibId, batch).
				Delete(&model.ClientInbound{}).Error; err != nil {
				return nil, nil, err
			}
		}
	}
	if links := slices.Concat(toUpdate, toInsert); len(links) > 0 {
		// OnConflict avoids aborting a racing node poll on concurrent syncs of one inbound.
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "client_id"}, {Name: "inbound_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"flow_override", "password"}),
		}).CreateInBatches(links, 200).Error; err != nil {
			return nil, nil, err
		}
	}
	if len(toInsert) > 0 {
		for nodeID, reattached := range reattachedByNode {
			for _, batch := range chunkInts(uniqueInts(reattached), sqlInChunk) {
				emails := tx.Model(&model.ClientRecord{}).Select("email").Where("id IN ?", batch)
				if err := tx.Where("node_id = ? AND email IN (?)", nodeID, emails).
					Delete(&model.NodePendingClientDelete{}).Error; err != nil {
					return nil, nil, err
				}
			}
		}
		if authoritative {
			for nodeID, reattached := range reattachedByNode {
				if err := database.ClearFormerPeerReplicasTx(tx, nodeID, reattached); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	if err := recordRosterChanges(tx, rosterChanges); err != nil {
		return nil, nil, err
	}
	for nodeID, cids := range detachedByNode {
		if err := database.CaptureFormerPeerReplicasTx(tx, nodeID, cids); err != nil {
			return nil, nil, err
		}
	}

	return uniqueInts(allRelinked), allDeleted, nil
}

// keepLinkOwnedFields preserves the canonical flow and the fields owned by other links.
func keepLinkOwnedFields(row, before *model.ClientRecord, owns tunnelOwnership) {
	row.Flow = before.Flow
	keepTunnelOwnedFields(row, before, owns)
}

// keepTunnelOwnedFields prevents a non-owning inbound from replacing shared tunnel fields.
func keepTunnelOwnedFields(row, before *model.ClientRecord, owns tunnelOwnership) {
	if !owns.forwards {
		row.ForwardedPorts = before.ForwardedPorts
	}
	if !owns.devices {
		row.WireguardDevices = model.CloneWireguardDevices(before.WireguardDevices)
		row.WgDeviceLimit = before.WgDeviceLimit
	}
	if owns.peer {
		return
	}
	row.PrivateKey = before.PrivateKey
	row.PublicKey = before.PublicKey
	row.AllowedIPs = before.AllowedIPs
	row.PreSharedKey = before.PreSharedKey
	row.KeepAlive = before.KeepAlive
}

type tunnelOwner struct {
	inboundID int
	local     bool
}

func (o tunnelOwner) outranks(other tunnelOwner) bool {
	if other.inboundID == 0 {
		return true
	}
	if o.local != other.local {
		return o.local
	}
	return o.inboundID < other.inboundID
}

type tunnelClientOwners struct {
	peer     tunnelOwner
	devices  tunnelOwner
	forwards tunnelOwner
}

// tunnelOwnership is what the record of a client takes from one of its inbounds.
type tunnelOwnership struct{ peer, devices, forwards bool }

func (o tunnelClientOwners) ownedBy(inboundID int) tunnelOwnership {
	return tunnelOwnership{
		peer: o.peer.inboundID == inboundID, devices: o.devices.inboundID == inboundID, forwards: o.forwards.inboundID == inboundID,
	}
}

func (t tunnelOwnership) orUnowned(owners tunnelClientOwners) tunnelOwnership {
	unowned := owners.ownedBy(0)
	return tunnelOwnership{
		peer: t.peer || unowned.peer, devices: t.devices || unowned.devices, forwards: t.forwards || unowned.forwards,
	}
}

func (o tunnelClientOwners) consider(inboundID int, meta inboundClientMeta) tunnelClientOwners {
	candidate := tunnelOwner{inboundID: inboundID, local: meta.nodeID == nil}
	if candidate.outranks(o.peer) {
		o.peer = candidate
	}
	if meta.protocol == model.WireGuard && candidate.outranks(o.devices) {
		o.devices = candidate
	}
	if meta.protocol == model.AmneziaWG && candidate.outranks(o.forwards) {
		o.forwards = candidate
	}
	return o
}

// resolveTunnelClientOwners ranks the union of incoming and retained links. Peer
// fields are shared, while devices belong only to WireGuard and forwards only to AmneziaWG.
func resolveTunnelClientOwners(tx *gorm.DB, deltas []inboundClientDelta, metaByInbound map[int]inboundClientMeta, existing map[string]*model.ClientRecord, prune bool) (map[string]tunnelClientOwners, error) {
	owners := make(map[string]tunnelClientOwners)
	linkChanges := make(map[int]map[string]bool)
	for _, d := range deltas {
		meta := metaByInbound[d.inboundId]
		if meta.protocol != model.WireGuard && meta.protocol != model.AmneziaWG {
			continue
		}
		changes := linkChanges[d.inboundId]
		if changes == nil {
			changes = make(map[string]bool, len(d.detachEmails)+len(d.changed))
			linkChanges[d.inboundId] = changes
		}
		for _, email := range d.detachEmails {
			if !changes[email] {
				changes[email] = false
			}
		}
		for _, client := range d.changed {
			email := strings.TrimSpace(client.Email)
			if email != "" {
				changes[email] = true
				owners[email] = owners[email].consider(d.inboundId, meta)
			}
		}
	}
	if len(owners) == 0 {
		return nil, nil
	}

	emailByID := make(map[int]string)
	var clientIDs []int
	for email := range owners {
		if record := existing[email]; record != nil {
			emailByID[record.Id] = email
			clientIDs = append(clientIDs, record.Id)
		}
	}
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		links, err := tunnelLinksOf(tx, batch)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			email := emailByID[link.ClientID]
			if changes, targeted := linkChanges[link.InboundID]; targeted {
				wanted, explicit := changes[email]
				if !wanted && (prune || explicit) {
					continue
				}
			}
			owners[email] = owners[email].consider(link.InboundID, inboundClientMeta{protocol: link.Protocol, nodeID: link.NodeID})
		}
	}
	return owners, nil
}

type tunnelLink struct {
	ClientID  int
	InboundID int
	NodeID    *int
	Protocol  model.Protocol
}

func tunnelLinksOf(tx *gorm.DB, clientIDs []int) ([]tunnelLink, error) {
	var links []tunnelLink
	err := tx.Table("client_inbounds").
		Select("client_inbounds.client_id, inbounds.id AS inbound_id, inbounds.node_id, inbounds.protocol").
		Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
		Where("client_inbounds.client_id IN ? AND inbounds.protocol IN ?",
			clientIDs, []model.Protocol{model.WireGuard, model.AmneziaWG}).
		Scan(&links).Error
	return links, err
}

// handOverTunnelFields gives the records of clients that left a tunnel the fields of the one next in
// rank. Without another tunnel they keep what they have, for the day the client is attached again.
func handOverTunnelFields(tx *gorm.DB, leftID int, meta inboundClientMeta, clientIDs []int) error {
	if meta.protocol != model.WireGuard && meta.protocol != model.AmneziaWG {
		return nil
	}
	left := tunnelClientOwners{}.consider(leftID, meta)
	entries := make(map[int]map[string]*model.Client)
	entryOf := func(inboundID int, email string) (*model.Client, error) {
		if entries[inboundID] == nil {
			var inbound model.Inbound
			if err := tx.Select("id", "settings").Where("id = ?", inboundID).Take(&inbound).Error; err != nil {
				return nil, err
			}
			clients, err := ParseInboundSettingsClients(inbound.Settings)
			if err != nil {
				logger.Warning("the clients of inbound", inboundID, "are unreadable:", err)
			}
			entries[inboundID] = make(map[string]*model.Client, len(clients))
			for i := range clients {
				entries[inboundID][strings.ToLower(clients[i].Email)] = &clients[i]
			}
		}
		return entries[inboundID][strings.ToLower(email)], nil
	}
	for _, batch := range chunkInts(uniqueInts(clientIDs), sqlInChunk) {
		links, err := tunnelLinksOf(tx, batch)
		if err != nil {
			return err
		}
		next := make(map[int]tunnelClientOwners)
		for _, link := range links {
			next[link.ClientID] = next[link.ClientID].consider(link.InboundID, inboundClientMeta{protocol: link.Protocol, nodeID: link.NodeID})
		}
		if len(next) == 0 {
			continue
		}
		var records []model.ClientRecord
		if err := tx.Where("id IN ?", slices.Collect(maps.Keys(next))).Find(&records).Error; err != nil {
			return err
		}
		for i := range records {
			record, before := &records[i], records[i]
			owners := next[record.Id]
			for _, field := range []struct {
				left, next tunnelOwner
				keep       tunnelOwnership
			}{
				{left.peer, owners.peer, tunnelOwnership{devices: true, forwards: true}},
				{left.devices, owners.devices, tunnelOwnership{peer: true, forwards: true}},
				{left.forwards, owners.forwards, tunnelOwnership{peer: true, devices: true}},
			} {
				// A tunnel that ranks above the one left, or the left one itself when still linked, already owns it.
				if field.left.inboundID == 0 || field.next.inboundID == 0 || !field.left.outranks(field.next) {
					continue
				}
				entry, err := entryOf(field.next.inboundID, record.Email)
				if err != nil {
					return err
				}
				if entry != nil {
					keepTunnelOwnedFields(record, entry.ToRecord(), field.keep)
				}
			}
			if reflect.DeepEqual(*record, before) {
				continue
			}
			save := tx.Session(&gorm.Session{NowFunc: func() time.Time { return time.UnixMilli(record.UpdatedAt) }})
			if err := save.Save(record).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// settleRecordFlows sets the record flow of each still-linked client to its
// effective flow (EffectiveFlow's rule); an unlinked record keeps its own.
func settleRecordFlows(tx *gorm.DB, clientIds []int) error {
	for _, batch := range chunkInts(clientIds, sqlInChunk) {
		var links []model.ClientInbound
		if err := tx.Select("client_id", "flow_override").
			Where("client_id IN ?", batch).
			Order("inbound_id ASC").
			Find(&links).Error; err != nil {
			return err
		}
		effective := make(map[int]string, len(batch))
		for _, link := range links {
			if flow, seen := effective[link.ClientId]; !seen || (flow == "" && link.FlowOverride != "") {
				effective[link.ClientId] = link.FlowOverride
			}
		}
		var records []model.ClientRecord
		if err := tx.Select("id", "flow").Where("id IN ?", batch).Find(&records).Error; err != nil {
			return err
		}
		idsByFlow := make(map[string][]int)
		for _, rec := range records {
			if flow, linked := effective[rec.Id]; linked && flow != rec.Flow {
				idsByFlow[flow] = append(idsByFlow[flow], rec.Id)
			}
		}
		for flow, ids := range idsByFlow {
			if err := tx.Model(&model.ClientRecord{}).Where("id IN ?", ids).
				UpdateColumn("flow", flow).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// settleRecordPasswords lets a record keep its password while an inbound serves it. Else it gets the first
// inbound's, a Shadowsocks 2022 key last, or what it was offered when no inbound of the client has one.
func settleRecordPasswords(tx *gorm.DB, relinked []int, offered map[int]string) error {
	for _, batch := range chunkInts(uniqueInts(slices.AppendSeq(slices.Clone(relinked), maps.Keys(offered))), sqlInChunk) {
		var links []struct {
			ClientID int
			Password string
			Protocol model.Protocol
		}
		if err := tx.Table("client_inbounds").
			Select("client_inbounds.client_id, client_inbounds.password, inbounds.protocol").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Where("client_inbounds.client_id IN ? AND client_inbounds.password <> ''", batch).
			Order("client_inbounds.inbound_id ASC").
			Scan(&links).Error; err != nil {
			return err
		}
		var records []model.ClientRecord
		if err := tx.Select("id", "password").Where("id IN ?", batch).Find(&records).Error; err != nil {
			return err
		}
		current := make(map[int]string, len(records))
		for _, rec := range records {
			current[rec.Id] = rec.Password
		}
		settled, keyed := make(map[int]string, len(batch)), make(map[int]bool)
		for _, link := range links {
			if link.Password == current[link.ClientID] {
				settled[link.ClientID], keyed[link.ClientID] = link.Password, false
				continue
			}
			isKey := link.Protocol == model.Shadowsocks &&
				(validShadowsocksClientKey("2022-blake3-aes-128-gcm", link.Password) || validShadowsocksClientKey("2022-blake3-aes-256-gcm", link.Password))
			if _, seen := settled[link.ClientID]; !seen || keyed[link.ClientID] && !isKey {
				settled[link.ClientID], keyed[link.ClientID] = link.Password, isKey
			}
		}
		for _, rec := range records {
			password := cmp.Or(settled[rec.Id], offered[rec.Id], rec.Password)
			if password == rec.Password {
				continue
			}
			if err := tx.Model(&model.ClientRecord{}).Where("id = ?", rec.Id).UpdateColumn("password", password).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// loadInboundPasswords returns what each inbound serves the client with.
func loadInboundPasswords(tx *gorm.DB, clientID int) (map[int]string, error) {
	var links []model.ClientInbound
	if err := tx.Select("inbound_id", "password").Where("client_id = ? AND password <> ''", clientID).Find(&links).Error; err != nil {
		return nil, err
	}
	passwords := make(map[int]string, len(links))
	for _, link := range links {
		passwords[link.InboundId] = link.Password
	}
	return passwords, nil
}

// keepInboundPassword leaves an inbound its own password for the client unless the edit brings another. A push
// names the one of this inbound; a build with one password for all can send a key that does not fit here.
func (s *ClientService) keepInboundPassword(edited *model.Client, shared, own, ssMethod string) {
	brought := edited.Password != shared
	if s.FromNodeSync {
		brought = validShadowsocksClientKey(ssMethod, edited.Password)
	}
	if own != "" && !brought {
		edited.Password = own
	}
}

func (s *ClientService) DetachInbound(tx *gorm.DB, inboundId int) error {
	if tx == nil {
		return runSerializedTx(func(tx *gorm.DB) error { return s.DetachInbound(tx, inboundId) })
	}
	var ib model.Inbound
	var nodeID int
	if err := tx.Select("node_id", "protocol").Where("id = ?", inboundId).Take(&ib).Error; err == nil && ib.NodeID != nil {
		nodeID = *ib.NodeID
	} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	var detachedIDs []int
	if nodeID > 0 || ib.Protocol == model.WireGuard || ib.Protocol == model.AmneziaWG {
		if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ?", inboundId).Pluck("client_id", &detachedIDs).Error; err != nil {
			return err
		}
	}
	linked := tx.Model(&model.ClientInbound{}).Select("client_id").Where("inbound_id = ?", inboundId)
	if err := clearAttachedSyncOrphanMarks(tx.Model(&model.ClientRecord{}).Where("id IN (?)", linked)); err != nil {
		return err
	}
	if err := tx.Where("inbound_id = ?", inboundId).Delete(&model.ClientInbound{}).Error; err != nil {
		return err
	}
	if err := handOverTunnelFields(tx, inboundId, inboundClientMeta{protocol: ib.Protocol, nodeID: ib.NodeID}, detachedIDs); err != nil {
		return err
	}
	if err := database.ClearInboundNodeStateTx(tx, inboundId); err != nil {
		return err
	}
	if nodeID > 0 && len(detachedIDs) > 0 {
		return database.CaptureFormerPeerReplicasTx(tx, nodeID, detachedIDs)
	}
	return nil
}

type clientStatsIdentity struct {
	UUID  string
	Email string
	SubID string
}

func (s *ClientService) listStatsIdentitiesForInbounds(tx *gorm.DB, inboundIDs []int, emailOnly ...bool) (map[int][]clientStatsIdentity, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	out := make(map[int][]clientStatsIdentity)
	projection := "client_inbounds.inbound_id, clients.email"
	if len(emailOnly) == 0 || !emailOnly[0] {
		projection += ", clients.uuid, clients.sub_id"
	}
	for _, batch := range chunkInts(uniqueInts(inboundIDs), sqlInChunk) {
		var rows []struct {
			InboundID int    `gorm:"column:inbound_id"`
			UUID      string `gorm:"column:uuid"`
			Email     string `gorm:"column:email"`
			SubID     string `gorm:"column:sub_id"`
		}
		err := tx.Table("clients").
			Select(projection).
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Where("client_inbounds.inbound_id IN ?", batch).
			Order("client_inbounds.inbound_id ASC, clients.id ASC").
			Find(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.InboundID] = append(out[row.InboundID], clientStatsIdentity{
				UUID: row.UUID, Email: row.Email, SubID: row.SubID,
			})
		}
	}
	return out, nil
}

func (s *ClientService) ListForInbound(tx *gorm.DB, inboundId int) ([]model.Client, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	type joinedRow struct {
		model.ClientRecord
		FlowOverride    string
		InboundPassword string
	}
	var rows []joinedRow
	err := tx.Table("clients").
		Select("clients.*, client_inbounds.flow_override AS flow_override, client_inbounds.password AS inbound_password").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Where("client_inbounds.inbound_id = ?", inboundId).
		Order("clients.id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}

	out := make([]model.Client, 0, len(rows))
	for i := range rows {
		c := rows[i].ToClient()
		c.Flow = rows[i].FlowOverride
		c.Password = cmp.Or(rows[i].InboundPassword, c.Password)
		out = append(out, *c)
	}
	return out, nil
}

// ListForInboundBySubId is ListForInbound for one subscription id. Both filter columns are indexed, so the
// subscription server never parses the inbound's settings.
func (s *ClientService) ListForInboundBySubId(tx *gorm.DB, inboundId int, subId string, observe func(model.Client, SubscriptionFetchIdentity)) ([]model.Client, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	type joinedRow struct {
		model.ClientRecord
		FlowOverride    string
		InboundPassword string
	}
	var rows []joinedRow
	err := tx.Table("clients").
		Select("clients.*, client_inbounds.flow_override AS flow_override, client_inbounds.password AS inbound_password").
		Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
		Where("client_inbounds.inbound_id = ? AND clients.sub_id = ?", inboundId, subId).
		Order("clients.id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}

	out := make([]model.Client, 0, len(rows))
	for i := range rows {
		c := rows[i].ToClient()
		c.Flow = rows[i].FlowOverride
		c.Password = cmp.Or(rows[i].InboundPassword, c.Password)
		if observe != nil {
			record := rows[i].ClientRecord
			observe(*c, SubscriptionFetchIdentity{
				ClientID: record.Id, InboundID: inboundId, Email: record.Email,
				SubID: record.SubID, Revision: record.SnapshotRevision,
			})
		}
		out = append(out, *c)
	}
	return out, nil
}

type inboundClientValidationError struct {
	inboundID int
	cause     error
}

func (e *inboundClientValidationError) Error() string { return e.cause.Error() }
func (e *inboundClientValidationError) Unwrap() error { return e.cause }

var errTuicDuplicateUUID = errors.New("TUIC: duplicate client UUID within inbound")

// validateProtocolClients runs inside the write every path linking clients to an inbound
// shares, so a client the protocol's core config would refuse never reaches it.
func (s *ClientService) validateProtocolClients(tx *gorm.DB, protocol model.Protocol, inboundID int, changed []model.Client, detached []string, prune bool) error {
	switch protocol {
	case model.TUIC:
		return s.validateTuicIdentities(tx, inboundID, changed, detached, prune)
	case model.MASQUE:
		if err := validateMasqueEmails(changed); err != nil {
			return &inboundClientValidationError{inboundID, err}
		}
	}
	return nil
}

// MASQUE sends the email as the Basic-auth user, so xray-core refuses the whole inbound,
// and with it the Xray start, over one email holding ":".
func validateMasqueEmails(clients []model.Client) error {
	for _, client := range clients {
		if strings.Contains(client.Email, ":") {
			return fmt.Errorf("MASQUE: client email %q cannot contain \":\"", client.Email)
		}
	}
	return nil
}

// checkEmailOnInbounds refuses an email the protocol of one of the inbounds cannot carry: a client has one
// email on all of them.
func checkEmailOnInbounds(inboundIDs []int, email string) error {
	for _, batch := range chunkInts(inboundIDs, sqlInChunk) {
		var protocols []model.Protocol
		if err := database.GetDB().Model(&model.Inbound{}).Where("id IN ?", batch).
			Distinct().Pluck("protocol", &protocols).Error; err != nil {
			return err
		}
		clients := []model.Client{{Email: email}}
		for _, protocol := range protocols {
			if err := validateTuicClientEmails(protocol, clients); err != nil {
				return err
			}
			if protocol == model.MASQUE {
				if err := validateMasqueEmails(clients); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *ClientService) validateTuicIdentities(tx *gorm.DB, inboundID int, changed []model.Client, detached []string, prune bool) error {
	candidates := append([]model.Client(nil), changed...)
	if !prune {
		current, err := s.ListForInbound(tx, inboundID)
		if err != nil {
			return err
		}
		excluded := make(map[string]bool)
		for _, client := range changed {
			excluded[client.Email] = true
		}
		for _, email := range detached {
			excluded[email] = true
		}
		for _, client := range current {
			if !excluded[client.Email] {
				candidates = append(candidates, client)
			}
		}
	}
	holders := make(tuicIDHolders)
	for _, client := range candidates {
		if err := holders.check(client); err != nil {
			return &inboundClientValidationError{inboundID, err}
		}
		holders.take(client)
	}
	return nil
}

// tuicIDHolders maps the UUIDs of a TUIC inbound to the emails of the clients that have them.
type tuicIDHolders map[uuid.UUID]string

func (h tuicIDHolders) check(client model.Client) error {
	if client.ID == "" {
		return nil
	}
	id, err := uuid.Parse(client.ID)
	if err != nil {
		return errors.New("TUIC: invalid client UUID")
	}
	if email, held := h[id]; held && email != client.Email {
		return errTuicDuplicateUUID
	}
	return nil
}

func (h tuicIDHolders) take(client model.Client) {
	if id, err := uuid.Parse(client.ID); err == nil {
		h[id] = client.Email
	}
}

// protocolGate asks of one new client what validateProtocolClients asks of the whole write, so that a
// batch leaves that client out instead of failing with it.
type protocolGate struct {
	tuicIDs map[int]tuicIDHolders
}

func (s *ClientService) newProtocolGate(tx *gorm.DB, inbounds map[int]*model.Inbound) (*protocolGate, error) {
	gate := &protocolGate{tuicIDs: make(map[int]tuicIDHolders)}
	for id, inbound := range inbounds {
		if inbound == nil || inbound.Protocol != model.TUIC {
			continue
		}
		current, err := s.ListForInbound(tx, id)
		if err != nil {
			return nil, err
		}
		gate.tuicIDs[id] = make(tuicIDHolders, len(current))
		for _, client := range current {
			gate.tuicIDs[id].take(client)
		}
	}
	return gate, nil
}

func (g *protocolGate) check(inbound *model.Inbound, client model.Client) error {
	switch inbound.Protocol {
	case model.TUIC:
		return g.tuicIDs[inbound.Id].check(client)
	case model.MASQUE:
		return validateMasqueEmails([]model.Client{client})
	}
	return nil
}

// admit holds the client's place against those that follow it in the batch.
func (g *protocolGate) admit(inboundID int, client model.Client) {
	if holders := g.tuicIDs[inboundID]; holders != nil {
		holders.take(client)
	}
}
