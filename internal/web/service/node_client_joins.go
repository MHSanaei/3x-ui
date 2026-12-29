package service

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"

	"gorm.io/gorm"
)

// nodeClientJoins finds the clients that a push only adds to one more inbound of their node. Their quota, deadline
// and other shared values may be older here than on the node, so the push must not claim them.
type nodeClientJoins struct {
	nodeID int
	// inbounds are those of the node with their bases, read when a push adds a client.
	inbounds func() ([]*model.Inbound, error)
	// known are the entries the node was last known to have as they are here, by email.
	known map[string][]model.Client
}

// joinsOfNode reads the inbounds of a node for a push outside its sync.
func joinsOfNode(db *gorm.DB, nodeID int) *nodeClientJoins {
	return &nodeClientJoins{nodeID: nodeID, inbounds: func() (inbounds []*model.Inbound, err error) {
		err = readNodeSnapshot(db, func(tx *gorm.DB) error {
			if err := tx.Where("node_id = ?", nodeID).Find(&inbounds).Error; err != nil {
				return err
			}
			return loadInboundBasesTx(tx, inbounds)
		})
		return inbounds, err
	}}
}

// anyRunsElsewhereOnNode reports whether a node has one of clients on another of its inbounds.
func anyRunsElsewhereOnNode(tx *gorm.DB, nodeID, inboundID int, clients []model.Client) (bool, error) {
	for _, batch := range chunkStrings(clientEmailsFromClients(clients), sqlInChunk) {
		var found int64
		if err := tx.Table("clients c").Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("c.email IN ? AND i.node_id = ? AND i.id <> ?", batch, nodeID, inboundID).
			Limit(1).Count(&found).Error; err != nil || found > 0 {
			return found > 0, err
		}
	}
	return false, nil
}

// name puts those clients on push. made marks an inbound that the node does not have, or no longer.
func (j *nodeClientJoins) name(push *model.Inbound, made bool) error {
	push.JoinedClients = nil
	kept, added, err := runtime.ClientsSinceBase(push, j.nodeID)
	if made {
		added = append(added, kept...)
	}
	if err != nil || len(added) == 0 {
		return err
	}
	if j.known == nil {
		if err := j.load(); err != nil {
			return err
		}
	}
	for _, client := range added {
		email := strings.TrimSpace(client.Email)
		if slices.ContainsFunc(j.known[email], func(known model.Client) bool { return sameClientVersion(known, client) }) {
			push.JoinedClients = append(push.JoinedClients, email)
		}
	}
	return nil
}

func (j *nodeClientJoins) load() error {
	inbounds, err := j.inbounds()
	if err != nil {
		return err
	}
	j.known = make(map[string][]model.Client)
	for _, ib := range inbounds {
		if ib.NodeBase == nil {
			continue
		}
		kept, _, err := runtime.ClientsSinceBase(ib, j.nodeID)
		if err != nil {
			return err
		}
		for _, client := range kept {
			email := strings.TrimSpace(client.Email)
			j.known[email] = append(j.known[email], client)
		}
	}
	delete(j.known, "")
	return nil
}

// sameClientVersion compares two entries of a client but for what belongs to one inbound. Older entries leave out
// some values, which says nothing.
func sameClientVersion(a, b model.Client) bool {
	normalizeClientTrafficReset(&a)
	normalizeClientTrafficReset(&b)
	merged, other := a.ToRecord(), b.ToRecord()
	for _, optional := range [][2]*string{
		{&merged.UUID, &other.UUID},
		{&merged.Auth, &other.Auth},
		{&merged.Secret, &other.Secret},
		{&merged.Security, &other.Security},
		{&merged.Reverse, &other.Reverse},
		{&merged.AdTag, &other.AdTag},
		{&merged.SubID, &other.SubID},
		{&merged.Group, &other.Group},
	} {
		*optional[0] = cmp.Or(*optional[0], *optional[1])
	}
	before := *merged
	other.Password, other.ForwardedPorts, other.ClientHostRuleIds = "", "", nil
	other.Enable, other.CreatedAt = before.Enable, 0
	applyClientRecordMerge(merged, other)
	keepLinkOwnedFields(merged, &before, false, false)
	return reflect.DeepEqual(*merged, before)
}

// joinedClient is a client pushed to one more inbound of this panel, with the values its record has here but
// what belongs to that inbound. A credential the client had no use for so far comes from the push.
func joinedClient(rec *model.ClientRecord, pushed model.Client, protocol model.Protocol, ssMethod string) model.Client {
	joined := *rec.ToClient()
	joined.ID, joined.Auth, joined.Secret = cmp.Or(joined.ID, pushed.ID), cmp.Or(joined.Auth, pushed.Auth), cmp.Or(joined.Secret, pushed.Secret)
	joined.Security, joined.AdTag = cmp.Or(joined.Security, pushed.Security), cmp.Or(joined.AdTag, pushed.AdTag)
	joined.Reverse = cmp.Or(joined.Reverse, pushed.Reverse)
	if !protocol.HasClientPassword() || !validShadowsocksClientKey(ssMethod, joined.Password) {
		joined.Password = pushed.Password
	}
	joined.Flow, joined.Enable, joined.UpdatedAt = pushed.Flow, pushed.Enable, pushed.UpdatedAt
	joined.PrivateKey, joined.PublicKey, joined.PreSharedKey = pushed.PrivateKey, pushed.PublicKey, pushed.PreSharedKey
	joined.AllowedIPs, joined.KeepAlive, joined.ForwardedPorts = pushed.AllowedIPs, pushed.KeepAlive, pushed.ForwardedPorts
	joined.WireguardDevices, joined.WgDeviceLimit = pushed.WireguardDevices, pushed.WgDeviceLimit
	return joined
}

// joinedClients are the clients a push only adds to an inbound, in the version they were taken in.
type joinedClients struct {
	emails   []string
	bindings *clientAttachBindings
}

// check makes the panel that pushed send it again when one of them changed here since.
func (j *joinedClients) check(tx *gorm.DB) error {
	if j == nil {
		return nil
	}
	err := j.bindings.check(tx, j.emails)
	if errors.Is(err, errClientAttachChanged) {
		return errPushOutrun
	}
	return err
}

// takeJoinedClients gives the clients a push only adds to inbound the version and the name this panel has them in on
// its other inbounds. One that no longer runs here comes as it was pushed, one already on stored stays as it is.
func (s *InboundService) takeJoinedClients(inbound, stored *model.Inbound) (*joinedClients, error) {
	fields, readable := settingsObject(inbound.Settings)
	entries, _ := fields["clients"].([]any)
	if !s.FromNodeSync || len(inbound.JoinedClients) == 0 || !readable {
		return nil, nil
	}
	generation := database.ConnectionGeneration()
	pushed, err := settingsEntriesToClients(entries)
	if err != nil {
		return nil, err
	}
	listed, onIt := make(map[string]struct{}, len(pushed)), make(map[string]struct{})
	for i := range pushed {
		pushed[i].Email = strings.TrimSpace(pushed[i].Email)
		listed[pushed[i].Email] = struct{}{}
	}
	if stored != nil {
		clients, err := ParseInboundSettingsClients(stored.Settings)
		if err != nil {
			return nil, err
		}
		for i := range clients {
			onIt[strings.TrimSpace(clients[i].Email)] = struct{}{}
		}
	}
	here, err := clientsRunningHere(pushed, inbound.JoinedClients)
	if err != nil {
		return nil, err
	}
	method := shadowsocksMethodOf(inbound)
	var records []*model.ClientRecord
	taken := &joinedClients{}
	names, stays := make(map[string]string), make(map[string]struct{})
	for i := range pushed {
		rec := here[pushed[i].Email]
		if rec == nil {
			continue
		}
		if _, both := listed[rec.Email]; both && rec.Email != pushed[i].Email {
			continue
		}
		names[pushed[i].Email] = rec.Email
		if _, already := onIt[rec.Email]; already && inbound.NamesChanges {
			stays[pushed[i].Email] = struct{}{}
			continue
		}
		raw, err := json.Marshal(joinedClient(rec, pushed[i], inbound.Protocol, method))
		if err != nil {
			return nil, err
		}
		var entry map[string]any
		if err := json.Unmarshal(raw, &entry); err != nil {
			return nil, err
		}
		entries[i], records, taken.emails = entry, append(records, rec), append(taken.emails, rec.Email)
	}
	if len(names) == 0 {
		return nil, nil
	}
	inbound.ChangedClients = slices.DeleteFunc(slices.Clone(inbound.ChangedClients), func(email string) bool {
		_, asItIs := stays[email]
		return asItIs
	})
	inbound.SwitchEmails = slices.Clone(inbound.SwitchEmails)
	for _, emails := range [][]string{inbound.ChangedClients, inbound.SwitchEmails} {
		for i, email := range emails {
			emails[i] = cmp.Or(names[email], email)
		}
	}
	taken.bindings = newClientAttachBindings(generation, records)
	inbound.Settings, err = encodeSettings(fields)
	return taken, err
}

// clientsRunningHere finds, by the name they are pushed under, the records of joining clients that some inbound
// here lists. One the admin of this panel renamed is known by its subscription and a credential.
func clientsRunningHere(pushed []model.Client, joining []string) (map[string]*model.ClientRecord, error) {
	joins := make(map[string]*model.Client, len(joining))
	for _, email := range joining {
		joins[email] = nil
	}
	for i := range pushed {
		if _, named := joins[pushed[i].Email]; named {
			joins[pushed[i].Email] = &pushed[i]
		}
	}
	maps.DeleteFunc(joins, func(_ string, client *model.Client) bool { return client == nil })
	here := make(map[string]*model.ClientRecord, len(joins))
	find := func(column string, values []string, found func(*model.ClientRecord)) error {
		for _, batch := range chunkStrings(values, sqlInChunk) {
			var records []*model.ClientRecord
			if err := database.GetDB().Where(column+" IN ?", batch).
				Where("EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = clients.id)").
				Order("id").Find(&records).Error; err != nil {
				return err
			}
			for _, rec := range records {
				found(rec)
			}
		}
		return nil
	}
	if err := find("email", slices.Sorted(maps.Keys(joins)), func(rec *model.ClientRecord) { here[rec.Email] = rec }); err != nil {
		return nil, err
	}
	bySub := make(map[string][]*model.Client)
	for email, client := range joins {
		if here[email] == nil && client.SubID != "" {
			bySub[client.SubID] = append(bySub[client.SubID], client)
		}
	}
	err := find("sub_id", slices.Sorted(maps.Keys(bySub)), func(rec *model.ClientRecord) {
		for _, client := range bySub[rec.SubID] {
			if here[client.Email] == nil && sharesCredential(rec, client) {
				here[client.Email] = rec
			}
		}
	})
	return here, err
}

func sharesCredential(rec *model.ClientRecord, client *model.Client) bool {
	for _, pair := range [][2]string{
		{rec.UUID, client.ID},
		{rec.Password, client.Password},
		{rec.Auth, client.Auth},
		{rec.Secret, client.Secret},
		{rec.PublicKey, client.PublicKey},
	} {
		if pair[0] != "" && pair[0] == pair[1] {
			return true
		}
	}
	return false
}
