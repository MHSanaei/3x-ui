package service

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const globalTrafficHeartbeatInterval = time.Hour

// hasFreshGlobalTraffic stops at the first fresh row; COUNT with LIMIT still counted them all.
// It probes on every call so a new push or a stale master takes effect at once.
func hasFreshGlobalTraffic(db *gorm.DB, freshSince int64) bool {
	fresh, _ := queryFreshGlobalTraffic(db, freshSince)
	return fresh
}

func queryFreshGlobalTraffic(db *gorm.DB, freshSince int64) (bool, error) {
	var fresh bool
	err := db.Raw("SELECT EXISTS (SELECT 1 FROM client_global_traffics WHERE updated_at >= ?)", freshSince).
		Scan(&fresh).Error
	return fresh && err == nil, err
}

// AcceptGlobalTraffic overwrites hosted clients' per-master usage, including lower resets. Identical usage
// refreshes hourly; the counters of client_traffics remain local-only for delta accounting.
func (s *InboundService) AcceptGlobalTraffic(masterGuid string, traffics []*xray.ClientTraffic) error {
	masterGuid = strings.TrimSpace(masterGuid)
	if masterGuid == "" || len(masterGuid) > maxPanelGuidLen {
		return nil
	}
	emails := make([]string, 0, len(traffics))
	byEmail := make(map[string]*xray.ClientTraffic, len(traffics))
	for _, t := range traffics {
		if t == nil || t.Email == "" {
			continue
		}
		if _, dup := byEmail[t.Email]; !dup {
			emails = append(emails, t.Email)
		}
		byEmail[t.Email] = t
	}
	if len(emails) == 0 {
		return nil
	}

	end, allowed := BeginDatabaseWork()
	if !allowed {
		return ErrDatabaseRestoring
	}
	defer end()
	generation := database.ConnectionGeneration()
	observed, err := loadGlobalTrafficBindings(database.GetDB(), emails)
	if err != nil || len(observed) == 0 {
		return err
	}

	return submitTrafficWriteBackground(func() error {
		if generation != database.ConnectionGeneration() {
			return ErrDatabaseRestoring
		}
		return database.GetDB().Transaction(func(tx *gorm.DB) error {
			if err := database.LockPostgresWriter(tx); err != nil {
				return err
			}
			current, err := loadGlobalTrafficBindings(tx, emails)
			if err != nil {
				return err
			}

			now := tx.NowFunc()
			updatedAt := now.UnixMilli()
			heartbeatCutoff := now.Add(-globalTrafficHeartbeatInterval).UnixMilli()
			rows := make([]model.ClientGlobalTraffic, 0, len(observed))
			for _, email := range emails {
				original, ok := observed[email]
				if !ok || current[email] != original {
					continue
				}
				t := byEmail[email]
				rows = append(rows, model.ClientGlobalTraffic{
					MasterGuid: masterGuid,
					Email:      email,
					Up:         t.Up,
					Down:       t.Down,
					UpdatedAt:  updatedAt,
				})
			}

			for _, batch := range chunkGlobalRows(rows, 200) {
				if err := tx.Clauses(clause.OnConflict{
					Columns:   []clause.Column{{Name: "master_guid"}, {Name: "email"}},
					DoUpdates: clause.AssignmentColumns([]string{"up", "down", "updated_at"}),
					Where: clause.Where{Exprs: []clause.Expression{clause.Expr{
						SQL: `(client_global_traffics.up IS NULL
							OR client_global_traffics.up <> excluded.up
							OR client_global_traffics.down IS NULL
							OR client_global_traffics.down <> excluded.down
							OR client_global_traffics.updated_at IS NULL
							OR client_global_traffics.updated_at <= ?)`,
						Vars: []any{heartbeatCutoff},
					}}},
				}).Create(&batch).Error; err != nil {
					return err
				}
			}
			return takeOverRenewalCounts(tx, rows, byEmail)
		})
	})
}

// takeOverRenewalCounts raises this panel's count of a prepaid plan's renewals to the pushing panel's. It
// counts only those it made itself, and would go on renewing a plan that has ended there.
func takeOverRenewalCounts(tx *gorm.DB, hosted []model.ClientGlobalTraffic, pushed map[string]*xray.ClientTraffic) error {
	byCount := make(map[int][]string)
	for _, row := range hosted {
		if count := pushed[row.Email].ResetCount; count > 0 {
			byCount[count] = append(byCount[count], row.Email)
		}
	}
	for _, count := range slices.Sorted(maps.Keys(byCount)) {
		for _, batch := range chunkStrings(byCount[count], sqlInChunk) {
			if err := tx.Model(&xray.ClientTraffic{}).
				Where("email IN ? AND reset_max > 0 AND reset_count < ?", batch, count).
				UpdateColumn("reset_count", count).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

type globalTrafficBinding struct {
	ID               int
	Email            string
	SnapshotRevision string
}

// The receive-side binding protects work delayed in this process's writer
// queue. The legacy wire payload carries no client incarnation, so a message
// first received after same-email recreation is indistinguishable (#7463, #7464).
func loadGlobalTrafficBindings(db *gorm.DB, emails []string) (map[string]globalTrafficBinding, error) {
	bindings := make(map[string]globalTrafficBinding, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []globalTrafficBinding
		if err := db.Table("client_traffics AS ct").
			Select("ct.id, ct.email, COALESCE(c.snapshot_revision, '') AS snapshot_revision").
			Joins("LEFT JOIN clients AS c ON c.email = ct.email").
			Where("ct.email IN ?", batch).
			Where("ct.email NOT IN (?)", tsubasaClientEmails(db)).
			Where("(ct.inbound_id IS NULL OR ct.inbound_id NOT IN (?))", db.Model(&model.Inbound{}).Select("id").Where("protocol = ?", model.Tsubasa)).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			bindings[row.Email] = row
		}
	}
	return bindings, nil
}

func chunkGlobalRows(rows []model.ClientGlobalTraffic, size int) [][]model.ClientGlobalTraffic {
	if len(rows) == 0 {
		return nil
	}
	out := make([][]model.ClientGlobalTraffic, 0, (len(rows)+size-1)/size)
	for start := 0; start < len(rows); start += size {
		end := min(start+size, len(rows))
		out = append(out, rows[start:end])
	}
	return out
}

// overlayGlobalTraffic applies each direction's largest fresh per-master value for display.
// Stored local counters remain untouched; stale masters cannot inflate usage (#6113).
func overlayGlobalTraffic(db *gorm.DB, rows []*xray.ClientTraffic) {
	if len(rows) == 0 {
		return
	}
	freshSince := globalTrafficFreshSince(db.NowFunc())
	// Cheap short-circuit for the common case (a panel no master pushes to).
	if !hasFreshGlobalTraffic(db, freshSince) {
		return
	}
	if err := applyFreshGlobalTraffic(db, rows, freshSince); err != nil {
		logger.Warning("overlayGlobalTraffic:", err)
	}
}

func applyFreshGlobalTraffic(db *gorm.DB, rows []*xray.ClientTraffic, freshSince int64) error {
	return applyFreshGlobalTrafficByIdentity(db, rows, freshSince, strings.ToLower)
}

func applyFreshGlobalTrafficByIdentity(db *gorm.DB, rows []*xray.ClientTraffic, freshSince int64, identity func(string) string) error {
	emails := make([]string, 0, len(rows))
	byEmail := make(map[string][]*xray.ClientTraffic, len(rows))
	for _, r := range rows {
		if r == nil || r.Email == "" {
			continue
		}
		key := identity(r.Email)
		if _, ok := byEmail[key]; !ok {
			emails = append(emails, r.Email)
		}
		byEmail[key] = append(byEmail[key], r)
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var globals []model.ClientGlobalTraffic
		if err := db.Where("email IN ? AND updated_at >= ?", batch, freshSince).Find(&globals).Error; err != nil {
			return err
		}
		for i := range globals {
			for _, r := range byEmail[identity(globals[i].Email)] {
				if globals[i].Up > r.Up {
					r.Up = globals[i].Up
				}
				if globals[i].Down > r.Down {
					r.Down = globals[i].Down
				}
			}
		}
	}
	return nil
}

// overlayGlobalTrafficValues is overlayGlobalTraffic for value slices.
func overlayGlobalTrafficValues(db *gorm.DB, rows []xray.ClientTraffic) {
	if len(rows) == 0 {
		return
	}
	ptrs := make([]*xray.ClientTraffic, 0, len(rows))
	for i := range rows {
		ptrs = append(ptrs, &rows[i])
	}
	overlayGlobalTraffic(db, ptrs)
}

// GetNodeClientTraffics returns this panel's aggregated traffic rows for the
// clients known to live on the given node (those with a delta baseline) —
// the payload for Remote.PushGlobalClientTraffics. The rows carry the global
// overlay so a mid-chain panel forwards the widest view it has seen, not just
// its own aggregate.
func (s *InboundService) GetNodeClientTraffics(nodeID int) ([]*xray.ClientTraffic, error) {
	db := database.GetDB()
	emails, err := nodeHostedEmails(db, nodeID)
	if err != nil {
		return nil, err
	}
	if len(emails) == 0 {
		return nil, nil
	}
	out := make([]*xray.ClientTraffic, 0, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var page []*xray.ClientTraffic
		if err := db.Model(xray.ClientTraffic{}).Where("email IN ?", batch).Find(&page).Error; err != nil {
			return nil, err
		}
		out = append(out, page...)
	}
	overlayGlobalTraffic(db, out)
	return out, nil
}

// overlayInboundsClientStats applies the global overlay to every preloaded
// ClientStats row across the given inbounds. UI read paths only — never the
// full /panel/api/inbounds/list payload, which doubles as the traffic
// snapshot masters poll: overlaying that would leak pushed globals back into
// the masters' delta accounting.
func (s *InboundService) overlayInboundsClientStats(db *gorm.DB, inbounds []*model.Inbound) {
	overlayGlobalTraffic(db, inboundClientStatsPointers(inbounds))
}

func inboundClientStatsPointers(inbounds []*model.Inbound) []*xray.ClientTraffic {
	rows := make([]*xray.ClientTraffic, 0)
	for _, ib := range inbounds {
		for j := range ib.ClientStats {
			rows = append(rows, &ib.ClientStats[j])
		}
	}
	return rows
}

// clearGlobalTraffic drops every master's pushed rows for the given emails.
// Used by client deletion and traffic-reset flows: after a node-local reset
// the next master push restores the master's (authoritative) numbers, and
// after a master-side reset that push carries the reset values anyway.
func clearGlobalTraffic(tx *gorm.DB, emails ...string) error {
	if len(emails) == 0 {
		return nil
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		if err := tx.Where("email IN ?", batch).Delete(&model.ClientGlobalTraffic{}).Error; err != nil {
			return err
		}
	}
	return nil
}
