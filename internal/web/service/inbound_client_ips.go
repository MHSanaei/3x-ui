package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *InboundService) GetAllInboundClientIps() ([]model.InboundClientIps, error) {
	db := database.GetDB()
	var ips []model.InboundClientIps
	if err := db.Model(&model.InboundClientIps{}).Find(&ips).Error; err != nil {
		return nil, err
	}
	return filterFreshInboundClientIps(ips, time.Now().Unix()-clientIpStaleAfterSeconds), nil
}

// nodeHostedEmails is every client one node serves, its descendants' included.
// Per-node pushes are scoped to it so their cost tracks the node, not the fleet.
func nodeHostedEmails(db *gorm.DB, nodeID int) ([]string, error) {
	var emails []string
	err := db.Model(&model.NodeClientTraffic{}).Where("node_id = ?", nodeID).Pluck("email", &emails).Error
	return emails, err
}

// GetNodeInboundClientIps returns the IP rows of the clients nodeID hosts: a node's
// IP-limit job reads no other row, so pushing the rest only made it echo them back.
func (s *InboundService) GetNodeInboundClientIps(nodeID int) ([]model.InboundClientIps, error) {
	db := database.GetDB()
	emails, err := nodeHostedEmails(db, nodeID)
	if err != nil || len(emails) == 0 {
		return nil, err
	}
	var ips []model.InboundClientIps
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var page []model.InboundClientIps
		if err := db.Where("client_email IN ?", batch).Find(&page).Error; err != nil {
			return nil, err
		}
		ips = append(ips, page...)
	}
	return filterFreshInboundClientIps(ips, time.Now().Unix()-clientIpStaleAfterSeconds), nil
}

// filterFreshInboundClientIps keeps only 30-minute live entries for node sync so
// retained history never bloats cluster payloads or resurrects cleared rows.
func filterFreshInboundClientIps(rows []model.InboundClientIps, cutoff int64) []model.InboundClientIps {
	out := make([]model.InboundClientIps, 0, len(rows))
	for _, row := range rows {
		if row.Ips == "" {
			continue
		}
		var entries []model.ClientIpEntry
		if err := json.Unmarshal([]byte(row.Ips), &entries); err != nil {
			out = append(out, row)
			continue
		}
		fresh := RetainClientIpEntries(nil, entries, cutoff, 0, false)
		if len(fresh) == 0 {
			continue
		}
		encoded, err := model.MarshalClientIpEntries(fresh)
		if err != nil {
			continue
		}
		row.Ips = encoded
		out = append(out, row)
	}
	return out
}

// Match the scanner's 30-minute retention so sync cannot resurrect pruned IPs.
const clientIpStaleAfterSeconds = int64(30 * 60)

// RetainClientIpEntries merges old and incoming IPs, keeping active addresses
// and up to historyLimit newest historical entries (or only fresh ones when 0).
func RetainClientIpEntries(old, incoming []model.ClientIpEntry, cutoff int64, historyLimit int, incomingAlwaysLive bool) []model.ClientIpEntry {
	if historyLimit > MaxClientIpHistoryLimit {
		historyLimit = MaxClientIpHistoryLimit
	}
	ipMap := make(map[string]int64, len(old)+len(incoming))
	var liveSet map[string]bool
	if historyLimit > 0 {
		liveSet = make(map[string]bool, len(incoming))
	}
	for _, e := range old {
		if e.IP == "" {
			continue
		}
		if historyLimit <= 0 && e.Timestamp < cutoff {
			continue
		}
		if cur, ok := ipMap[e.IP]; !ok || e.Timestamp > cur {
			ipMap[e.IP] = e.Timestamp
		}
		if historyLimit > 0 && e.Timestamp >= cutoff {
			liveSet[e.IP] = true
		}
	}
	for _, e := range incoming {
		if e.IP == "" {
			continue
		}
		if historyLimit <= 0 && !incomingAlwaysLive && e.Timestamp < cutoff {
			continue
		}
		if cur, ok := ipMap[e.IP]; !ok || e.Timestamp > cur {
			ipMap[e.IP] = e.Timestamp
		}
		if historyLimit > 0 && (incomingAlwaysLive || e.Timestamp >= cutoff) {
			liveSet[e.IP] = true
		}
	}
	if historyLimit <= 0 {
		out := make([]model.ClientIpEntry, 0, len(ipMap))
		for ip, ts := range ipMap {
			out = append(out, model.ClientIpEntry{IP: ip, Timestamp: ts})
		}
		return out
	}

	active := make([]model.ClientIpEntry, 0, len(liveSet))
	historical := make([]model.ClientIpEntry, 0, len(ipMap))
	for ip, ts := range ipMap {
		entry := model.ClientIpEntry{IP: ip, Timestamp: ts}
		if liveSet[ip] {
			active = append(active, entry)
		} else {
			historical = append(historical, entry)
		}
	}
	if len(active) >= historyLimit || len(historical) == 0 {
		return active
	}
	remaining := historyLimit - len(active)
	if len(historical) > remaining {
		model.SortClientIpEntries(historical)
		historical = historical[len(historical)-remaining:]
	}
	return append(active, historical...)
}

// mergeClientIpEntries keeps each retained IP's maximum timestamp.
func mergeClientIpEntries(old, incoming []model.ClientIpEntry, cutoff int64, historyLimit int) []model.ClientIpEntry {
	return RetainClientIpEntries(old, incoming, cutoff, historyLimit, false)
}

// MergeInboundClientIps unions remote observations without losing concurrent scanner writes.
func (s *InboundService) MergeInboundClientIps(incomingIps []model.InboundClientIps) error {
	return mergeInboundClientIps(database.GetDB(), nil, nil, incomingIps)
}

func mergeInboundClientIps(db *gorm.DB, reporter *model.Node, scope *flatNodeIPScope, incomingIps []model.InboundClientIps) error {
	now := time.Now().Unix()
	cutoff := now - clientIpStaleAfterSeconds
	historyLimit, err := (&SettingService{}).ClampedClientIpHistoryLimit()
	if err != nil {
		return err
	}

	// All sync writers take row locks in email order to avoid PostgreSQL deadlocks.
	sort.Slice(incomingIps, func(i, j int) bool {
		return incomingIps[i].ClientEmail < incomingIps[j].ClientEmail
	})
	var emails []string
	currentMap := make(map[string]*model.InboundClientIps)
	if scope == nil {
		var rows []model.InboundClientIps
		if err := db.Find(&rows).Error; err != nil {
			return err
		}
		for i := range rows {
			currentMap[rows[i].ClientEmail] = &rows[i]
		}
	} else {
		for _, row := range incomingIps {
			emails = append(emails, row.ClientEmail)
		}
		emails = slices.Compact(emails)
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var rows []model.InboundClientIps
			if err := db.Where("client_email IN ?", batch).Find(&rows).Error; err != nil {
				return err
			}
			for i := range rows {
				currentMap[rows[i].ClientEmail] = &rows[i]
			}
		}
	}

	tx := db.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	if reporter != nil && tx.Name() != database.DialectPostgres {
		if err := lockOnlineNodeIPReporter(tx, reporter); err != nil {
			tx.Rollback()
			return err
		}
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()
	var eligible map[string]bool
	if scope != nil {
		var err error
		eligible, err = scope.qualify(tx, emails, currentMap)
		if err != nil {
			tx.Rollback()
			return err
		}
	}

	for _, incoming := range incomingIps {
		if incoming.ClientEmail == "" || incoming.Ips == "" || (scope != nil && !eligible[incoming.ClientEmail]) {
			continue
		}

		var incomingEntries []model.ClientIpEntry
		_ = json.Unmarshal([]byte(incoming.Ips), &incomingEntries)

		current, exists := currentMap[incoming.ClientEmail]
		if !exists {
			// A new row must contain at least one retained observation.
			fresh := mergeClientIpEntries(nil, incomingEntries, cutoff, historyLimit)
			if len(fresh) == 0 {
				continue
			}
			incoming.Ips, _ = model.MarshalClientIpEntries(fresh)
			// Remote primary keys belong to an independent database.
			incoming.Id = 0
			result := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "client_email"}},
				DoNothing: true,
			}).Create(&incoming)
			if result.Error != nil {
				tx.Rollback()
				return result.Error
			}
			if result.RowsAffected == 1 {
				currentMap[incoming.ClientEmail] = &incoming
				continue
			}
			current = &model.InboundClientIps{}
			if err := tx.Where("client_email = ?", incoming.ClientEmail).First(current).Error; err != nil {
				if scope != nil && errors.Is(err, gorm.ErrRecordNotFound) {
					continue
				}
				tx.Rollback()
				return err
			}
			currentMap[incoming.ClientEmail] = current
		}

		// check_client_ip_job rewrites this blob too; an unconditional Update loses
		// whichever writer commits second and its remote IPs with it (#6587).
		err := mergeExistingClientIps(tx, current, incomingEntries, cutoff, historyLimit, scope != nil)
		// The observation belongs to the email in the report. A concurrent
		// delete or rename can remove it while the poll waits for the row.
		if scope != nil && errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			tx.Rollback()
			return err
		}
	}
	// Client mutations lock flat IP rows before marking the node dirty.
	// Take the PostgreSQL reporter lock last and roll back obsolete reports.
	if reporter != nil && tx.Name() == database.DialectPostgres {
		if err := lockOnlineNodeIPReporter(tx, reporter); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit().Error
}

// ClientIpCasRetries bounds the re-reads after losing a compare-and-set. Running
// out is an error, so the caller retries on its next schedule instead of dropping IPs.
const ClientIpCasRetries = 8

// CasUpdateInboundClientIps writes newIps only while the row still holds expectedIps;
// updated=false with a nil error means another writer won and the caller must re-read.
func CasUpdateInboundClientIps(tx *gorm.DB, id int, expectedIps, newIps string) (updated bool, err error) {
	res := tx.Model(&model.InboundClientIps{}).
		Where("id = ? AND ips = ?", id, expectedIps).
		Update("ips", newIps)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}

// Seed the first CAS from the preload; only a competing write requires a re-read.
func mergeExistingClientIps(tx *gorm.DB, current *model.InboundClientIps, incoming []model.ClientIpEntry, cutoff int64, historyLimit int, polled bool) error {
	if polled {
		// Keep the observed email in every CAS attempt even if the ID is
		// still present after a concurrent rename.
		tx = tx.Where("client_email = ?", current.ClientEmail).Session(&gorm.Session{})
	}
	for attempt := range ClientIpCasRetries {
		var oldEntries []model.ClientIpEntry
		if current.Ips != "" {
			_ = json.Unmarshal([]byte(current.Ips), &oldEntries)
		}
		merged := mergeClientIpEntries(oldEntries, incoming, cutoff, historyLimit)
		mergedStr, _ := model.MarshalClientIpEntries(merged)
		if current.Ips == mergedStr {
			return nil
		}
		ok, err := CasUpdateInboundClientIps(tx, current.Id, current.Ips, mergedStr)
		if err != nil {
			return err
		}
		if ok {
			current.Ips = mergedStr
			return nil
		}
		if attempt+1 < ClientIpCasRetries {
			if err := tx.Where("id = ?", current.Id).First(current).Error; err != nil {
				return err
			}
		}
	}
	return fmt.Errorf("inbound_client_ips id=%d: exhausted CAS retries merging client IPs", current.Id)
}

func (s *InboundService) UpdateClientIPs(tx *gorm.DB, oldEmail string, newEmail string) error {
	// The caller only renames onto a free identity, so a row already sitting on
	// newEmail is stale tracking data — drop it instead of failing the edit.
	if oldEmail != newEmail {
		if tx.Name() == database.DialectPostgres {
			if _, err := lockFlatClientIPRows(tx, []string{oldEmail, newEmail}); err != nil {
				return err
			}
		}
		if err := tx.Where("client_email = ?", newEmail).Delete(model.InboundClientIps{}).Error; err != nil {
			return err
		}
	}
	return tx.Model(model.InboundClientIps{}).Where("client_email = ?", oldEmail).Update("client_email", newEmail).Error
}

func (s *InboundService) DelClientIPs(tx *gorm.DB, email string) error {
	return tx.Where("client_email = ?", email).Delete(model.InboundClientIps{}).Error
}

func (s *InboundService) delClientIPsByEmails(tx *gorm.DB, emails []string) error {
	const chunk = 400
	postgres := tx.Name() == database.DialectPostgres
	if postgres {
		emails = slices.Clone(emails)
		slices.Sort(emails)
	}
	for start := 0; start < len(emails); start += chunk {
		end := min(start+chunk, len(emails))
		query := tx.Where("client_email IN ?", emails[start:end])
		if postgres {
			ids, err := lockFlatClientIPRows(tx, emails[start:end])
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				continue
			}
			query = tx.Where("id IN ?", ids)
		}
		if err := query.Delete(model.InboundClientIps{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// Acquire flat IP row locks in the same byte order as the scanner and poller.
// The planner may visit a multi-row DELETE's targets in heap order instead.
func lockFlatClientIPRows(tx *gorm.DB, emails []string) ([]int, error) {
	var ids []int
	err := tx.Model(&model.InboundClientIps{}).Where("client_email IN ?", emails).
		Order(`client_email COLLATE "C"`).Clauses(clause.Locking{Strength: "UPDATE"}).Pluck("id", &ids).Error
	return ids, err
}

func (s *InboundService) GetInboundClientIps(clientEmail string) (string, error) {
	db := database.GetDB()
	InboundClientIps := &model.InboundClientIps{}
	err := db.Model(model.InboundClientIps{}).Where("client_email = ?", clientEmail).First(InboundClientIps).Error
	if err != nil {
		return "", err
	}

	if InboundClientIps.Ips == "" {
		return "", nil
	}

	var ipsWithTime []model.ClientIpEntry
	err = json.Unmarshal([]byte(InboundClientIps.Ips), &ipsWithTime)

	// If successfully parsed as new format, return with timestamps
	if err == nil && len(ipsWithTime) > 0 {
		return InboundClientIps.Ips, nil
	}

	// Otherwise, assume it's old format (simple string array)
	// Try to parse as simple array and convert to new format
	var oldIps []string
	err = json.Unmarshal([]byte(InboundClientIps.Ips), &oldIps)
	if err == nil && len(oldIps) > 0 {
		// Convert old format to new format with current timestamp
		newIpsWithTime := make([]model.ClientIpEntry, len(oldIps))
		for i, ip := range oldIps {
			newIpsWithTime[i] = model.ClientIpEntry{IP: ip, Timestamp: time.Now().Unix()}
		}
		result, _ := json.Marshal(newIpsWithTime)
		return string(result), nil
	}

	// Return as-is if parsing fails
	return InboundClientIps.Ips, nil
}

func (s *InboundService) ClearClientIps(clientEmail string) error {
	db := database.GetDB()
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(model.InboundClientIps{}).
			Where("client_email = ?", clientEmail).
			Update("ips", "").Error; err != nil {
			return err
		}
		return tx.Where("email = ?", clientEmail).Delete(&model.NodeClientIp{}).Error
	})
}

// PruneStaleClientIps enforces the configured IP retention policy for rows the
// online scan no longer rewrites.
func (s *InboundService) PruneStaleClientIps() error {
	db := database.GetDB()
	cutoff := time.Now().Unix() - clientIpStaleAfterSeconds
	historyLimit, err := (&SettingService{}).ClampedClientIpHistoryLimit()
	if err != nil {
		return err
	}

	var rows []model.InboundClientIps
	if err := db.Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		var entries []model.ClientIpEntry
		if row.Ips != "" {
			// Legacy blobs without timestamps stay untouched; the next scan rewrites them.
			if err := json.Unmarshal([]byte(row.Ips), &entries); err != nil {
				continue
			}
		}
		kept := mergeClientIpEntries(nil, entries, cutoff, historyLimit)
		if len(kept) == 0 {
			if err := db.Where(clientIpSnapshot(row.Id, row.Ips)).Delete(&model.InboundClientIps{}).Error; err != nil {
				return err
			}
			continue
		}
		if len(kept) == len(entries) {
			continue
		}
		encoded, _ := model.MarshalClientIpEntries(kept)
		if err := db.Model(&model.InboundClientIps{}).Where(clientIpSnapshot(row.Id, row.Ips)).Update("ips", encoded).Error; err != nil {
			return err
		}
	}
	return pruneStaleNodeClientIps(cutoff, historyLimit)
}

func clientIpSnapshot(id int, ips string) clause.Expression {
	idCol := clause.Column{Table: clause.CurrentTable, Name: "id"}
	ipsCol := clause.Column{Table: clause.CurrentTable, Name: "ips"}
	content := clause.Expression(clause.Eq{Column: ipsCol, Value: ips})
	if ips == "" {
		content = clause.Or(content, clause.Eq{Column: ipsCol, Value: nil})
	}
	return clause.And(clause.Eq{Column: idCol, Value: id}, content)
}

func isPostgresText(s string) bool {
	return strings.IndexByte(s, 0) < 0 && utf8.ValidString(s)
}

// nodeAttachedEmailSubset checks exact reported identities in one statement.
func nodeAttachedEmailSubset(db *gorm.DB, nodeID int, candidates []string) (map[string]struct{}, error) {
	if len(candidates) == 0 {
		return map[string]struct{}{}, nil
	}
	postgres := db.Name() == database.DialectPostgres
	wanted := make(map[string]struct{}, len(candidates))
	binarySQLite := false
	for _, email := range candidates {
		if !isPostgresText(email) {
			// PostgreSQL text cannot contain these bytes; SQLite may already store them.
			if postgres {
				continue
			}
			binarySQLite = true
		}
		wanted[email] = struct{}{}
	}
	if len(wanted) == 0 {
		return map[string]struct{}{}, nil
	}
	emails := make([]string, 0, len(wanted))
	for email := range wanted {
		if binarySQLite {
			email = hex.EncodeToString([]byte(email))
		}
		emails = append(emails, email)
	}
	encoded, err := json.Marshal(emails)
	if err != nil {
		return nil, err
	}
	source := "SELECT value FROM json_each(?)"
	switch {
	case postgres:
		source = "SELECT value FROM json_array_elements_text(CAST(? AS json))"
	case binarySQLite:
		source = "SELECT CAST(unhex(value) AS TEXT) FROM json_each(?)"
	}
	emails = emails[:0]
	err = db.Table("clients").
		Where("clients.email IN ("+source+")", string(encoded)).
		Where(`EXISTS (
			SELECT 1 FROM client_inbounds
			JOIN inbounds ON inbounds.id = client_inbounds.inbound_id
			WHERE client_inbounds.client_id = clients.id AND inbounds.node_id = ?
		)`, nodeID).
		Pluck("clients.email", &emails).Error
	if err != nil {
		return nil, err
	}
	attached := make(map[string]struct{}, len(emails))
	for _, email := range emails {
		if _, exact := wanted[email]; exact {
			attached[email] = struct{}{}
		}
	}
	return attached, nil
}

// MergeNodeClientIps merges one node's flat client-IP report, cut to the node's clients.
func (s *InboundService) MergeNodeClientIps(nodeID int, rows []model.InboundClientIps) error {
	return mergeNodeClientIps(context.Background(), nil, nodeID, rows)
}

// MergePolledNodeClientIps preserves the flat union with an online reporter fence.
func (s *InboundService) MergePolledNodeClientIps(ctx context.Context, node *model.Node, rows []model.InboundClientIps) error {
	return mergeNodeClientIps(ctx, node, node.Id, rows)
}

func mergeNodeClientIps(ctx context.Context, reporter *model.Node, nodeID int, rows []model.InboundClientIps) error {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return ErrDatabaseRestoring
	}
	defer end()
	db := database.GetDB().WithContext(ctx)
	emails := make([]string, 0, len(rows))
	for _, row := range rows {
		emails = append(emails, row.ClientEmail)
	}
	slices.Sort(emails)
	bound, err := flatNodeIPBindings(db, nodeID, slices.Compact(emails), false)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	kept := make([]model.InboundClientIps, 0, len(rows))
	for _, row := range rows {
		if len(bound[row.ClientEmail]) == 0 {
			continue
		}
		var entries []model.ClientIpEntry
		if json.Unmarshal([]byte(row.Ips), &entries) != nil {
			continue
		}
		clampClientIpEntries(entries, now)
		row.Ips, _ = model.MarshalClientIpEntries(entries)
		kept = append(kept, row)
	}
	if len(kept) == 0 {
		return nil
	}
	return mergeInboundClientIps(db, reporter, &flatNodeIPScope{nodeID: nodeID, bound: bound, lockReporter: reporter != nil}, kept)
}

type flatNodeIPMembership struct {
	ClientID, InboundID int
	Incarnation         string
}

type flatNodeIPScope struct {
	nodeID       int
	bound        map[string][]flatNodeIPMembership
	lockReporter bool
}

func flatNodeIPBindings(db *gorm.DB, nodeID int, emails []string, lock bool) (map[string][]flatNodeIPMembership, error) {
	bindings := make(map[string][]flatNodeIPMembership)
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct {
			Email      string
			Membership flatNodeIPMembership `gorm:"embedded"`
		}
		q := db.Table("client_inbounds AS ci").
			Select("c.email, ci.client_id, ci.inbound_id, ci.incarnation").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("i.node_id = ? AND c.email IN ? AND ci.incarnation <> ''", nodeID, batch)
		if lock && db.Name() == database.DialectPostgres {
			q = q.Clauses(clause.Locking{
				Strength: "KEY SHARE",
				Table:    clause.Table{Name: "c, ci", Raw: true},
				Options:  "SKIP LOCKED",
			})
		}
		if err := q.Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			bindings[row.Email] = append(bindings[row.Email], row.Membership)
		}
	}
	return bindings, nil
}

func (s *flatNodeIPScope) qualify(tx *gorm.DB, emails []string, previous map[string]*model.InboundClientIps) (map[string]bool, error) {
	if tx.Name() == database.DialectPostgres {
		// Keep the flat-row order used by deletes and renames. After any wait,
		// take a fresh membership snapshot before any CAS.
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			if _, err := lockFlatClientIPRows(tx, batch); err != nil {
				return nil, err
			}
		}
	}
	var existing, missing []string
	for _, email := range emails {
		if previous[email] != nil {
			existing = append(existing, email)
		} else {
			missing = append(missing, email)
		}
	}
	current, err := flatNodeIPBindings(tx, s.nodeID, existing, false)
	if err != nil {
		return nil, err
	}
	lockMissing := len(missing) > 0
	if lockMissing && s.lockReporter && tx.Name() == database.DialectPostgres {
		// Try locking the node first so missing-row locks never invert with merges (#7534).
		var lockedNodeID int
		if err := tx.Model(&model.Node{}).Select("id").Where("id = ?", s.nodeID).
			Clauses(clause.Locking{Strength: "SHARE", Options: "SKIP LOCKED"}).
			Scan(&lockedNodeID).Error; err != nil {
			return nil, err
		}
		lockMissing = lockedNodeID == s.nodeID
	}
	if lockMissing {
		// An absent IP row cannot block a concurrent delete. Protect only insert
		// candidates with parent and link locks, skipping in-flight mutations.
		inserts, err := flatNodeIPBindings(tx, s.nodeID, missing, true)
		if err != nil {
			return nil, err
		}
		for email, links := range inserts {
			current[email] = links
		}
	}
	eligible := make(map[string]bool, len(current))
	for email, links := range current {
		for _, link := range links {
			if slices.Contains(s.bound[email], link) {
				eligible[email] = true
				break
			}
		}
	}
	return eligible, nil
}

// clampClientIpEntries caps reported timestamps at now: a future-dated entry would never
// age out of the retention window and would keep counting toward the IP limit.
func clampClientIpEntries(entries []model.ClientIpEntry, now int64) {
	for i := range entries {
		entries[i].Timestamp = min(entries[i].Timestamp, now)
	}
}
