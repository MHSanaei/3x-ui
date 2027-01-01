package service

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

// ClientPortableTraffic is the client_traffics snapshot carried in export/import.
// model.Client only has the limit (totalGB); usage counters live in this table.
type ClientPortableTraffic struct {
	Up           int64 `json:"up"`
	Down         int64 `json:"down"`
	ResetCount   int   `json:"resetCount"`
	LastOnline   int64 `json:"lastOnline,omitempty"`
	LastSubFetch int64 `json:"lastSubFetch,omitempty"`
}

// PortableInboundValues is what one inbound has for a client where that is not what the client itself says.
type PortableInboundValues struct {
	Flow     *string       `json:"flow,omitempty"`
	Password string        `json:"password,omitempty"`
	Peer     *PortablePeer `json:"peer,omitempty"`
}

// PortablePeer is the whole peer a WireGuard or AmneziaWG inbound has for a client.
type PortablePeer struct {
	PrivateKey       string                  `json:"privateKey,omitempty"`
	PublicKey        string                  `json:"publicKey,omitempty"`
	PreSharedKey     string                  `json:"preSharedKey,omitempty"`
	AllowedIPs       []string                `json:"allowedIPs,omitempty"`
	KeepAlive        *model.KeepAliveValue   `json:"keepAlive,omitempty"`
	ForwardedPorts   string                  `json:"forwardedPorts,omitempty"`
	WireguardDevices []model.WireguardDevice `json:"wireguardDevices,omitempty"`
	WgDeviceLimit    int                     `json:"wgDeviceLimit,omitempty"`
}

func portablePeerOf(c *model.Client) PortablePeer {
	return PortablePeer{
		PrivateKey: c.PrivateKey, PublicKey: c.PublicKey, PreSharedKey: c.PreSharedKey, AllowedIPs: c.AllowedIPs,
		KeepAlive: c.KeepAlive, ForwardedPorts: c.ForwardedPortsSpec(),
		WireguardDevices: c.WireguardDevices, WgDeviceLimit: c.WgDeviceLimit,
	}
}

// portableInboundValues compares what an inbound has for a client with the client as it is exported.
func portableInboundValues(client *model.Client, link model.ClientInbound, peer *model.Client) (values PortableInboundValues, differs bool) {
	if link.FlowOverride != client.Flow {
		values.Flow, differs = &link.FlowOverride, true
	}
	if link.Password != "" && link.Password != client.Password {
		values.Password, differs = link.Password, true
	}
	if peer != nil {
		if own := portablePeerOf(peer); !reflect.DeepEqual(own, portablePeerOf(client)) {
			values.Peer, differs = &own, true
		}
	}
	return values, differs
}

func (v PortableInboundValues) restore(client *model.Client) {
	if v.Flow != nil {
		client.Flow = *v.Flow
	}
	client.Password = cmp.Or(v.Password, client.Password)
	if peer := v.Peer; peer != nil {
		client.PrivateKey, client.PublicKey, client.PreSharedKey = peer.PrivateKey, peer.PublicKey, peer.PreSharedKey
		client.AllowedIPs, client.KeepAlive = peer.AllowedIPs, peer.KeepAlive
		client.ForwardedPorts = nil
		if peer.ForwardedPorts != "" {
			client.ForwardedPorts = model.ForwardedPortsPtr(peer.ForwardedPorts)
		}
		client.WireguardDevices, client.WgDeviceLimit = peer.WireguardDevices, peer.WgDeviceLimit
	}
}

// ExportAll returns every client in the format ImportClients reads. Unattached clients keep
// empty inboundIds, and traffic preserves usage (#5858).
func (s *ClientService) ExportAll() ([]ClientCreatePayload, error) {
	db := database.GetDB()
	var rows []model.ClientRecord
	if err := db.Order("id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]ClientCreatePayload, 0, len(rows))
	if len(rows) == 0 {
		return out, nil
	}

	ids := make([]int, 0, len(rows))
	emails := make([]string, 0, len(rows))
	for i := range rows {
		ids = append(ids, rows[i].Id)
		if rows[i].Email != "" {
			emails = append(emails, rows[i].Email)
		}
	}

	attachments := make(map[int][]int, len(rows))
	linksByClient := make(map[int][]model.ClientInbound, len(rows))
	attachedTo := make(map[int]bool)
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var links []model.ClientInbound
		if err := db.Where("client_id IN ?", batch).Order("inbound_id ASC").Find(&links).Error; err != nil {
			return nil, err
		}
		for _, l := range links {
			attachments[l.ClientId] = append(attachments[l.ClientId], l.InboundId)
			linksByClient[l.ClientId] = append(linksByClient[l.ClientId], l)
			attachedTo[l.InboundId] = true
		}
	}
	peers, err := s.loadTunnelClientsByInbound(&InboundService{}, slices.Sorted(maps.Keys(attachedTo)))
	if err != nil {
		return nil, err
	}

	trafficByEmail := make(map[string]*ClientPortableTraffic, len(emails))
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		var traffics []xray.ClientTraffic
		if err := db.Where("email IN ?", batch).Find(&traffics).Error; err != nil {
			return nil, err
		}
		for i := range traffics {
			t := traffics[i]
			trafficByEmail[t.Email] = &ClientPortableTraffic{
				Up:           t.Up,
				Down:         t.Down,
				ResetCount:   t.ResetCount,
				LastOnline:   t.LastOnline,
				LastSubFetch: t.LastSubFetch,
			}
		}
	}

	links := make(map[int][]ExternalLinkInput)
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var found []model.ClientExternalLink
		if err := db.Where("client_id IN ?", batch).Order("sort_index ASC, id ASC").Find(&found).Error; err != nil {
			return nil, err
		}
		for _, l := range found {
			links[l.ClientId] = append(links[l.ClientId], ExternalLinkInput{
				Kind: l.Kind, Value: l.Value, Remark: l.Remark,
				Enable: l.Enable, ExpiryTime: l.ExpiryTime, NamePrefix: l.NamePrefix,
			})
		}
	}

	flows, err := s.EffectiveFlowsByEmails(db, emails)
	if err != nil {
		return nil, err
	}

	for i := range rows {
		client := rows[i].ToClient()
		// The per-inbound flow_override is the reliable flow for multi-inbound
		// clients; the canonical column can be left stale by SyncInbound (#4792).
		if flow := flows[rows[i].Email]; flow != "" {
			client.Flow = flow
		}
		perInbound := make(map[int]PortableInboundValues)
		for _, link := range linksByClient[rows[i].Id] {
			var peer *model.Client
			if entry, found := peers[link.InboundId][strings.ToLower(client.Email)]; found {
				peer = &entry
			}
			if values, differs := portableInboundValues(client, link, peer); differs {
				perInbound[link.InboundId] = values
			}
		}
		out = append(out, ClientCreatePayload{
			Client:        *client,
			InboundIds:    attachments[rows[i].Id],
			LimitHwid:     rows[i].LimitHwid,
			Traffic:       trafficByEmail[rows[i].Email],
			ExternalLinks: links[rows[i].Id],
			PerInbound:    perInbound,
		})
	}
	return out, nil
}

// portableBatchSize caps how many imported clients one serialized transaction writes.
const portableBatchSize = 400

// ImportClients recreates exported clients. A client that already exists is skipped as it is:
// no field, inbound, device limit or counter of a live client may change (#5858).
func (s *ClientService) ImportClients(inboundSvc *InboundService, items []ClientCreatePayload) (BulkCreateResult, bool, error) {
	result := BulkCreateResult{}
	if len(items) == 0 {
		return result, false, nil
	}
	skip := func(email, reason string) {
		if strings.TrimSpace(email) == "" {
			email = "(missing email)"
		}
		result.Skipped = append(result.Skipped, BulkCreateReport{Email: email, Reason: reason})
	}

	links := make(map[int][]model.ClientExternalLink)
	attached := make([]ClientCreatePayload, 0, len(items))
	attachedSrc := make([]int, 0, len(items))
	unattached := make([]int, 0)
	for i := range items {
		rows, err := normalizeExternalLinks(items[i].ExternalLinks)
		if err != nil {
			skip(items[i].Client.Email, err.Error())
			continue
		}
		if len(rows) > 0 {
			links[i] = rows
		}
		if len(items[i].InboundIds) > 0 {
			attached = append(attached, items[i])
			attachedSrc = append(attachedSrc, i)
		} else {
			unattached = append(unattached, i)
		}
	}
	defer InvalidateSubData()
	inserted := make([]int, 0, len(items))

	needRestart := false
	if len(attached) > 0 {
		importSvc := *s
		importSvc.WriteOrigin = ClientWriteOriginLocalImport
		sub, subInserted, nr, err := importSvc.bulkCreate(inboundSvc, attached)
		if err != nil {
			return result, needRestart, err
		}
		needRestart = nr
		result.Created += sub.Created
		result.Skipped = append(result.Skipped, sub.Skipped...)
		for _, j := range subInserted {
			inserted = append(inserted, attachedSrc[j])
		}
	}

	for batch := range slices.Chunk(unattached, portableBatchSize) {
		created, skipped, err := importUnattachedClients(items, batch)
		if err != nil {
			return result, needRestart, err
		}
		result.Created += len(created)
		result.Skipped = append(result.Skipped, skipped...)
		inserted = append(inserted, created...)
	}

	return result, needRestart, restorePortableState(inboundSvc, items, inserted, links)
}

// importUnattachedClients creates the records of clients that belong to no inbound, and returns
// the item indexes it created next to the ones it refused.
func importUnattachedClients(items []ClientCreatePayload, idxs []int) ([]int, []BulkCreateReport, error) {
	now := time.Now().UnixMilli()
	var skipped []BulkCreateReport
	clients := make([]model.Client, 0, len(idxs))
	src := make([]int, 0, len(idxs))
	emails := make([]string, 0, len(idxs))
	subIDs := make([]string, 0, len(idxs))
	for _, i := range idxs {
		client := items[i].Client
		if err := prepareNewClient(&client); err != nil {
			email := client.Email
			if email == "" {
				email = "(missing email)"
			}
			skipped = append(skipped, BulkCreateReport{Email: email, Reason: err.Error()})
			continue
		}
		if client.CreatedAt == 0 {
			client.CreatedAt = now
		}
		client.UpdatedAt = now
		clients = append(clients, client)
		src = append(src, i)
		emails = append(emails, client.Email)
		subIDs = append(subIDs, client.SubID)
	}

	var created []int
	err := runSerializedTx(func(tx *gorm.DB) error {
		var joined []groupMove
		taken, err := clientRecordsByFoldedEmail(tx, emails...)
		if err != nil {
			return err
		}
		takenEmails := make(map[string]bool, len(taken)+len(clients))
		for email := range taken {
			takenEmails[email] = true
		}
		var usedSubIDs []string
		if err := tx.Model(&model.ClientRecord{}).Where("sub_id IN ?", subIDs).Pluck("sub_id", &usedSubIDs).Error; err != nil {
			return err
		}
		takenSubIDs := make(map[string]bool, len(usedSubIDs)+len(clients))
		for _, subID := range usedSubIDs {
			takenSubIDs[subID] = true
		}

		for j := range clients {
			client := &clients[j]
			key := strings.ToLower(client.Email)
			if takenEmails[key] {
				skipped = append(skipped, BulkCreateReport{Email: client.Email, Reason: "email already in use: " + client.Email})
				continue
			}
			if takenSubIDs[client.SubID] {
				skipped = append(skipped, BulkCreateReport{Email: client.Email, Reason: "subId already in use: " + client.SubID})
				continue
			}
			takenEmails[key], takenSubIDs[client.SubID] = true, true

			rec := client.ToRecord()
			rec.LimitHwid = items[src[j]].LimitHwid
			group, err := database.EnsureClientGroup(tx, rec.Group)
			if err != nil {
				return err
			}
			if group != nil {
				rec.Group = group.Name
			}
			stampNewClientProvenance(rec, ClientWriteOriginLocalImport, "", false)
			if err := tx.Create(rec).Error; err != nil {
				return err
			}
			// gorm default:true drops enable=false on Create — restate (#6478).
			if !client.Enable {
				if err := tx.Model(rec).UpdateColumn("enable", false).Error; err != nil {
					return err
				}
			}
			liftTombstonesOnCommit(tx, client.Email)
			joined = append(joined, groupMove{email: client.Email, to: rec.Group})
			created = append(created, src[j])
		}
		return moveGroupBaselines(tx, joined)
	})
	if err != nil {
		return nil, nil, err
	}
	return created, skipped, nil
}

// restorePortableState brings back the counters and external links of the clients an import
// created, in batches rather than one writer round-trip per client.
func restorePortableState(inboundSvc *InboundService, items []ClientCreatePayload, inserted []int, links map[int][]model.ClientExternalLink) error {
	pending := make([]int, 0, len(inserted))
	for _, i := range inserted {
		if items[i].Traffic != nil || len(links[i]) > 0 {
			pending = append(pending, i)
		}
	}
	for batch := range slices.Chunk(pending, portableBatchSize) {
		if err := runSerializedTx(func(tx *gorm.DB) error {
			restored := make([]string, 0, len(batch))
			for _, i := range batch {
				if items[i].Traffic != nil {
					restored = append(restored, strings.TrimSpace(items[i].Client.Email))
				}
			}
			// The counters replace those of a usage row that outlived an earlier client.
			if err := adjustGroupBaselinesForRemovedTraffic(tx, restored); err != nil {
				return err
			}
			for _, i := range batch {
				email := strings.TrimSpace(items[i].Client.Email)
				if items[i].Traffic != nil {
					if err := applyPortableTraffic(tx, inboundSvc, items[i]); err != nil {
						return err
					}
				}
				if len(links[i]) > 0 {
					if err := createPortableExternalLinks(tx, email, links[i]); err != nil {
						return err
					}
				}
			}
			return adjustGroupBaselinesForRestoredTraffic(tx, restored)
		}); err != nil {
			return err
		}
	}
	return nil
}

func createPortableExternalLinks(tx *gorm.DB, email string, rows []model.ClientExternalLink) error {
	var id int
	if err := tx.Model(&model.ClientRecord{}).Where("email = ?", email).Select("id").Take(&id).Error; err != nil {
		return err
	}
	for i := range rows {
		rows[i].ClientId = id
	}
	return tx.Create(&rows).Error
}

// applyPortableTraffic writes the exported counters. Attached clients got their row
// on create; an orphan's row (new, or kept by a keepTraffic delete) is upserted here.
func applyPortableTraffic(tx *gorm.DB, inboundSvc *InboundService, item ClientCreatePayload) error {
	client := item.Client
	client.Email = strings.TrimSpace(client.Email)
	if len(item.InboundIds) == 0 {
		if err := inboundSvc.AddClientStat(tx, 0, &client); err != nil {
			return err
		}
	}
	return tx.Model(&xray.ClientTraffic{}).Where("email = ?", client.Email).Updates(map[string]any{
		"up":             clampTrafficCounter(item.Traffic.Up),
		"down":           clampTrafficCounter(item.Traffic.Down),
		"reset_count":    item.Traffic.ResetCount,
		"last_online":    item.Traffic.LastOnline,
		"last_sub_fetch": item.Traffic.LastSubFetch,
	}).Error
}
