package service

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"

	"gorm.io/gorm"
)

// servedPassword is what one inbound of a node serves a client with.
type servedPassword struct {
	ClientID, InboundID int
	Email, Password     string
	method              string
	updatedAt           int64
	// written marks the inbounds of the write that is being settled. Their stamps can equal those of the others.
	written bool
}

// settlePasswordsOnOldNodes settles the clients of a write to the inbounds written. It refuses the write if a node
// could not serve one of asked, whose place or password there it changes.
func settlePasswordsOnOldNodes(tx *gorm.DB, written, clientIDs, asked []int) error {
	type nodeName struct {
		Id   int
		Name string
	}
	var nodes []nodeName
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var found []nodeName
		if err := tx.Table("nodes n").Select("DISTINCT n.id, n.name").
			Joins("JOIN inbounds i ON i.node_id = n.id").
			Joins("JOIN client_inbounds ci ON ci.inbound_id = i.id").
			Where("ci.client_id IN ? AND n.config_run = '' AND n.inbounds_adopted_at > 0", batch).
			Scan(&found).Error; err != nil {
			return err
		}
		nodes = append(nodes, found...)
	}
	slices.SortFunc(nodes, func(a, b nodeName) int { return cmp.Compare(a.Id, b.Id) })
	for _, node := range slices.Compact(nodes) {
		changed, unfit, err := settleOneNodePasswords(tx, node.Id, written, clientIDs)
		if err != nil {
			return err
		}
		for _, client := range unfit {
			if slices.Contains(asked, client.ClientID) {
				return errTwoKeysOnOldNode(client.Email, node.Name)
			}
		}
		if changed {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, node.Id); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrNodeHoldsOnePassword refuses a client that a node of an older build could not serve.
var ErrNodeHoldsOnePassword = errors.New("its version holds one password per client: update the node first")

func errTwoKeysOnOldNode(email, node string) error {
	return fmt.Errorf("client %q would need two Shadowsocks 2022 keys of different length on node %q: %w", email, node, ErrNodeHoldsOnePassword)
}

// checkOldNodeTakesClients refuses to move an inbound to a node of an older build that could not serve one of its
// clients there together with the inbounds it has.
func checkOldNodeTakesClients(db *gorm.DB, nodeID, inboundID int) error {
	var node model.Node
	if err := db.Select("id", "name", "config_run", "inbounds_adopted_at").Take(&node, nodeID).Error; err != nil {
		return err
	}
	if node.InboundsAdoptedAt == 0 || node.ConfigMark().KeepsInboundPasswords() {
		return nil
	}
	var clientIDs []int
	if err := db.Model(&model.ClientInbound{}).Where("inbound_id = ?", inboundID).Order("client_id").Pluck("client_id", &clientIDs).Error; err != nil {
		return err
	}
	served, _, err := loadServedPasswords(db, nodeID, inboundID, clientIDs)
	if err != nil {
		return err
	}
	for _, id := range clientIDs {
		if on := served[id]; len(on) > 0 && passwordThatFitsAll(on) == "" {
			return errTwoKeysOnOldNode(on[0].Email, node.Name)
		}
	}
	return nil
}

// settleOneNodePasswords gives clients, nil is all, one password on every inbound of a node of an older build. It holds
// one for each, so the last push would replace the others. unfit are those that no password fits.
func settleOneNodePasswords(tx *gorm.DB, nodeID int, written, clientIDs []int) (changed bool, unfit []servedPassword, err error) {
	batches := [][]int{nil}
	if clientIDs != nil {
		batches = chunkInts(clientIDs, sqlInChunk)
	}
	var splitIDs []int
	for _, batch := range batches {
		split := tx.Table("client_inbounds ci").Select("ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("i.node_id = ? AND ci.password <> ''", nodeID).
			Group("ci.client_id").Having("COUNT(DISTINCT ci.password) > 1")
		if batch != nil {
			split = split.Where("ci.client_id IN ?", batch)
		}
		var found []int
		if err := split.Order("ci.client_id").Scan(&found).Error; err != nil {
			return false, nil, err
		}
		splitIDs = append(splitIDs, found...)
	}
	if len(splitIDs) == 0 {
		return false, nil, nil
	}
	served, inbounds, err := loadServedPasswords(tx, nodeID, 0, splitIDs)
	if err != nil {
		return false, nil, err
	}
	fences, err := readNodeMoveFences(tx, nodeID)
	if err != nil {
		return false, nil, err
	}

	wanted := make(map[int]map[string]string)
	var settled []int
	for _, id := range splitIDs {
		on := served[id]
		for i := range on {
			on[i].written = slices.Contains(written, on[i].InboundID)
		}
		if slices.ContainsFunc(on, func(p servedPassword) bool { _, moving := fences.inbounds[p.InboundID]; return moving }) {
			continue
		}
		password := passwordThatFitsAll(on)
		if password == "" {
			unfit = append(unfit, on[0])
			continue
		}
		for _, p := range on {
			if p.Password == password {
				continue
			}
			if wanted[p.InboundID] == nil {
				wanted[p.InboundID] = make(map[string]string)
			}
			wanted[p.InboundID][p.Email] = password
			if err := tx.Model(&model.ClientInbound{}).Where("inbound_id = ? AND client_id = ?", p.InboundID, id).
				UpdateColumn("password", password).Error; err != nil {
				return false, nil, err
			}
		}
		settled = append(settled, id)
	}
	for _, id := range slices.Sorted(maps.Keys(wanted)) {
		settings, err := editSettingsClients(inbounds[id].Settings, "password", wanted[id])
		if err != nil {
			return false, nil, err
		}
		if err := tx.Model(&model.Inbound{}).Where("id = ?", id).Update("settings", settings).Error; err != nil {
			return false, nil, err
		}
	}
	return len(settled) > 0, unfit, settleRecordPasswords(tx, settled, nil)
}

// loadServedPasswords returns by client what the inbounds of a node serve it with, and the inbound movedID as well.
func loadServedPasswords(tx *gorm.DB, nodeID, movedID int, clientIDs []int) (map[int][]servedPassword, map[int]*model.Inbound, error) {
	served := make(map[int][]servedPassword, len(clientIDs))
	inbounds := make(map[int]*model.Inbound)
	stamps := make(map[int]map[string]int64)
	for _, batch := range chunkInts(clientIDs, sqlInChunk) {
		var links []servedPassword
		if err := tx.Table("client_inbounds ci").Select("ci.client_id, ci.inbound_id, ci.password, c.email").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN inbounds i ON i.id = ci.inbound_id").
			Where("(i.node_id = ? OR i.id = ?) AND ci.client_id IN ? AND ci.password <> ''", nodeID, movedID, batch).
			Order("ci.inbound_id").Scan(&links).Error; err != nil {
			return nil, nil, err
		}
		for _, link := range links {
			if inbounds[link.InboundID] == nil {
				var ib model.Inbound
				if err := tx.Select("id", "tag", "protocol", "settings").Take(&ib, link.InboundID).Error; err != nil {
					return nil, nil, err
				}
				inbounds[ib.Id], stamps[ib.Id] = &ib, make(map[string]int64)
				clients, err := ParseInboundSettingsClients(ib.Settings)
				if err != nil {
					logger.Warningf("inbound %q: %v", ib.Tag, err)
				}
				for _, c := range clients {
					stamps[ib.Id][c.Email] = c.UpdatedAt
				}
			}
			link.method = shadowsocksMethodOf(inbounds[link.InboundID])
			link.updatedAt = stamps[link.InboundID][link.Email]
			served[link.ClientID] = append(served[link.ClientID], link)
		}
	}
	return served, inbounds, nil
}

// passwordThatFitsAll is empty when a Shadowsocks 2022 inbound takes none of the passwords the others have.
func passwordThatFitsAll(on []servedPassword) string {
	latest := slices.Clone(on)
	slices.SortStableFunc(latest, func(a, b servedPassword) int {
		if a.written != b.written {
			if a.written {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.updatedAt, a.updatedAt)
	})
	for _, candidate := range latest {
		if !slices.ContainsFunc(on, func(p servedPassword) bool { return !validShadowsocksClientKey(p.method, candidate.Password) }) {
			return candidate.Password
		}
	}
	return ""
}

// editSettingsClients gives clients of an inbound other values of one string field, by the email they have there,
// and leaves the rest of its settings as they are.
func editSettingsClients(settings, field string, values map[string]string) (string, error) {
	if len(values) == 0 {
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
		value, wanted := values[client.Email]
		if !wanted {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return "", err
		}
		var err error
		if fields[field], err = json.Marshal(value); err != nil {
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
