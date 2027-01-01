package service

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

func (s *ClientService) GetRecordByEmail(tx *gorm.DB, email string) (*model.ClientRecord, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	row := &model.ClientRecord{}
	err := tx.Where("email = ?", email).First(row).Error
	if err != nil {
		return nil, err
	}
	return row, nil
}

// EffectiveFlow returns the flow_override of the first inbound that has one. The clients.flow column is
// unreliable: an inbound without flow that syncs last overwrites it with "" (#4792).
func (s *ClientService) EffectiveFlow(tx *gorm.DB, recordId int) (string, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	var flows []string
	err := tx.Model(&model.ClientInbound{}).
		Where("client_id = ? AND flow_override <> ?", recordId, "").
		Order("inbound_id ASC").
		Limit(1).
		Pluck("flow_override", &flows).Error
	if err != nil {
		return "", err
	}
	if len(flows) == 0 {
		return "", nil
	}
	return flows[0], nil
}

// EffectiveFlowsByEmails is EffectiveFlow for many clients in one query. Emails absent from the result
// carry no flow anywhere.
func (s *ClientService) EffectiveFlowsByEmails(tx *gorm.DB, emails []string) (map[string]string, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	out := make(map[string]string, len(emails))
	if len(emails) == 0 {
		return out, nil
	}
	type row struct {
		Email string
		Flow  string `gorm:"column:flow_override"`
	}
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []row
		err := tx.Table("client_inbounds").
			Select("clients.email AS email, client_inbounds.flow_override AS flow_override").
			Joins("JOIN clients ON clients.id = client_inbounds.client_id").
			Where("clients.email IN ? AND client_inbounds.flow_override <> ?", batch, "").
			Order("client_inbounds.inbound_id ASC").
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if _, seen := out[r.Email]; !seen { // ordered by inbound_id ASC → first = lowest
				out[r.Email] = r.Flow
			}
		}
	}
	return out, nil
}

func (s *ClientService) GetInboundIdsForEmail(tx *gorm.DB, email string) ([]int, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	var ids []int
	err := tx.Table("client_inbounds").
		Select("client_inbounds.inbound_id").
		Joins("JOIN clients ON clients.id = client_inbounds.client_id").
		Where("clients.email = ?", email).
		Scan(&ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// sub_id carries a plain index, not a unique one: one subscription can cover
// several clients, so callers acting on a subId must handle all of them.
func (s *ClientService) GetRecordsBySubID(subId string) ([]*model.ClientRecord, error) {
	if subId == "" {
		return nil, errors.New("sub_id must not be empty")
	}
	var rows []*model.ClientRecord
	err := database.GetDB().Where("sub_id = ?", subId).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (s *ClientService) GetRecordsByTgID(tgId int64) ([]*model.ClientRecord, error) {
	if tgId <= 0 {
		return nil, errors.New("tg_id must be a positive integer")
	}
	var rows []*model.ClientRecord
	err := database.GetDB().Where("tg_id = ?", tgId).Find(&rows).Error
	return rows, err
}

func (s *ClientService) GetByID(id int) (*model.ClientRecord, error) {
	row := &model.ClientRecord{}
	if err := database.GetDB().Where("id = ?", id).First(row).Error; err != nil {
		return nil, err
	}
	return row, nil
}

func (s *ClientService) GetInboundIdsForRecord(id int) ([]int, error) {
	var ids []int
	err := database.GetDB().Table("client_inbounds").
		Where("client_id = ?", id).
		Order("inbound_id ASC").
		Pluck("inbound_id", &ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

func (s *ClientService) loadTunnelClientsByInbound(inboundSvc *InboundService, inboundIDs []int) (map[int]map[string]model.Client, error) {
	out := make(map[int]map[string]model.Client)
	if len(inboundIDs) == 0 {
		return out, nil
	}
	metas, metaErrs := inboundSvc.GetInboundMetaBatch(inboundIDs)
	var tunnelIDs []int
	for _, ibId := range inboundIDs {
		if mErr := metaErrs[ibId]; mErr != nil {
			if errors.Is(mErr, gorm.ErrRecordNotFound) {
				continue
			}
			return nil, mErr
		}
		if m := metas[ibId]; m != nil && (m.Protocol == model.WireGuard || m.Protocol == model.AmneziaWG) {
			tunnelIDs = append(tunnelIDs, ibId)
		}
	}
	if len(tunnelIDs) == 0 {
		return out, nil
	}
	tunnels, err := inboundSvc.GetInboundsByIDs(tunnelIDs)
	if err != nil {
		return nil, err
	}
	for _, ibId := range tunnelIDs {
		inbound := tunnels[ibId]
		if inbound == nil {
			continue
		}
		clients, err := inboundSvc.GetClients(inbound)
		if err != nil {
			return nil, err
		}
		byEmail := make(map[string]model.Client, len(clients))
		for i := range clients {
			if clients[i].Email == "" {
				continue
			}
			key := strings.ToLower(clients[i].Email)
			if _, exists := byEmail[key]; !exists {
				byEmail[key] = clients[i]
			}
		}
		out[ibId] = byEmail
	}
	return out, nil
}

// TunnelAllowedIPsByInbound returns each WireGuard/AmneziaWG inbound's real
// AllowedIPs for email without reading settings blobs of non-tunnel inbounds.
func (s *ClientService) TunnelAllowedIPsByInbound(inboundSvc *InboundService, email string, inboundIds []int) (map[int]string, error) {
	result := make(map[int]string)
	if len(inboundIds) == 0 || email == "" {
		return result, nil
	}
	byInbound, err := s.loadTunnelClientsByInbound(inboundSvc, inboundIds)
	if err != nil {
		return nil, err
	}
	emailKey := strings.ToLower(email)
	for _, ibId := range inboundIds {
		if byEmail, ok := byInbound[ibId]; ok {
			if client, exists := byEmail[emailKey]; exists {
				result[ibId] = strings.Join(client.AllowedIPs, ",")
			}
		}
	}
	return result, nil
}

// TunnelPeer is what one WireGuard, AmneziaWG or TUIC inbound has for a client. The record mirrors only
// the tunnel saved last.
type TunnelPeer struct {
	PrivateKey   string                `json:"privateKey,omitempty"`
	PublicKey    string                `json:"publicKey,omitempty"`
	PreSharedKey string                `json:"preSharedKey,omitempty"`
	KeepAlive    *model.KeepAliveValue `json:"keepAlive,omitempty"`
	Password     string                `json:"password,omitempty"`
}

// ClientDetailPayload matches the JSON shape returned by /clients/get endpoints.
type ClientDetailPayload struct {
	Client           *model.ClientRecord        `json:"client"`
	InboundIds       []int                      `json:"inboundIds"`
	ExternalLinks    []model.ClientExternalLink `json:"externalLinks"`
	UsedTraffic      int64                      `json:"usedTraffic"`
	TunnelAllowedIPs map[int]string             `json:"tunnelAllowedIPs"`
	TunnelPeers      map[int]TunnelPeer         `json:"tunnelPeers,omitempty"`
	// TunnelEndpoints is set for a client read on its own; see TunnelEndpointProvider.
	TunnelEndpoints map[int][]TunnelEndpoint `json:"tunnelEndpoints,omitempty"`
}

// BuildClientPayloads builds detail payloads for one or more ClientRecords
// using O(1) batched queries instead of per-client N+1 lookups.
func (s *ClientService) BuildClientPayloads(inboundSvc *InboundService, records []*model.ClientRecord) ([]ClientDetailPayload, error) {
	if len(records) == 0 {
		return []ClientDetailPayload{}, nil
	}
	db := database.GetDB()
	clientIDs := make([]int, 0, len(records))
	emails := make([]string, 0, len(records))
	seenEmail := make(map[string]struct{}, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		clientIDs = append(clientIDs, r.Id)
		if r.Email != "" {
			if _, ok := seenEmail[r.Email]; !ok {
				seenEmail[r.Email] = struct{}{}
				emails = append(emails, r.Email)
			}
		}
	}

	inboundIdsByClient := make(map[int][]int, len(clientIDs))
	flowByClient := make(map[int]string, len(clientIDs))
	tuicPeersByClient := make(map[int]map[int]TunnelPeer)
	allInboundSet := make(map[int]struct{})
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var links []struct {
			ClientId     int
			InboundId    int
			FlowOverride string
			Password     string
			Protocol     model.Protocol
		}
		if err := db.Table("client_inbounds ci").
			Joins("LEFT JOIN inbounds i ON i.id = ci.inbound_id").
			Select("ci.client_id, ci.inbound_id, ci.flow_override, ci.password, i.protocol").
			Where("ci.client_id IN ?", batch).
			Order("ci.inbound_id ASC").
			Scan(&links).Error; err != nil {
			return nil, err
		}
		for _, l := range links {
			if l.Protocol == model.TUIC && l.Password != "" {
				if tuicPeersByClient[l.ClientId] == nil {
					tuicPeersByClient[l.ClientId] = make(map[int]TunnelPeer)
				}
				tuicPeersByClient[l.ClientId][l.InboundId] = TunnelPeer{Password: l.Password}
			}
			inboundIdsByClient[l.ClientId] = append(inboundIdsByClient[l.ClientId], l.InboundId)
			allInboundSet[l.InboundId] = struct{}{}
			if l.FlowOverride != "" && flowByClient[l.ClientId] == "" {
				flowByClient[l.ClientId] = l.FlowOverride
			}
		}
	}

	extLinksByClient := make(map[int][]model.ClientExternalLink, len(clientIDs))
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var rows []model.ClientExternalLink
		if err := db.Where("client_id IN ?", batch).
			Order("sort_index ASC, id ASC").
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			extLinksByClient[row.ClientId] = append(extLinksByClient[row.ClientId], row)
		}
	}

	trafficByEmail := make(map[string]*xray.ClientTraffic, len(emails))
	if len(emails) > 0 {
		var stats []xray.ClientTraffic
		trafficOK := true
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var batchStats []xray.ClientTraffic
			if err := db.Where("email IN ?", batch).Find(&batchStats).Error; err != nil {
				trafficOK = false
				break
			}
			stats = append(stats, batchStats...)
		}
		if trafficOK {
			overlayGlobalTrafficValues(db, stats)
			for i := range stats {
				trafficByEmail[stats[i].Email] = &stats[i]
			}
		}
	}

	var tunnelClients map[int]map[string]model.Client
	if len(allInboundSet) > 0 {
		allInboundIDs := make([]int, 0, len(allInboundSet))
		for id := range allInboundSet {
			allInboundIDs = append(allInboundIDs, id)
		}
		var err error
		tunnelClients, err = s.loadTunnelClientsByInbound(inboundSvc, allInboundIDs)
		if err != nil {
			return nil, err
		}
	}

	out := make([]ClientDetailPayload, 0, len(records))
	for _, r := range records {
		if r == nil {
			continue
		}
		recCopy := *r
		recCopy.Flow = flowByClient[r.Id]

		ibIds := inboundIdsByClient[r.Id]
		if ibIds == nil {
			ibIds = []int{}
		}
		extLinks := extLinksByClient[r.Id]
		if extLinks == nil {
			extLinks = []model.ClientExternalLink{}
		}
		var usedTraffic int64
		if t := trafficByEmail[r.Email]; t != nil {
			usedTraffic = t.Up + t.Down
		}
		tunnelAllowedIPs := make(map[int]string)
		peers := tuicPeersByClient[r.Id]
		if len(tunnelClients) > 0 && r.Email != "" {
			emailKey := strings.ToLower(r.Email)
			for _, ibId := range ibIds {
				client, exists := tunnelClients[ibId][emailKey]
				if !exists {
					continue
				}
				tunnelAllowedIPs[ibId] = strings.Join(client.AllowedIPs, ",")
				if peers == nil {
					peers = make(map[int]TunnelPeer)
				}
				peers[ibId] = TunnelPeer{
					PrivateKey: client.PrivateKey, PublicKey: client.PublicKey,
					PreSharedKey: client.PreSharedKey, KeepAlive: client.KeepAlive,
				}
			}
		}
		out = append(out, ClientDetailPayload{
			Client:           &recCopy,
			InboundIds:       ibIds,
			ExternalLinks:    extLinks,
			UsedTraffic:      usedTraffic,
			TunnelAllowedIPs: tunnelAllowedIPs,
			TunnelPeers:      peers,
		})
	}
	return out, nil
}

func clientInboundAggregationSQL(dialect string) string {
	if dialect == database.DialectPostgres {
		return `SELECT ci.client_id, string_agg(ci.inbound_id::text, ',' ORDER BY ci.ctid) AS inbound_ids FROM client_inbounds ci GROUP BY ci.client_id`
	}
	return `SELECT client_id, GROUP_CONCAT(inbound_id) AS inbound_ids FROM (SELECT client_id, inbound_id FROM client_inbounds ORDER BY rowid ASC LIMIT -1) GROUP BY client_id`
}

func loadAllClientInboundAggregated(db *gorm.DB, into map[int][]int) error {
	rows, err := db.Raw(clientInboundAggregationSQL(db.Name())).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var clientID int
		var csv sql.NullString
		if err := rows.Scan(&clientID, &csv); err != nil {
			return err
		}
		if !csv.Valid || csv.String == "" {
			continue
		}
		ids := make([]int, 0, strings.Count(csv.String, ",")+1)
		s := csv.String
		for {
			part, rest, found := strings.Cut(s, ",")
			if id, convErr := strconv.Atoi(part); convErr == nil {
				ids = append(ids, id)
			}
			if !found {
				break
			}
			s = rest
		}
		into[clientID] = ids
	}
	return rows.Err()
}

func (s *ClientService) List() ([]ClientWithAttachments, error) {
	db := database.GetDB()
	var rows []model.ClientRecord
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []ClientWithAttachments{}, nil
	}

	attachments := make(map[int][]int, len(rows))
	if err := loadAllClientInboundAggregated(db, attachments); err != nil {
		return nil, err
	}

	var stats []xray.ClientTraffic
	if err := db.Find(&stats).Error; err != nil {
		return nil, err
	}
	overlayGlobalTrafficValues(db, stats)
	trafficByEmail := make(map[string]*xray.ClientTraffic, len(stats))
	for i := range stats {
		trafficByEmail[stats[i].Email] = &stats[i]
	}

	out := make([]ClientWithAttachments, 0, len(rows))
	for i := range rows {
		out = append(out, ClientWithAttachments{
			ClientRecord: rows[i],
			InboundIds:   attachments[rows[i].Id],
			Traffic:      trafficByEmail[rows[i].Email],
		})
	}
	return out, nil
}

const settingsProbeBytes = 64

// SettingsEmailProbe bounds the LIKE pattern without splitting a UTF-8 rune.
func SettingsEmailProbe(email string) string {
	if len(email) <= settingsProbeBytes {
		return email
	}
	cut := settingsProbeBytes
	for cut > 0 && !utf8.RuneStart(email[cut]) {
		cut--
	}
	return email[:cut]
}

// findInboundIdsByClientEmail finds every inbound whose settings hold the email. It parses in Go to work on
// both databases, which is fine for a rare fallback.
func (s *ClientService) findInboundIdsByClientEmail(db *gorm.DB, email string) ([]int, error) {
	// A literal, bounded probe: the email comes from a request, and LIKE costs the settings
	// length times the pattern length; the exact match below decides.
	probe := SettingsEmailProbe(email)
	var inbounds []model.Inbound
	if err := db.
		Select("id, settings").
		Where("settings LIKE ? ESCAPE '\\'", "%"+EscapeLikeLiteral(probe)+"%").
		Find(&inbounds).Error; err != nil {
		return nil, err
	}
	out := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		var settings map[string]any
		if err := json.Unmarshal([]byte(ib.Settings), &settings); err != nil {
			continue
		}
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		for _, c := range clients {
			cm, ok := c.(map[string]any)
			if !ok {
				continue
			}
			if cEmail, _ := cm["email"].(string); cEmail == email {
				out = append(out, ib.Id)
				break
			}
		}
	}
	return out, nil
}

// clientRecordsByEmail loads client rows keyed by email. Callers pass a deduplicated list; unknown emails
// are missing from the map.
func clientRecordsByEmail(tx *gorm.DB, emails []string) (map[string]*model.ClientRecord, error) {
	if tx == nil {
		tx = database.GetDB()
	}
	var records []model.ClientRecord
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var rows []model.ClientRecord
		// Scoped transactions can reuse their Statement; clone each chunk so
		// WHERE clauses from earlier chunks cannot accumulate.
		if err := tx.Session(&gorm.Session{}).Where("email IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		records = append(records, rows...)
	}
	byEmail := make(map[string]*model.ClientRecord, len(records))
	for i := range records {
		byEmail[records[i].Email] = &records[i]
	}
	return byEmail, nil
}

// clientRecordsByFoldedEmail finds the clients an identity check compares with: case is ignored,
// non-ASCII included, and the result is keyed by the lower-cased email.
func clientRecordsByFoldedEmail(db *gorm.DB, emails ...string) (map[string]*model.ClientRecord, error) {
	byEmail := make(map[string]*model.ClientRecord, len(emails))
	for _, batch := range chunkStrings(EmailSpellings(emails), sqlInChunk) {
		var rows []*model.ClientRecord
		if err := db.Session(&gorm.Session{}).Where("LOWER(email) IN ? OR email IN ?", batch, batch).
			Order("id").Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if key := strings.ToLower(row.Email); byEmail[key] == nil {
				byEmail[key] = row
			}
		}
	}
	return byEmail, nil
}
