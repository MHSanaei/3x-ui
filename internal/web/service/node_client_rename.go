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

// followClientRenames gives the clients the node renamed their new name on this whole panel, when no other server
// of theirs knows them by another one. It returns those it did rename; the others are left in verdicts.
func (s *InboundService) followClientRenames(tx *gorm.DB, nodeID int, names map[string]string, waits map[string]struct{}, verdicts *clientVerdicts) (map[string]string, error) {
	followed := make(map[string]string, len(names))
	for _, from := range slices.Sorted(maps.Keys(names)) {
		to := names[from]
		if isClientEmailTombstoned(from) {
			continue
		}
		var record model.ClientRecord
		if err := tx.Where("email = ?", from).First(&record).Error; errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		renamed := clientDispute{there: to}
		if _, moving := waits[strings.ToLower(from)]; moving || isClientEmailTombstoned(to) {
			verdicts.open(&record, renamed, consentUnknown)
			continue
		}
		hosts, err := loadSharedClientHosts(tx, nodeID, []int{record.Id})
		if err != nil {
			return nil, err
		}
		answer := hosts[record.Id].consentTo(record.Id, func(there clientDispute) bool { return there.there == to })
		if answer != consentGiven {
			verdicts.open(&record, renamed, answer)
			continue
		}
		var inbounds []*model.Inbound
		if err := tx.Where("id IN (?)", tx.Model(&model.ClientInbound{}).Select("inbound_id").Where("client_id = ?", record.Id)).
			Order("id").Find(&inbounds).Error; err != nil {
			return nil, err
		}
		refused, err := refuseClientName(tx, record.Id, to, inbounds)
		if err != nil {
			return nil, err
		}
		if refused != nil {
			if verdicts.before.disputes[record.Id].there != to {
				logger.Warningf("node %d renamed client %.64q to %.64q, not following: %v", nodeID, from, to, refused)
			}
			verdicts.open(&record, renamed, consentRefused)
			continue
		}

		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", record.Id).Update("email", to).Error; err != nil {
			return nil, err
		}
		if err := renameClientHistoryTx(tx, from, to, clientChangeSourceNode, true); err != nil {
			return nil, err
		}
		for _, ib := range inbounds {
			settings, err := renameInSettings(ib.Settings, map[string]string{from: to})
			if err != nil {
				return nil, err
			}
			if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", settings).Error; err != nil {
				return nil, err
			}
		}
		for _, off := range hosts[record.Id].off {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, off); err != nil {
				return nil, err
			}
		}
		followed[from] = to
		verdicts.renamedHere[to] = struct{}{}
	}
	return followed, nil
}

// refuseClientName says why a client of this panel cannot have a name that a node gave it.
func refuseClientName(tx *gorm.DB, id int, name string, inbounds []*model.Inbound) (refused, err error) {
	if refused = validateClientEmail(name); refused != nil {
		return refused, nil
	}
	if strings.TrimSpace(name) != name {
		return errors.New("it carries surrounding white space"), nil
	}
	if slices.ContainsFunc(inbounds, func(ib *model.Inbound) bool { return ib.Protocol == model.TUIC }) {
		if refused = tuic.ValidateRelayEmail(name); refused != nil {
			return refused, nil
		}
	}
	spellings := EmailSpellings([]string{name})
	var others int64
	if err := tx.Model(&model.ClientRecord{}).Where("id <> ? AND (LOWER(email) IN ? OR email IN ?)", id, spellings, spellings).
		Count(&others).Error; err != nil || others == 0 {
		return nil, err
	}
	return errors.New("another client here has that name"), nil
}

// renameInSettings gives clients of an inbound other names, and leaves the rest of its settings as they are.
func renameInSettings(settings string, names map[string]string) (string, error) {
	if len(names) == 0 {
		return settings, nil
	}
	members, entries, ok := splitSettingsClients(settings)
	if !ok {
		return settings, nil
	}
	found := false
	for i, entry := range entries {
		client, ok := readSettingsClient(entry)
		if !ok {
			continue
		}
		name, renamed := names[client.Email]
		if !renamed {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return "", err
		}
		var err error
		if fields["email"], err = json.Marshal(name); err != nil {
			return "", err
		}
		if entries[i], err = json.Marshal(fields); err != nil {
			return "", err
		}
		found = true
	}
	if found {
		settings, _ = joinSettingsClients(settings, members, entries)
	}
	return settings, nil
}
