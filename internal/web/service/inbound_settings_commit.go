package service

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

type inboundSettingsUpdate struct {
	inboundId   int
	newSettings string
	newIdx      *fastSettingsIndex
}

// commitInboundClientSettings writes a client op's edit (base → ib.Settings) onto
// the settings committed now: a traffic tick after the op's read must survive.
func commitInboundClientSettings(tx *gorm.DB, ib *model.Inbound, base string) error {
	defer InvalidateSubData()
	var current []string
	if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Pluck("settings", &current).Error; err != nil {
		return err
	}
	if len(current) == 1 && current[0] != base {
		merged, err := rebaseClientSettings(base, ib.Settings, current[0])
		if err != nil {
			return err
		}
		ib.Settings = merged
	}
	return tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", ib.Settings).Error
}

// commitEditedClients commits a client op's edit and gives its clients the switch and the deadline the
// settings hold then, so that a traffic tick after the op's read survives in the client's other rows too.
func commitEditedClients(tx *gorm.DB, ib *model.Inbound, base string, edited []model.Client) error {
	ours := ib.Settings
	if err := commitInboundClientSettings(tx, ib, base); err != nil {
		return err
	}
	return followTrafficTick(ours, ib.Settings, edited)
}

func followTrafficTick(read, current string, edited []model.Client) error {
	if read == current {
		return nil
	}
	var settings struct {
		Clients []model.Client `json:"clients"`
	}
	if err := json.Unmarshal([]byte(current), &settings); err != nil {
		return err
	}
	for i := range edited {
		for j := range settings.Clients {
			if stored := &settings.Clients[j]; stored.Email == edited[i].Email {
				edited[i].Enable, edited[i].ExpiryTime = stored.Enable, stored.ExpiryTime
				break
			}
		}
	}
	return nil
}

// commitInboundSettingsDirectWithIdx writes settings already patched inside
// the active serialized transaction and stages the updated index for commit.
func commitInboundSettingsDirectWithIdx(tx *gorm.DB, inboundId int, newSettings string, newIdx *fastSettingsIndex) error {
	defer InvalidateSubData()
	db := tx
	if state := serializedTxOf(tx); state != nil {
		db = withSkipSettingsCacheInvalidation(tx)
		if newIdx != nil {
			state.stageSettingsCache(inboundId, newIdx)
		} else {
			state.markSettingsDirty(inboundId)
		}
	}
	return db.Model(&model.Inbound{}).Where("id = ?", inboundId).Update("settings", newSettings).Error
}

// commitInboundsSettingsBatch writes updated settings blobs across multiple
// inbounds in chunked CASE UPDATE statements to avoid per-inbound SQL round-trips.
func commitInboundsSettingsBatch(tx *gorm.DB, updates []inboundSettingsUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	if len(updates) == 1 {
		return commitInboundSettingsDirectWithIdx(tx, updates[0].inboundId, updates[0].newSettings, updates[0].newIdx)
	}
	defer InvalidateSubData()

	db := tx
	state := serializedTxOf(tx)
	if state != nil {
		db = withSkipSettingsCacheInvalidation(tx)
	}

	const batchChunk = 50
	for start := 0; start < len(updates); start += batchChunk {
		end := min(start+batchChunk, len(updates))
		chunk := updates[start:end]

		var sb strings.Builder
		sb.Grow(64 + len(chunk)*24)
		args := make([]any, 0, len(chunk)*3)
		sb.WriteString("UPDATE inbounds SET settings = CASE id")
		for _, u := range chunk {
			sb.WriteString(" WHEN ? THEN ?")
			args = append(args, u.inboundId, u.newSettings)
		}
		sb.WriteString(" END WHERE id IN (")
		for i, u := range chunk {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
			args = append(args, u.inboundId)
		}
		sb.WriteByte(')')

		if err := db.Exec(sb.String(), args...).Error; err != nil {
			return err
		}
		if state != nil {
			for _, u := range chunk {
				if u.newIdx != nil {
					state.stageSettingsCache(u.inboundId, u.newIdx)
				} else {
					state.markSettingsDirty(u.inboundId)
				}
			}
		}
	}
	return nil
}

// rebaseClientSettings three-way merges settings JSON: every key and client field
// ours left as base had it takes current's value; clients are matched by email.
func rebaseClientSettings(base, ours, current string) (string, error) {
	var baseM, oursM, curM map[string]any
	for _, p := range []struct {
		raw string
		dst *map[string]any
	}{{base, &baseM}, {ours, &oursM}, {current, &curM}} {
		if err := json.Unmarshal([]byte(p.raw), p.dst); err != nil {
			return "", err
		}
	}
	out := mergeFields(baseM, oursM, curM)
	baseClients, _ := baseM["clients"].([]any)
	oursClients, _ := oursM["clients"].([]any)
	curClients, _ := curM["clients"].([]any)
	if _, has := oursM["clients"]; has {
		out["clients"] = mergeClientLists(baseClients, oursClients, curClients)
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func mergeFields(base, ours, current map[string]any) map[string]any {
	out := make(map[string]any, len(current)+len(ours))
	for k, v := range current {
		out[k] = v
	}
	keys := make(map[string]struct{}, len(base)+len(ours))
	for k := range base {
		keys[k] = struct{}{}
	}
	for k := range ours {
		keys[k] = struct{}{}
	}
	for k := range keys {
		bv, inBase := base[k]
		ov, inOurs := ours[k]
		if inBase == inOurs && reflect.DeepEqual(bv, ov) {
			continue
		}
		if inOurs {
			out[k] = ov
		} else {
			delete(out, k)
		}
	}
	return out
}

func clientEntryEmail(entry any) (map[string]any, string) {
	m, ok := entry.(map[string]any)
	if !ok {
		return nil, ""
	}
	email, _ := m["email"].(string)
	return m, email
}

func indexClientsByEmail(list []any) map[string]map[string]any {
	out := make(map[string]map[string]any, len(list))
	for _, entry := range list {
		if m, email := clientEntryEmail(entry); email != "" {
			out[email] = m
		}
	}
	return out
}

// mergeClientLists keeps ours' order. A client ours removed stays removed; one a
// concurrent writer added or removed keeps that change unless ours edited it.
func mergeClientLists(base, ours, current []any) []any {
	baseBy := indexClientsByEmail(base)
	curBy := indexClientsByEmail(current)
	out := make([]any, 0, len(ours)+len(current))
	placed := make(map[string]struct{}, len(ours))
	for _, entry := range ours {
		o, email := clientEntryEmail(entry)
		if email == "" {
			out = append(out, entry)
			continue
		}
		placed[email] = struct{}{}
		b, inBase := baseBy[email]
		c, inCur := curBy[email]
		switch {
		case !inBase:
			out = append(out, o)
		case !inCur:
			if !reflect.DeepEqual(b, o) {
				out = append(out, o)
			}
		default:
			out = append(out, mergeFields(b, o, c))
		}
	}
	for _, entry := range current {
		c, email := clientEntryEmail(entry)
		if email == "" {
			continue
		}
		if _, done := placed[email]; done {
			continue
		}
		if _, inBase := baseBy[email]; !inBase {
			out = append(out, c)
		}
	}
	return out
}

// keepStoredClients puts the stored client list back into an inbound save's
// payload: clients change through the client endpoints, never this form.
func keepStoredClients(payload, stored map[string]any) bool {
	storedClients, has := stored["clients"]
	if reflect.DeepEqual(payload["clients"], storedClients) {
		return false
	}
	if has {
		payload["clients"] = storedClients
	} else {
		delete(payload, "clients")
	}
	return true
}

// keepRunningPeriods gives the clients an inbound save writes back the deadline and enable of a period
// that a first use or a renewal has since begun: the stored entry would undo it (#7714).
func keepRunningPeriods(tx *gorm.DB, entries []any, clients []model.Client) (bool, error) {
	var emails []string
	for i := range clients {
		c := &clients[i]
		renews := c.Reset > 0 || c.ResetDay > 0 || c.ResetWeekday > 0
		if c.ExpiryTime < 0 || (c.ExpiryTime > 0 && renews) {
			emails = append(emails, c.Email)
		}
	}
	periods, err := runningPeriods(tx, emails)
	if err != nil {
		return false, err
	}
	for i := range clients {
		if period, ok := periods[clients[i].Email]; ok && period.ExpiryTime > clients[i].ExpiryTime {
			clients[i].ExpiryTime, clients[i].Enable = period.ExpiryTime, period.Enable
		} else {
			delete(periods, clients[i].Email)
		}
	}
	for _, entry := range entries {
		client, email := clientEntryEmail(entry)
		if period, ok := periods[email]; ok {
			client["expiryTime"], client["enable"] = period.ExpiryTime, period.Enable
		}
	}
	return len(periods) > 0, nil
}

// stampClientTimestamps preserves stored client timestamps without decoding
// stored.Settings into a generic map[string]any on node sync (#7652).
func stampClientTimestamps(clients []any, stored []model.Client, now int64) bool {
	storedCreated := make(map[string]int64, len(stored))
	storedUpdated := make(map[string]int64, len(stored))
	for i := range stored {
		if stored[i].Email == "" {
			continue
		}
		if stored[i].CreatedAt > 0 {
			storedCreated[stored[i].Email] = stored[i].CreatedAt
		}
		if stored[i].UpdatedAt > 0 {
			storedUpdated[stored[i].Email] = stored[i].UpdatedAt
		}
	}
	changed := false
	for _, entry := range clients {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		email, _ := m["email"].(string)
		if _, has := m["created_at"]; !has {
			if v := storedCreated[email]; v > 0 {
				m["created_at"] = v
			} else {
				m["created_at"] = now
			}
			changed = true
		}
		if _, has := m["updated_at"]; !has {
			if v := storedUpdated[email]; v > 0 {
				m["updated_at"] = v
				changed = true
			}
		}
	}
	return changed
}
