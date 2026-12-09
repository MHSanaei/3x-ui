package service

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

var errClientAttachChanged = errors.New("client changed while attachment was in progress; reload it and retry")

type clientAttachVersion struct {
	ID               int
	Email            string
	SnapshotRevision string
}

// The database stamps a fresh revision on every insert, including an explicit
// ID reuse or a legacy client without a creation timestamp. Substantive edits
// also change it, so a stale attach cannot copy outdated fields onto the client.
type clientAttachBindings struct {
	mu         sync.Mutex
	generation uint64
	versions   map[string]clientAttachVersion
}

func newClientAttachBindings(generation uint64, records []*model.ClientRecord) *clientAttachBindings {
	b := &clientAttachBindings{generation: generation, versions: make(map[string]clientAttachVersion, len(records))}
	for _, row := range records {
		b.versions[row.Email] = clientAttachVersion{ID: row.Id, Email: row.Email, SnapshotRevision: row.SnapshotRevision}
	}
	return b
}

func (b *clientAttachBindings) load(tx *gorm.DB, emails []string) ([]clientAttachVersion, error) {
	if database.ConnectionGeneration() != b.generation {
		return nil, ErrDatabaseRestoring
	}
	ids := make([]int, 0, len(emails))
	for _, email := range emails {
		version := b.versions[email]
		if version.ID == 0 || version.SnapshotRevision == "" {
			return nil, fmt.Errorf("client %q: %w", email, errClientAttachChanged)
		}
		ids = append(ids, version.ID)
	}
	slices.Sort(ids)
	var current []clientAttachVersion
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []clientAttachVersion
		q := tx.Model(&model.ClientRecord{}).Select("id", "email", "snapshot_revision").Where("id IN ?", batch).Order("id")
		if tx.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{Strength: "NO KEY UPDATE"})
		}
		if err := q.Scan(&rows).Error; err != nil {
			return nil, err
		}
		current = append(current, rows...)
	}
	if len(current) != len(ids) {
		return nil, errClientAttachChanged
	}
	return current, nil
}

func (b *clientAttachBindings) check(tx *gorm.DB, emails []string) error {
	current, err := b.load(tx, emails)
	if err != nil {
		return err
	}
	for _, row := range current {
		if b.versions[row.Email] != row {
			return fmt.Errorf("client %q: %w", row.Email, errClientAttachChanged)
		}
	}
	return nil
}

func (b *clientAttachBindings) commit(mutation *inboundClientMutation, inbound *model.Inbound, clients []model.Client, write func(*gorm.DB) error) error {
	emails := make([]string, 0, len(clients))
	for _, client := range clients {
		emails = append(emails, client.Email)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var next []clientAttachVersion
	return mutation.commitThen(inbound, nodeClientDelta, func(tx *gorm.DB) error {
		if err := b.check(tx, emails); err != nil {
			return err
		}
		if err := write(tx); err != nil {
			return err
		}
		// This request can mint credentials while attaching to one inbound.
		// Advance only to its own committed revisions before another fanout uses them.
		var err error
		next, err = b.load(tx, emails)
		if err != nil {
			return err
		}
		for _, row := range next {
			if b.versions[row.Email].ID != row.ID || row.SnapshotRevision == "" {
				return errClientAttachChanged
			}
		}
		return nil
	}, func() {
		for _, row := range next {
			b.versions[row.Email] = row
		}
	})
}
