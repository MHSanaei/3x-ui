package service

import (
	"context"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type groupClientIdentity struct {
	ID               int
	Email            string
	SnapshotRevision string
}

// GroupBulkScope fixes the clients of one bulk operation by record id, so a client that is
// replaced or leaves the group while the operation runs is not written.
type GroupBulkScope struct {
	group string
	// byEmail marks clients that were named one by one: their group does not matter.
	byEmail          bool
	emails           []string
	ids              map[string]int
	deleteGeneration uint64
	deleteRevisions  map[string]string
	// Only the adjustment's serialized writer publishes completed inbound mutations.
	committedAdjustments map[string]bool
}

func emailBulkScope(records map[string]*model.ClientRecord) *GroupBulkScope {
	scope := &GroupBulkScope{byEmail: true, ids: make(map[string]int, len(records))}
	for email, rec := range records {
		scope.ids[email] = rec.Id
	}
	return scope
}

func groupClientEmails(rows []groupClientIdentity) []string {
	emails := make([]string, 0, len(rows))
	for _, row := range rows {
		emails = append(emails, row.Email)
	}
	return emails
}

func ResolveGroupBulkScope(ctx context.Context, group, token string) (*GroupBulkScope, error) {
	end, ok := BeginDatabaseWork()
	if !ok {
		return nil, ErrDatabaseRestoring
	}
	defer end()
	generation := database.ConnectionGeneration()
	db := database.GetDB().WithContext(ctx)
	scope, err := findGroupClientScope(db, group, "remove")
	if err != nil {
		return nil, err
	}
	q := scope.candidates(db)
	var rows []groupClientIdentity
	if token != "" {
		rows, err = scope.frozenClients(q, GroupClientSelection{ScopeToken: token})
	} else {
		err = q.Select("c.id, c.email, c.snapshot_revision").Order("c.id").Scan(&rows).Error
	}
	if err != nil {
		return nil, err
	}
	targets := &GroupBulkScope{
		group: scope.name, emails: groupClientEmails(rows), ids: make(map[string]int, len(rows)),
		deleteGeneration: generation, deleteRevisions: make(map[string]string, len(rows)),
	}
	for _, row := range rows {
		targets.ids[row.Email] = row.ID
		targets.deleteRevisions[row.Email] = row.SnapshotRevision
	}
	return targets, nil
}

func (scope *GroupBulkScope) records(db *gorm.DB, emails []string, lock bool) (map[string]*model.ClientRecord, error) {
	if scope == nil {
		return clientRecordsByEmail(db, emails)
	}
	ids := make([]int, 0, len(emails))
	for _, email := range emails {
		if id, ok := scope.ids[email]; ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	matches := make(map[string]*model.ClientRecord, len(ids))
	for _, batch := range chunkInts(ids, sqlInChunk) {
		q := db.Where("id IN ?", batch).Order("id")
		if !scope.byEmail && scope.committedAdjustments == nil {
			q = q.Where("group_name = ?", scope.group)
		}
		if lock && db.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		var rows []model.ClientRecord
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			if scope.ids[rows[i].Email] == rows[i].Id && (scope.byEmail || rows[i].Group == scope.group || scope.committedAdjustments[rows[i].Email]) {
				matches[rows[i].Email] = &rows[i]
			}
		}
	}
	return matches, nil
}

// Lock the original records and check the link used to plan this inbound write.
func (scope *GroupBulkScope) inboundRecords(tx *gorm.DB, inboundID int, emails []string) (map[string]*model.ClientRecord, error) {
	if scope == nil {
		return nil, nil
	}
	records, err := scope.linkedRecords(tx, inboundID, emails)
	if err != nil {
		return nil, err
	}
	if len(records) != len(emails) {
		return nil, scope.staleError()
	}
	return records, nil
}

// linkedRecords locks and returns the original records that are still on the inbound.
func (scope *GroupBulkScope) linkedRecords(tx *gorm.DB, inboundID int, emails []string) (map[string]*model.ClientRecord, error) {
	records, err := scope.records(tx, emails, true)
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(records))
	for _, rec := range records {
		ids = append(ids, rec.Id)
	}
	slices.Sort(ids)
	onInbound := make(map[int]bool, len(ids))
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var linked []int
		q := tx.Model(&model.ClientInbound{}).
			Where("inbound_id = ? AND client_id IN ?", inboundID, batch).Order("client_id")
		if tx.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Pluck("client_id", &linked).Error; err != nil {
			return nil, err
		}
		for _, id := range linked {
			onInbound[id] = true
		}
	}
	maps.DeleteFunc(records, func(_ string, rec *model.ClientRecord) bool { return !onInbound[rec.Id] })
	return records, nil
}

func (scope *GroupBulkScope) staleError() error {
	if scope.byEmail {
		return errAdjustClientChanged
	}
	return errGroupSelectionStale
}

func (scope *GroupBulkScope) skipReason() string {
	if scope == nil || scope.byEmail {
		return "client not found"
	}
	return errGroupSelectionStale.Error()
}

func linkedBulkDeleteClients(tx *gorm.DB, ids []int) (map[int]bool, error) {
	matches := make(map[int]bool)
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var linked []int
		err := tx.Model(&model.ClientInbound{}).Where("client_id IN ?", batch).Distinct().Pluck("client_id", &linked).Error
		if err != nil {
			return nil, err
		}
		for _, id := range linked {
			matches[id] = true
		}
	}
	return matches, nil
}
