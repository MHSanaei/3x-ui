package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
)

var errClientAttachChanged = errors.New("client changed while attachment was in progress; reload it and retry")

type clientRecordVersion struct {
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
	versions   map[string]clientRecordVersion
	legacySubs map[string]string
	createdAt  int64
}

func newClientAttachBindings(generation uint64, records []*model.ClientRecord) *clientAttachBindings {
	b := &clientAttachBindings{
		generation: generation, versions: make(map[string]clientRecordVersion, len(records)),
		createdAt: time.Now().UnixMilli(),
	}
	for _, row := range records {
		b.versions[row.Email] = clientRecordVersion{ID: row.Id, Email: row.Email, SnapshotRevision: row.SnapshotRevision}
		if strings.TrimSpace(row.SubID) == "" {
			if b.legacySubs == nil {
				b.legacySubs = make(map[string]string)
			}
			b.legacySubs[row.Email] = random.NumLower(16)
		}
	}
	return b
}

// Fill missing legacy identity fields once for all targets in this request.
func (b *clientAttachBindings) prepare(client *model.Client) {
	if subID := b.legacySubs[client.Email]; subID != "" {
		client.SubID = subID
	}
	if client.CreatedAt == 0 {
		client.CreatedAt = b.createdAt
	}
}

// Fill shared credentials during attachment planning. Address allocation still
// runs in each tunnel's apply path against its own subnet and used addresses.
func (s *ClientService) fillAttachProtocolDefaults(client *model.Client, inbound *model.Inbound) error {
	if (inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG) &&
		client.PrivateKey == "" && client.PublicKey == "" {
		if err := defaultTunnelPeerKeypair(client); err != nil {
			return err
		}
	}
	return s.fillProtocolDefaults(client, inbound)
}

func (b *clientAttachBindings) load(tx *gorm.DB, emails []string) ([]clientRecordVersion, error) {
	if database.ConnectionGeneration() != b.generation {
		return nil, ErrDatabaseRestoring
	}
	ids := make([]int, 0, len(emails))
	for _, email := range emails {
		version := b.versions[email]
		if version.ID == 0 || version.SnapshotRevision == "" || strings.TrimSpace(email) != email {
			return nil, fmt.Errorf("client %q: %w", email, errClientAttachChanged)
		}
		ids = append(ids, version.ID)
	}
	slices.Sort(ids)
	var current []clientRecordVersion
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []clientRecordVersion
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
	var next []clientRecordVersion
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
