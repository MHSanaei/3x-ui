package service

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type parsedSettingsFallback struct {
	email string
	subID string
}

// parsedNodeSettings holds an immutable single-pass parse of one raw inbound settings blob.
// Consumers must clone members, rawEntries, or clients before mutating them.
type parsedNodeSettings struct {
	splitOK     bool
	members     map[string]json.RawMessage
	rawEntries  []json.RawMessage
	clients     []model.Client
	entryMetaOK []bool
	fallback    map[int]parsedSettingsFallback
	clientsErr  error
}

// nodeSettingsCache reuses immutable parses of identical settings strings within one merge.
// Its map stays nil on warm skipStructure hits so compact counter ticks pay zero parse cost.
type nodeSettingsCache struct {
	byRaw map[string]*parsedNodeSettings
}

func (c *nodeSettingsCache) get(raw string) *parsedNodeSettings {
	if c == nil {
		return parseNodeSettings(raw)
	}
	if p, ok := c.byRaw[raw]; ok {
		return p
	}
	p := parseNodeSettings(raw)
	if c.byRaw == nil {
		c.byRaw = make(map[string]*parsedNodeSettings)
	}
	c.byRaw[raw] = p
	return p
}

func parseNodeSettings(raw string) *parsedNodeSettings {
	members, rawEntries, ok := splitSettingsClients(raw)
	if !ok {
		clients, err := ParseInboundSettingsClients(raw)
		return &parsedNodeSettings{clients: clients, clientsErr: err}
	}
	delete(members, "clients")
	p := &parsedNodeSettings{
		splitOK:    true,
		members:    members,
		rawEntries: rawEntries,
	}
	if len(rawEntries) == 0 {
		return p
	}
	clients := make([]model.Client, len(rawEntries))
	metaOK := make([]bool, len(rawEntries))
	for i, entry := range rawEntries {
		isObj := len(entry) > 0 && entry[0] == '{'
		if err := json.Unmarshal(entry, &clients[i]); err != nil {
			if p.clientsErr == nil {
				p.clientsErr = err
			}
			if isObj {
				if sc, ok := readSettingsClient(entry); ok {
					var subID string
					_ = json.Unmarshal(sc.SubID, &subID)
					if p.fallback == nil {
						p.fallback = make(map[int]parsedSettingsFallback)
					}
					p.fallback[i] = parsedSettingsFallback{email: sc.Email, subID: subID}
					metaOK[i] = true
				}
			}
			continue
		}
		metaOK[i] = isObj
	}
	p.clients = clients
	p.entryMetaOK = metaOK
	return p
}

func (p *parsedNodeSettings) entryMeta(i int) (email, subID string, ok bool) {
	if i < 0 || i >= len(p.entryMetaOK) || !p.entryMetaOK[i] {
		return "", "", false
	}
	if fb, hit := p.fallback[i]; hit {
		return fb.email, fb.subID, true
	}
	return p.clients[i].Email, p.clients[i].SubID, true
}

func (p *parsedNodeSettings) entryClient(i int) *model.Client {
	if i < 0 || i >= len(p.entryMetaOK) || !p.entryMetaOK[i] {
		return nil
	}
	if _, failed := p.fallback[i]; failed {
		return nil
	}
	return &p.clients[i]
}

func (c *nodeSettingsCache) clients(raw string) ([]model.Client, error) {
	p := c.get(raw)
	if p.clientsErr != nil {
		return nil, p.clientsErr
	}
	if len(p.clients) == 0 {
		return nil, nil
	}
	return slices.Clone(p.clients), nil
}

func (c *nodeSettingsCache) hasClients(raw string) (bool, error) {
	p := c.get(raw)
	if p.clientsErr != nil {
		return false, p.clientsErr
	}
	return len(p.clients) > 0, nil
}

func (c *nodeSettingsCache) attachedEmails(raw string) (map[string]struct{}, bool) {
	p := c.get(raw)
	if p.clientsErr != nil {
		return nil, false
	}
	emails := make(map[string]struct{}, len(p.clients))
	for i := range p.clients {
		emails[strings.ToLower(p.clients[i].Email)] = struct{}{}
	}
	return emails, true
}

func (c *nodeSettingsCache) addClientEmails(raw string, dst map[string]struct{}) {
	p := c.get(raw)
	if p.clientsErr != nil {
		return
	}
	for i := range p.clients {
		dst[p.clients[i].Email] = struct{}{}
	}
}

func (c *nodeSettingsCache) readClaimInputs(snap *runtime.TrafficSnapshot) nodeClaimInputs {
	inputs := nodeClaimInputs{
		subIDByEmail: map[string]string{},
		refused:      map[string]string{},
		sharesSubID:  map[string]struct{}{},
	}
	firstEmailBySub := map[string]string{}
	for _, snapIb := range snap.Inbounds {
		if snapIb == nil {
			continue
		}
		p := c.get(snapIb.Settings)
		if !p.splitOK {
			continue
		}
		for i := range p.rawEntries {
			email, subID, ok := p.entryMeta(i)
			if !ok || email == "" {
				continue
			}
			if email != strings.TrimSpace(email) {
				inputs.refused[email] = "its email carries surrounding white space"
				continue
			}
			if _, seen := inputs.subIDByEmail[email]; !seen {
				inputs.subIDByEmail[email] = subID
				if first, taken := firstEmailBySub[subID]; subID != "" && taken && !strings.EqualFold(first, email) {
					inputs.sharesSubID[email] = struct{}{}
				} else if subID != "" && !taken {
					firstEmailBySub[subID] = email
				}
			}
		}
	}
	return inputs
}

func (c *nodeSettingsCache) applyClaims(claims *nodeClientClaims, settings string) string {
	if len(claims.refused) == 0 && len(claims.shared) == 0 && len(claims.storedSubID) == 0 {
		return settings
	}
	p := c.get(settings)
	if !p.splitOK {
		return settings
	}
	changed := false
	kept := make([]json.RawMessage, 0, len(p.rawEntries))
	for i, entry := range p.rawEntries {
		email, _, ok := p.entryMeta(i)
		if !ok || email == "" {
			kept = append(kept, entry)
			continue
		}
		if _, refused := claims.refused[email]; refused {
			changed = true
			continue
		}
		var override map[string]json.RawMessage
		if rec, shared := claims.shared[email]; shared {
			if reported := p.entryClient(i); reported != nil {
				override = sharedClientEntryDecoded(rec, entry, reported)
			}
		} else if subID, keep := claims.storedSubID[email]; keep {
			if json.Unmarshal(entry, &override) == nil {
				override["subId"], _ = json.Marshal(subID)
			}
		}
		if override == nil {
			kept = append(kept, entry)
			continue
		}
		rewritten, err := json.Marshal(override)
		if err != nil {
			kept = append(kept, entry)
			continue
		}
		changed = true
		kept = append(kept, rewritten)
	}
	if !changed {
		return settings
	}
	out, _ := joinSettingsClients(settings, maps.Clone(p.members), kept)
	return out
}

func (c *nodeSettingsCache) usageOnlyIn(claims *nodeClientClaims, settings string) map[string]struct{} {
	out := map[string]struct{}{}
	if len(claims.usageOnly) == 0 {
		return out
	}
	p := c.get(settings)
	if !p.splitOK {
		return out
	}
	for i := range p.rawEntries {
		if email, _, ok := p.entryMeta(i); ok {
			if _, only := claims.usageOnly[email]; only {
				out[strings.ToLower(email)] = struct{}{}
			}
		}
	}
	return out
}

func (c *nodeSettingsCache) stripTombstoned(settings string) (string, bool) {
	if !hasActiveDeleteTombstones() {
		return settings, false
	}
	p := c.get(settings)
	if !p.splitOK || len(p.rawEntries) == 0 {
		return settings, false
	}
	kept := make([]json.RawMessage, 0, len(p.rawEntries))
	for i, entry := range p.rawEntries {
		if email, _, ok := p.entryMeta(i); ok && email != "" && isClientEmailTombstoned(email) {
			continue
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(p.rawEntries) {
		return settings, false
	}
	return joinSettingsClients(settings, maps.Clone(p.members), kept)
}

func (c *nodeSettingsCache) dedupeClients(settings string) (string, bool) {
	p := c.get(settings)
	if !p.splitOK || len(p.rawEntries) < 2 {
		return settings, false
	}
	seen := make(map[string]struct{}, len(p.rawEntries))
	kept := make([]json.RawMessage, 0, len(p.rawEntries))
	for i, entry := range p.rawEntries {
		if email, _, ok := p.entryMeta(i); ok && email != "" {
			key := strings.ToLower(email)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		kept = append(kept, entry)
	}
	if len(kept) == len(p.rawEntries) {
		return settings, false
	}
	return joinSettingsClients(settings, maps.Clone(p.members), kept)
}

func (c *nodeSettingsCache) liftLifecycle(settings string, trafficByEmail map[string]*xray.ClientTraffic) (string, bool) {
	if len(trafficByEmail) == 0 {
		return settings, false
	}
	p := c.get(settings)
	if !p.splitOK || len(p.rawEntries) == 0 {
		return settings, false
	}
	var rewrittenEntries []json.RawMessage
	changed := false
	for i, entry := range p.rawEntries {
		email, _, ok := p.entryMeta(i)
		if !ok || email == "" {
			continue
		}
		tr := trafficByEmail[email]
		if tr == nil {
			continue
		}
		var nodeExpiry int64
		var nodeEnable bool
		client := p.entryClient(i)
		if client == nil {
			sc, scOK := readSettingsClient(entry)
			if !scOK {
				continue
			}
			var hasExpiry bool
			nodeExpiry, hasExpiry = jsonClientInt64(sc.ExpiryTime)
			if !hasExpiry {
				continue
			}
			_ = json.Unmarshal(sc.Enable, &nodeEnable)
		} else {
			nodeExpiry = client.ExpiryTime
			nodeEnable = client.Enable
		}
		merged := mergeActivationExpiry(tr.ExpiryTime, nodeExpiry)
		if merged == nodeExpiry && nodeEnable == tr.Enable {
			continue
		}
		// Distinguish explicit expiryTime:0 from omitted/non-numeric expiryTime only on divergence.
		if client != nil && nodeExpiry == 0 {
			sc, scOK := readSettingsClient(entry)
			if !scOK {
				continue
			}
			var hasExpiry bool
			nodeExpiry, hasExpiry = jsonClientInt64(sc.ExpiryTime)
			if !hasExpiry {
				continue
			}
			_ = json.Unmarshal(sc.Enable, &nodeEnable)
			merged = mergeActivationExpiry(tr.ExpiryTime, nodeExpiry)
			if merged == nodeExpiry && nodeEnable == tr.Enable {
				continue
			}
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(entry, &fields) != nil {
			continue
		}
		fields["expiryTime"] = json.RawMessage(strconv.FormatInt(merged, 10))
		fields["enable"] = json.RawMessage(strconv.FormatBool(tr.Enable))
		rewritten, err := json.Marshal(fields)
		if err != nil {
			continue
		}
		if rewrittenEntries == nil {
			rewrittenEntries = slices.Clone(p.rawEntries)
		}
		rewrittenEntries[i] = rewritten
		changed = true
	}
	if !changed {
		return settings, false
	}
	return joinSettingsClients(settings, maps.Clone(p.members), rewrittenEntries)
}

func (c *nodeSettingsCache) absoluteExpiries(settings string) map[string]int64 {
	out := map[string]int64{}
	p := c.get(settings)
	if !p.splitOK {
		return out
	}
	for i, entry := range p.rawEntries {
		email, _, ok := p.entryMeta(i)
		if !ok || email == "" {
			continue
		}
		if client := p.entryClient(i); client != nil {
			if client.ExpiryTime > 0 {
				out[email] = client.ExpiryTime
			}
			continue
		}
		if sc, scOK := readSettingsClient(entry); scOK {
			if exp, has := jsonClientInt64(sc.ExpiryTime); has && exp > 0 {
				out[email] = exp
			}
		}
	}
	return out
}
