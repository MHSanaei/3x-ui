package service

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
)

// clientIdentity is what stays of a client that is given another name.
type clientIdentity struct{ subID, credential string }

func identityOf(protocol model.Protocol, c model.Client) clientIdentity {
	return clientIdentity{subID: c.SubID, credential: rosterCredential(protocol, c)}
}

// clientsRenamedOnNode pairs the clients the node no longer lists with those it lists instead: the same
// subscription and credential under another name. The result maps the name here to the one there.
func clientsRenamedOnNode(central []model.Inbound, tagToCentral map[string]*model.Inbound, snap *runtime.TrafficSnapshot, cache *nodeSettingsCache) map[string]string {
	changed := false
	for _, snapIb := range snap.Inbounds {
		if snapIb != nil {
			c := tagToCentral[snapIb.Tag]
			changed = changed || c != nil && c.Settings != snapIb.Settings
		}
	}
	if !changed {
		return nil
	}
	listed, known := make(map[string]struct{}), make(map[string]struct{})
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		cache.pin(snapIb.Settings)
		// A list that does not parse may still hold every name.
		if _, err := cache.typed(snapIb.Settings); err != nil {
			return nil
		}
		cache.addClientEmails(snapIb.Settings, listed)
	}
	for i := range central {
		cache.pin(central[i].Settings)
		cache.addClientEmails(central[i].Settings, known)
	}

	names := make(map[string]string)
	unclear := make(map[string]struct{})
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil || tagToCentral[snapIb.Tag] == nil {
			continue
		}
		gone := make(map[clientIdentity][]string)
		for _, c := range cache.entryClients(tagToCentral[snapIb.Tag].Settings) {
			if _, still := listed[c.Email]; !still && c.Email != "" {
				id := identityOf(snapIb.Protocol, c)
				gone[id] = append(gone[id], c.Email)
			}
		}
		if len(gone) == 0 {
			continue
		}
		came := make(map[clientIdentity][]string)
		for _, c := range cache.entryClients(snapIb.Settings) {
			if _, before := known[c.Email]; !before && c.Email != "" {
				id := identityOf(snapIb.Protocol, c)
				came[id] = append(came[id], c.Email)
			}
		}
		for id, from := range gone {
			to := came[id]
			if id.credential == "" || len(to) == 0 {
				continue
			}
			if earlier, paired := names[from[0]]; len(from) > 1 || len(to) > 1 || paired && earlier != to[0] {
				for _, email := range from {
					unclear[email] = struct{}{}
				}
				continue
			}
			names[from[0]] = to[0]
		}
	}
	taken := make(map[string]int, len(names))
	for _, to := range names {
		taken[strings.ToLower(to)]++
	}
	maps.DeleteFunc(names, func(from, to string) bool {
		_, doubtful := unclear[from]
		return doubtful || taken[strings.ToLower(to)] > 1
	})
	return names
}

// followClientRenames gives the clients the node renamed their new name on this whole panel, as an edit here
// would. It returns those it did rename.
func (s *InboundService) followClientRenames(tx *gorm.DB, nodeID int, names map[string]string, waits map[string]struct{}, batch *trafficMutationBatch) (map[string]string, error) {
	followed := make(map[string]string, len(names))
	for _, from := range slices.Sorted(maps.Keys(names)) {
		to := names[from]
		if _, moving := waits[strings.ToLower(from)]; moving || isClientEmailTombstoned(from) || isClientEmailTombstoned(to) {
			continue
		}
		var record model.ClientRecord
		if err := tx.Where("email = ?", from).First(&record).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		spellings := EmailSpellings([]string{to})
		var others int64
		if err := tx.Model(&model.ClientRecord{}).Where("id <> ? AND (LOWER(email) IN ? OR email IN ?)", record.Id, spellings, spellings).
			Count(&others).Error; err != nil {
			return nil, err
		}
		var inbounds []*model.Inbound
		if err := tx.Where("id IN (?)", tx.Model(&model.ClientInbound{}).Select("inbound_id").Where("client_id = ?", record.Id)).
			Order("id").Find(&inbounds).Error; err != nil {
			return nil, err
		}
		refused := validateClientEmail(to)
		if strings.TrimSpace(to) != to {
			refused = errors.New("it carries surrounding white space")
		}
		if refused == nil && slices.ContainsFunc(inbounds, func(ib *model.Inbound) bool { return ib.Protocol == model.TUIC }) {
			refused = tuic.ValidateRelayEmail(to)
		}
		if refused == nil && others > 0 {
			refused = errors.New("another client here has that name")
		}
		if refused != nil {
			logger.Warningf("node %d renamed client %.64q to %.64q, not following: %v", nodeID, from, to, refused)
			continue
		}

		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", record.Id).Update("email", to).Error; err != nil {
			return nil, err
		}
		if err := renameClientHistoryTx(tx, from, to, clientChangeSourceNode, true); err != nil {
			return nil, err
		}
		for _, ib := range inbounds {
			if err := s.renameClientOnInbound(tx, ib, nodeID, from, to, batch); err != nil {
				return nil, err
			}
		}
		followed[from] = to
	}
	return followed, batch.markNodesTx(tx)
}

func (s *InboundService) renameClientOnInbound(tx *gorm.DB, ib *model.Inbound, renamedOn int, from, to string, batch *trafficMutationBatch) error {
	members, entries, ok := splitSettingsClients(ib.Settings)
	if !ok {
		return nil
	}
	enabled, found := false, false
	for i, entry := range entries {
		client, ok := readSettingsClient(entry)
		if !ok || client.Email != from {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return err
		}
		name, err := json.Marshal(to)
		if err != nil {
			return err
		}
		fields["email"] = name
		if entries[i], err = json.Marshal(fields); err != nil {
			return err
		}
		found = true
		enabled = json.Unmarshal(client.Enable, &enabled) == nil && enabled
	}
	if !found {
		return nil
	}
	ib.Settings, _ = joinSettingsClients(ib.Settings, members, entries)
	if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", ib.Settings).Error; err != nil {
		return err
	}
	switch {
	case ib.NodeID == nil && ib.Enable && enabled:
		batch.localPlans = append(batch.localPlans, trafficLocalApplyPlan{action: trafficRemoveUser, inbound: *ib, email: from})
		batch.addLocalUsers(ib, map[string]struct{}{to: {}})
	case ib.NodeID != nil && *ib.NodeID != renamedOn:
		batch.addNode(*ib.NodeID)
	}
	return nil
}
