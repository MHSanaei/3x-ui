package service

import (
	"errors"
	"strings"
	"unicode"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// enrichClientStats refreshes identities from clients while preserving sibling-owned traffic.
// The clients table, not the embedded settings JSON, matches the running Xray config (#6436).
func (s *InboundService) enrichClientStats(db *gorm.DB, inbounds []*model.Inbound) {
	if err := s.enrichClientStatsComplete(db, inbounds); err != nil {
		logger.Warning("backfillClientStats:", err)
	}
}

func (s *InboundService) enrichClientStatsComplete(db *gorm.DB, inbounds []*model.Inbound) error {
	if len(inbounds) == 0 {
		return nil
	}
	clientsByInbound, err := s.loadBackfilledClientStats(db, inbounds)
	for _, inbound := range inbounds {
		clients := clientsByInbound[inbound.Id]
		if len(clients) == 0 || len(inbound.ClientStats) == 0 {
			continue
		}
		cMap := make(map[string]clientStatsIdentity, len(clients))
		for _, c := range clients {
			cMap[strings.ToLower(c.Email)] = c
		}
		for j := range inbound.ClientStats {
			email := strings.ToLower(inbound.ClientStats[j].Email)
			if c, ok := cMap[email]; ok {
				inbound.ClientStats[j].UUID = c.UUID
				inbound.ClientStats[j].SubId = c.SubID
			}
		}
	}
	return err
}

// backfillClientStats loads identities once, then appends missing sibling-owned traffic.
func (s *InboundService) backfillClientStats(db *gorm.DB, inbounds []*model.Inbound) map[int][]clientStatsIdentity {
	identities, err := s.loadBackfilledClientStats(db, inbounds)
	if err != nil {
		logger.Warning("backfillClientStats:", err)
	}
	return identities
}

func (s *InboundService) loadBackfilledClientStats(db *gorm.DB, inbounds []*model.Inbound, columns ...string) (map[int][]clientStatsIdentity, error) {
	ids := make([]int, 0, len(inbounds))
	for _, inbound := range inbounds {
		ids = append(ids, inbound.Id)
	}
	clientsByInbound, err := s.clientService.listStatsIdentitiesForInbounds(db, ids, len(columns) != 0)
	if err != nil {
		return nil, err
	}
	seenByInbound := make([]map[string]struct{}, len(inbounds))
	missing := make(map[string]struct{})
	for i, inbound := range inbounds {
		clients := clientsByInbound[inbound.Id]
		seen := make(map[string]struct{}, len(inbound.ClientStats))
		for _, st := range inbound.ClientStats {
			if st.Email != "" {
				seen[strings.ToLower(st.Email)] = struct{}{}
			}
		}
		seenByInbound[i] = seen
		for _, c := range clients {
			if c.Email == "" {
				continue
			}
			if _, ok := seen[strings.ToLower(c.Email)]; !ok {
				missing[c.Email] = struct{}{}
			}
		}
	}
	if len(missing) > 0 {
		emails := make([]string, 0, len(missing))
		for e := range missing {
			emails = append(emails, e)
		}
		var extra []xray.ClientTraffic
		var loadErr error
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var page []xray.ClientTraffic
			if err := db.Model(xray.ClientTraffic{}).Select(columns).Where("email IN ?", batch).Find(&page).Error; err != nil {
				loadErr = err
				break
			}
			extra = append(extra, page...)
		}
		if loadErr != nil {
			return clientsByInbound, loadErr
		} else {
			byEmail := make(map[string]xray.ClientTraffic, len(extra))
			for _, st := range extra {
				byEmail[strings.ToLower(st.Email)] = st
			}
			for i, inbound := range inbounds {
				for _, c := range clientsByInbound[inbound.Id] {
					if c.Email == "" {
						continue
					}
					key := strings.ToLower(c.Email)
					if _, ok := seenByInbound[i][key]; ok {
						continue
					}
					if st, ok := byEmail[key]; ok {
						inbound.ClientStats = append(inbound.ClientStats, st)
						seenByInbound[i][key] = struct{}{}
					}
				}
			}
		}
	}
	return clientsByInbound, nil
}

// EmailSpellings returns the arguments a "LOWER(col) IN ? OR col IN ?" match
// needs: SQLite's LOWER() folds ASCII only, so non-ASCII capitals get every case.
func EmailSpellings(emails []string) []string {
	seen := make(map[string]struct{}, len(emails))
	out := make([]string, 0, len(emails))
	for _, e := range emails {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		variants := []string{strings.ToLower(e)}
		if strings.ContainsFunc(e, func(r rune) bool { return r > unicode.MaxASCII }) {
			variants = caseVariants(e)
		}
		for _, v := range variants {
			if _, dup := seen[v]; !dup {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	return out
}

// emailUsedByOtherInbounds reports whether email lives in any inbound other than
// exceptInboundId. Inside a transaction pass tx: a pool query there starves the pool.
func (s *InboundService) emailUsedByOtherInbounds(db *gorm.DB, email string, exceptInboundId int) (bool, error) {
	other, err := otherInboundOf(db, email, exceptInboundId)
	return other != 0, err
}

// otherInboundOf is the first other inbound that holds the email, or 0 when none does.
func otherInboundOf(db *gorm.DB, email string, exceptInboundId int) (int, error) {
	spellings := EmailSpellings([]string{email})
	if len(spellings) == 0 {
		return 0, nil
	}
	var ids []int
	err := db.Table("client_inbounds").
		Joins("JOIN clients ON clients.id = client_inbounds.client_id").
		Where("client_inbounds.inbound_id != ? AND (LOWER(clients.email) IN ? OR clients.email IN ?)",
			exceptInboundId, spellings, spellings).
		Order("client_inbounds.inbound_id").Limit(1).Pluck("client_inbounds.inbound_id", &ids).Error
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	return ids[0], nil
}

// emailsUsedByOtherInbounds is emailUsedByOtherInbounds for a batch; the result
// is keyed by the lower-cased email.
func (s *InboundService) emailsUsedByOtherInbounds(db *gorm.DB, emails []string, exceptInboundId int) (map[string]bool, error) {
	shared := make(map[string]bool, len(emails))
	for _, batch := range chunkStrings(EmailSpellings(emails), sqlInChunk) {
		var rows []struct{ Email string }
		err := db.Table("client_inbounds").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Select("DISTINCT clients.email AS email").
			Where("client_inbounds.inbound_id != ? AND (LOWER(clients.email) IN ? OR clients.email IN ?)", exceptInboundId, batch, batch).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			shared[strings.ToLower(r.Email)] = true
		}
	}
	return shared, nil
}

// getClientInboundIDByTrafficID resolves the inbound id for a traffic row without loading
// its settings; a stale inbound_id falls back to the first client_inbounds link.
func (s *InboundService) getClientInboundIDByTrafficID(trafficId int) (traffic *xray.ClientTraffic, inboundID int, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err = db.Model(xray.ClientTraffic{}).Where("id = ?", trafficId).Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with trafficId %d: %v", trafficId, err)
		return nil, 0, err
	}
	if len(traffics) == 0 {
		return nil, 0, nil
	}
	traffic = traffics[0]

	var ref model.Inbound
	err = db.Model(model.Inbound{}).Select("id").First(&ref, traffic.InboundId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// client_traffics.inbound_id goes stale when an inbound is deleted and
		// recreated; fall back to the authoritative client_inbounds link by email.
		ids, idErr := s.clientService.GetInboundIdsForEmail(db, traffic.Email)
		if idErr != nil {
			return traffic, 0, idErr
		}
		if len(ids) > 0 {
			var fallback model.Inbound
			if fbErr := db.Model(model.Inbound{}).Select("id").First(&fallback, ids[0]).Error; fbErr != nil {
				return traffic, 0, fbErr
			}
			return traffic, fallback.Id, nil
		}
		return traffic, 0, err
	}
	if err != nil {
		return traffic, 0, err
	}
	return traffic, ref.Id, nil
}

func (s *InboundService) GetClientInboundByEmail(email string) (traffic *xray.ClientTraffic, inbound *model.Inbound, err error) {
	db := database.GetDB()
	var traffics []*xray.ClientTraffic
	err = db.Model(xray.ClientTraffic{}).Where("email = ?", email).Find(&traffics).Error
	if err != nil {
		logger.Warningf("Error retrieving ClientTraffic with email %s: %v", email, err)
		return nil, nil, err
	}
	if len(traffics) == 0 {
		return nil, nil, nil
	}
	traffic = traffics[0]

	inbound, err = s.GetInbound(traffic.InboundId)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// client_traffics.inbound_id is a legacy single-inbound pointer that goes
		// stale when an inbound is deleted and recreated: the email-keyed traffic
		// row survives but still references the missing inbound. Fall back to the
		// authoritative client_inbounds link so email lookups (reset, info, …) work.
		ids, idErr := s.clientService.GetInboundIdsForEmail(db, email)
		if idErr != nil {
			return traffic, nil, idErr
		}
		if len(ids) > 0 {
			inbound, err = s.GetInbound(ids[0])
		}
	}
	if err == nil && inbound != nil && !s.inboundHasClientEmail(inbound, email) {
		// The pointed-at inbound still exists but no longer carries the client —
		// the client was moved to another inbound (#6059). Resolve through the
		// client_inbounds link to the inbound that actually hosts it now.
		ids, idErr := s.clientService.GetInboundIdsForEmail(db, email)
		if idErr == nil {
			for _, id := range ids {
				if id == inbound.Id {
					continue
				}
				if other, oErr := s.GetInbound(id); oErr == nil && s.inboundHasClientEmail(other, email) {
					inbound = other
					break
				}
			}
		}
	}
	return traffic, inbound, err
}

// InboundRemarksByEmail names an inbound of each client: the one its usage is counted on if it is still
// attached there, else the first it is attached to.
func (s *InboundService) InboundRemarksByEmail(emails []string) (map[string]string, error) {
	remarks := make(map[string]string, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []struct{ Email, Remark string }
		if err := database.GetDB().Table("clients").
			Select("clients.email, inbounds.remark").
			Joins("JOIN client_inbounds ON client_inbounds.client_id = clients.id").
			Joins("JOIN inbounds ON inbounds.id = client_inbounds.inbound_id").
			Joins("LEFT JOIN client_traffics ON client_traffics.email = clients.email AND client_traffics.inbound_id = inbounds.id").
			Where("clients.email IN ?", batch).
			Order("CASE WHEN client_traffics.id IS NULL THEN 1 ELSE 0 END, inbounds.id").
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if _, named := remarks[row.Email]; !named {
				remarks[row.Email] = row.Remark
			}
		}
	}
	return remarks, nil
}

func (s *InboundService) inboundHasClientEmail(inbound *model.Inbound, email string) bool {
	clients, err := s.GetClients(inbound)
	if err != nil {
		return false
	}
	for _, client := range clients {
		if client.Email == email {
			return true
		}
	}
	return false
}

func (s *InboundService) GetClientByEmail(clientEmail string) (*xray.ClientTraffic, *model.Client, error) {
	traffic, inbound, err := s.GetClientInboundByEmail(clientEmail)
	if err != nil {
		return nil, nil, err
	}
	if inbound == nil {
		return nil, nil, common.NewError("Inbound Not Found For Email:", clientEmail)
	}

	clients, err := s.GetClients(inbound)
	if err != nil {
		return nil, nil, err
	}

	for _, client := range clients {
		if client.Email == clientEmail {
			return traffic, &client, nil
		}
	}

	return nil, nil, common.NewError("Client Not Found In Inbound For Email:", clientEmail)
}

// EmailsByInbound returns the list of client emails currently configured on
// an inbound's settings.clients[]. Used by the "delete all clients" flow on
// the inbounds page, which then feeds the list into ClientService.BulkDelete.
func (s *InboundService) EmailsByInbound(inboundId int) ([]string, error) {
	inbound, err := s.GetInbound(inboundId)
	if err != nil {
		return nil, err
	}
	clients, err := s.GetClients(inbound)
	if err != nil {
		return nil, err
	}
	emails := make([]string, 0, len(clients))
	for _, c := range clients {
		if e := strings.TrimSpace(c.Email); e != "" {
			emails = append(emails, e)
		}
	}
	return emails, nil
}
