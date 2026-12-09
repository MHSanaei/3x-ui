package service

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

type fencedUsageMembership struct {
	InboundID                                                           int
	CreatedAt                                                           int64
	Email, UUID, Password, Auth, Secret, PublicKey, PreSharedKey, SubID string
}

func (m fencedUsageMembership) matches(client model.Client) bool {
	return m.Email != "" && m.Email == client.Email && m.UUID == client.ID && len(client.WireguardDevices) == 0 &&
		(m.CreatedAt == 0 || client.CreatedAt == 0 || m.CreatedAt == client.CreatedAt) &&
		m.Password == client.Password && m.Auth == client.Auth && m.Secret == client.Secret &&
		m.PublicKey == client.PublicKey && m.PreSharedKey == client.PreSharedKey && m.SubID == client.SubID
}

// mergeFencedNodeUsage applies only the cumulative counters of clients whose
// binding is still present on both sides. It leaves the client roster,
// lifecycle, baseline cleanup and online state to authoritative snapshots.
func mergeFencedNodeUsage(ctx context.Context, db *gorm.DB, node *model.Node, snap *runtime.TrafficSnapshot, authority *NodeSnapshotAuthority) error {
	var options []*sql.TxOptions
	if db.Name() == database.DialectPostgres {
		options = append(options, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	}
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := database.LockPostgresWriter(tx); err != nil {
			return err
		}
		if authority.generation != database.ConnectionGeneration() {
			return ErrDatabaseRestoring
		}
		fences, err := readNodeMoveFences(tx, node.Id)
		if err != nil {
			return err
		}
		moving, err := fences.clientEmails(tx)
		if err != nil {
			return err
		}
		remoteByInbound, err := fencedUsageInbounds(tx, node.Id, snap, fences)
		if err != nil {
			return err
		}
		if len(remoteByInbound) == 0 {
			_, err := loadLockedNodeScope(tx, node)
			return err
		}
		var rows []fencedUsageMembership
		if err := tx.Table("client_inbounds ci").
			Select("ci.inbound_id, c.email, c.uuid, c.password, c.auth, c.secret, c.wg_public_key AS public_key, c.wg_pre_shared_key AS pre_shared_key, c.sub_id, c.created_at").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Joins("JOIN client_traffics ct ON ct.email = c.email").
			Where("ci.inbound_id IN ?", slices.Sorted(maps.Keys(remoteByInbound))).
			Where("NOT EXISTS (SELECT 1 FROM node_pending_resets nr WHERE nr.node_id = ? AND nr.email = c.email)", node.Id).
			Where("NOT EXISTS (SELECT 1 FROM node_pending_client_deletes nd WHERE nd.node_id = ? AND nd.email = c.email)", node.Id).
			Scan(&rows).Error; err != nil {
			return err
		}
		members := make(map[int]map[string]fencedUsageMembership, len(remoteByInbound))
		for _, row := range rows {
			if _, protected := moving[strings.ToLower(row.Email)]; protected {
				continue
			}
			if members[row.InboundID] == nil {
				members[row.InboundID] = make(map[string]fencedUsageMembership)
			}
			members[row.InboundID][row.Email] = row
		}
		counters := make(map[string]nodeTrafficCounter)
		for masterID, remote := range remoteByInbound {
			configured, err := ParseInboundSettingsClients(remote.Settings)
			if err != nil {
				continue
			}
			accepted := make(map[string]bool, len(configured))
			for _, client := range configured {
				accepted[client.Email] = members[masterID][client.Email].matches(client)
			}
			for _, stat := range remote.ClientStats {
				if accepted[stat.Email] && stat.Up >= 0 && stat.Down >= 0 {
					prior := counters[stat.Email]
					counters[stat.Email] = nodeTrafficCounter{Up: max(prior.Up, stat.Up), Down: max(prior.Down, stat.Down)}
				}
			}
		}
		var baselines []model.NodeClientTraffic
		if err := tx.Where("node_id = ?", node.Id).Order("email").Find(&baselines).Error; err != nil {
			return err
		}
		changes := make(map[string]model.NodeClientTraffic)
		now := time.Now().UnixMilli()
		for _, base := range baselines {
			counter, ok := counters[base.Email]
			if !ok {
				continue
			}
			delete(counters, base.Email)
			if base.Up == counter.Up && base.Down == counter.Down {
				continue
			}
			write := nodeClientTrafficWrite{
				stats: xray.ClientTraffic{Email: base.Email}, frozen: true,
				deltaUp: max(0, counter.Up-base.Up), deltaDown: max(0, counter.Down-base.Down),
			}
			if err := write.apply(tx, now); err != nil {
				return err
			}
			base.DippedWhileFrozen = base.DippedWhileFrozen || counter.Up < base.Up || counter.Down < base.Down
			base.Up, base.Down = counter.Up, counter.Down
			changes[base.Email] = base
		}
		// A reset clears the baseline. Restore it for clients whose binding
		// was verified on both panels, without charging the first sample.
		for email, counter := range counters {
			changes[email] = model.NodeClientTraffic{NodeId: node.Id, Email: email, Up: counter.Up, Down: counter.Down}
		}
		if err := upsertNodeBaselines(tx, changes); err != nil {
			return err
		}
		_, err = loadLockedNodeScope(tx, node)
		return err
	}, options...)
	if db.Name() == database.DialectPostgres && isNodeSerializationFailure(err) {
		return &nodeAccountingConflict{cause: err}
	}
	return err
}

func fencedUsageInbounds(tx *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot, fences nodeMoveFences) (map[int]*model.Inbound, error) {
	var inbounds []model.Inbound
	if err := tx.Select("id", "tag", "port", "protocol", "listen", "origin_node_guid").
		Where("node_id = ?", nodeID).Find(&inbounds).Error; err != nil {
		return nil, err
	}
	prefix := nodeTagPrefix(&nodeID)
	byTag := make(map[string]*model.Inbound, len(inbounds))
	byListener := make(map[nodeMoveListener][]*model.Inbound, len(inbounds))
	for i := range inbounds {
		ib := &inbounds[i]
		if !fences.protectsInbound(ib) {
			byTag[ib.Tag] = ib
			key := nodeMoveListener{ib.Port, ib.Protocol, strings.TrimSpace(ib.Listen)}
			byListener[key] = append(byListener[key], ib)
		}
	}
	matches := make(map[int]*model.Inbound)
	ambiguous := make(map[int]bool)
	for _, remote := range snap.Inbounds {
		if remote == nil || fences.protects(remote.Tag, remote.Port, remote.Protocol, remote.Listen) {
			continue
		}
		master := byTag[remote.Tag]
		if master == nil {
			if stripped, ok := strings.CutPrefix(remote.Tag, prefix); ok {
				master = byTag[stripped]
			} else {
				master = byTag[prefix+remote.Tag]
			}
		}
		if master == nil && slices.Contains(snap.ManagedAliases, remote.Tag) {
			key := nodeMoveListener{remote.Port, remote.Protocol, strings.TrimSpace(remote.Listen)}
			if candidates := byListener[key]; len(candidates) == 1 {
				master = candidates[0]
			}
		}
		if master == nil || master.Port != remote.Port || master.Protocol != remote.Protocol ||
			strings.TrimSpace(master.Listen) != strings.TrimSpace(remote.Listen) ||
			(remote.OriginNodeGuid != "" && master.OriginNodeGuid != "" && remote.OriginNodeGuid != master.OriginNodeGuid) {
			continue
		}
		ambiguous[master.Id] = ambiguous[master.Id] || matches[master.Id] != nil
		matches[master.Id] = remote
	}
	for id, duplicate := range ambiguous {
		if duplicate {
			delete(matches, id)
		}
	}
	return matches, nil
}
