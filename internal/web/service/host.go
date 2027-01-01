package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type HostService struct{}

// bareHostAddr drops the brackets of an IPv6 address, also those closed in front of its /prefix.
func bareHostAddr(addr string) string {
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		addr = addr[1 : len(addr)-1]
	}
	if inner, prefix, ok := strings.Cut(addr, "]/"); ok && strings.HasPrefix(inner, "[") {
		return inner[1:] + "/" + prefix
	}
	return addr
}

func formatHostAddr(addr string, port int) string {
	addr = bareHostAddr(addr)
	if port <= 0 {
		return addr
	}
	if strings.Contains(addr, ":") {
		return "[" + addr + "]:" + strconv.Itoa(port)
	}
	return addr + ":" + strconv.Itoa(port)
}

func newHostGroup(h *model.Host, groupId string) *entity.HostGroup {
	return &entity.HostGroup{
		GroupId:                groupId,
		InboundIds:             []int{},
		Hosts:                  []string{},
		SortOrder:              h.SortOrder,
		Remark:                 h.Remark,
		ServerDescription:      h.ServerDescription,
		IsDisabled:             h.IsDisabled,
		IsHidden:               h.IsHidden,
		Tags:                   h.Tags,
		Port:                   h.Port,
		Security:               h.Security,
		Sni:                    h.Sni,
		Snis:                   h.Snis,
		SniSharedRandom:        h.SniSharedRandom,
		HostHeader:             h.HostHeader,
		Path:                   h.Path,
		Alpn:                   h.Alpn,
		Fingerprint:            h.Fingerprint,
		CipherSuites:           h.CipherSuites,
		OverrideSniFromAddress: h.OverrideSniFromAddress,
		KeepSniBlank:           h.KeepSniBlank,
		PinnedPeerCertSha256:   h.PinnedPeerCertSha256,
		VerifyPeerCertByName:   h.VerifyPeerCertByName,
		AllowInsecure:          h.AllowInsecure,
		EchConfigList:          h.EchConfigList,
		MuxParams:              h.MuxParams,
		SockoptParams:          h.SockoptParams,
		FinalMask:              h.FinalMask,
		VlessRoute:             h.VlessRoute,
		ExcludeFromSubTypes:    h.ExcludeFromSubTypes,
		NodeGuids:              h.NodeGuids,
		MihomoIpVersion:        h.MihomoIpVersion,
		MihomoX25519:           h.MihomoX25519,
		ShuffleHost:            h.ShuffleHost,
		RandomCount:            h.RandomCount,
	}
}

func groupHosts(hosts []*model.Host) []*entity.HostGroup {
	groupsMap := make(map[string]*entity.HostGroup)
	mixedPorts := make(map[string]bool)
	var orderedGroupIds []string

	for _, h := range hosts {
		gId := h.GroupId
		if gId == "" {
			gId = "fallback_" + strconv.Itoa(h.Id)
		}

		g, exists := groupsMap[gId]
		if !exists {
			g = newHostGroup(h, gId)
			groupsMap[gId] = g
			orderedGroupIds = append(orderedGroupIds, gId)
		}

		if !slices.Contains(g.InboundIds, h.InboundId) {
			g.InboundIds = append(g.InboundIds, h.InboundId)
		}
		hostStr := formatHostAddr(h.Address, h.Port)
		if !slices.Contains(g.Hosts, hostStr) {
			g.Hosts = append(g.Hosts, hostStr)
		}
		g.Rows = append(g.Rows, entity.HostRowRef{Id: h.Id, InboundId: h.InboundId, Host: hostStr})
		if h.SortOrder < g.SortOrder {
			g.SortOrder = h.SortOrder
		}
		if h.RandomCount > g.RandomCount {
			g.RandomCount = h.RandomCount
		}
		if len(h.Snis) > 0 && len(g.Snis) == 0 {
			g.Snis = h.Snis
		}
		if h.SniSharedRandom {
			g.SniSharedRandom = true
		}
		if h.Port != g.Port {
			mixedPorts[gId] = true
		}
	}
	// Port fills in for an address that names none, so it can only be one they all have.
	for gId := range mixedPorts {
		groupsMap[gId].Port = 0
	}

	res := make([]*entity.HostGroup, 0, len(orderedGroupIds))
	for _, gId := range orderedGroupIds {
		res = append(res, groupsMap[gId])
	}

	sort.SliceStable(res, func(i, j int) bool {
		if res[i].SortOrder != res[j].SortOrder {
			return res[i].SortOrder < res[j].SortOrder
		}
		if res[i].Remark != res[j].Remark {
			return res[i].Remark < res[j].Remark
		}
		return res[i].GroupId < res[j].GroupId
	})

	return res
}

func buildHostRows(groupId string, req *entity.HostGroup) []*model.Host {
	snis := hostSniPool(req.Sni, req.Snis)
	primarySni := ""
	if len(snis) > 0 {
		primarySni = snis[0]
	}
	shared := req.SniSharedRandom && len(snis) > 1

	hostsToProcess := req.Hosts
	if len(hostsToProcess) == 0 {
		hostsToProcess = []string{""}
	}
	var rows []*model.Host
	type place struct {
		addr          string
		port, inbound int
	}
	seen := make(map[place]bool)
	for _, hostStr := range hostsToProcess {
		addr, port := parseHostAndPort(hostStr, req.Port)
		for _, inboundId := range req.InboundIds {
			at := place{addr, port, inboundId}
			if seen[at] {
				continue
			}
			seen[at] = true
			rows = append(rows, &model.Host{
				GroupId:                groupId,
				InboundId:              inboundId,
				SortOrder:              req.SortOrder,
				Remark:                 req.Remark,
				ServerDescription:      req.ServerDescription,
				IsDisabled:             req.IsDisabled,
				IsHidden:               req.IsHidden,
				Tags:                   req.Tags,
				Address:                addr,
				Port:                   port,
				Security:               req.Security,
				Sni:                    primarySni,
				Snis:                   snis,
				SniSharedRandom:        shared,
				HostHeader:             req.HostHeader,
				Path:                   req.Path,
				Alpn:                   req.Alpn,
				Fingerprint:            req.Fingerprint,
				CipherSuites:           req.CipherSuites,
				OverrideSniFromAddress: req.OverrideSniFromAddress,
				KeepSniBlank:           req.KeepSniBlank,
				PinnedPeerCertSha256:   req.PinnedPeerCertSha256,
				VerifyPeerCertByName:   req.VerifyPeerCertByName,
				AllowInsecure:          req.AllowInsecure,
				EchConfigList:          req.EchConfigList,
				MuxParams:              req.MuxParams,
				SockoptParams:          req.SockoptParams,
				FinalMask:              req.FinalMask,
				VlessRoute:             req.VlessRoute,
				ExcludeFromSubTypes:    req.ExcludeFromSubTypes,
				NodeGuids:              req.NodeGuids,
				MihomoIpVersion:        req.MihomoIpVersion,
				MihomoX25519:           req.MihomoX25519,
				ShuffleHost:            req.ShuffleHost,
				RandomCount:            clampRandomCount(req.RandomCount),
			})
		}
	}
	return rows
}

// A node's group is stored once per address and per adopted inbound, so the
// response cap does not bound the write: the group's size and a per-node row budget do.
const (
	maxAdoptedHostGroupBytes = 16 << 10
	maxAdoptedHostRows       = 2000
)

// adoptableHostGroups drops the node-reported groups too large to adopt.
func adoptableHostGroups(groups []*entity.HostGroup) []*entity.HostGroup {
	return slices.DeleteFunc(slices.Clone(groups), func(g *entity.HostGroup) bool {
		if g == nil {
			return true
		}
		stored := *g
		stored.Rows = nil
		wire, err := json.Marshal(stored)
		return err != nil || len(wire) > maxAdoptedHostGroupBytes
	})
}

// adoptedHostRowBudget is how many more host rows a node's inbounds may adopt.
func adoptedHostRowBudget(db *gorm.DB, nodeID int) (int, error) {
	var held int64
	err := db.Model(&model.Host{}).
		Where("inbound_id IN (?)", db.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).
		Count(&held).Error
	return max(maxAdoptedHostRows-int(held), 0), err
}

// adoptedGroupIds names the groups of a node here: their own ids, unique on the node alone, unless
// hosts of another inbound have one; then it is told apart by the node, for all of its inbounds.
func adoptedGroupIds(tx *gorm.DB, nodeID int, groups []*entity.HostGroup) (map[string]string, error) {
	here := make(map[string]string, len(groups))
	apart := make(map[string]string, len(groups))
	ids := make([]string, 0, 2*len(groups))
	for _, g := range groups {
		here[g.GroupId] = g.GroupId
		apart[g.GroupId] = fmt.Sprintf("%s-n%d", g.GroupId, nodeID)
		ids = append(ids, g.GroupId, apart[g.GroupId])
	}
	elsewhere := make(map[string]bool)
	ofNode := make(map[string]bool)
	for _, batch := range chunkStrings(ids, sqlInChunk) {
		var held []struct {
			GroupId string
			NodeId  *int
		}
		if err := tx.Table("hosts").Joins("JOIN inbounds ON inbounds.id = hosts.inbound_id").
			Where("hosts.group_id IN ?", batch).
			Distinct("hosts.group_id AS group_id", "inbounds.node_id AS node_id").Scan(&held).Error; err != nil {
			return nil, err
		}
		for _, h := range held {
			if h.NodeId != nil && *h.NodeId == nodeID {
				ofNode[h.GroupId] = true
			} else {
				elsewhere[h.GroupId] = true
			}
		}
	}
	for id, name := range apart {
		if elsewhere[id] || ofNode[name] {
			here[id] = name
		}
	}
	return here, nil
}

// adoptedHostRows projects a node's host groups onto a freshly adopted central
// inbound, building at most budget rows; it also returns how many groups that left out.
func adoptedHostRows(groups []*entity.HostGroup, groupIds map[string]string, nodeInboundId, centralInboundId, budget int) ([]*model.Host, int) {
	var rows []*model.Host
	skipped := 0
	for _, g := range groups {
		if g == nil || !slices.Contains(g.InboundIds, nodeInboundId) {
			continue
		}
		if len(rows)+max(len(g.Hosts), 1) > budget {
			skipped++
			continue
		}
		scoped := *g
		scoped.InboundIds = []int{centralInboundId}
		scoped.Port = 0 // each address names its port; older nodes report the first one's for the group
		rows = append(rows, buildHostRows(groupIds[g.GroupId], &scoped)...)
	}
	return rows, skipped
}

// adoptedHostIds tells which of rows, created for centralInboundId, stands for which host row of the node.
func adoptedHostIds(groups []*entity.HostGroup, groupIds map[string]string, nodeInboundId int, rows []*model.Host, into map[int]int) {
	type place struct {
		group, addr string
		port        int
	}
	created := make(map[place]int, len(rows))
	for _, row := range rows {
		created[place{row.GroupId, row.Address, row.Port}] = row.Id
	}
	for _, g := range groups {
		for _, there := range g.Rows {
			addr, port := parseHostAndPort(there.Host, 0)
			if id, ok := created[place{groupIds[g.GroupId], addr, port}]; ok && there.InboundId == nodeInboundId {
				into[there.Id] = id
			}
		}
	}
}

// bindAdoptedHosts binds the clients of an adopted inbound to the rows their host rules on the node became here.
func bindAdoptedHosts(tx *gorm.DB, clients []model.Client, rules map[string][]int, hostIds map[int]int) error {
	if len(rules) == 0 || len(hostIds) == 0 {
		return nil
	}
	for i := range clients {
		var here []int
		for _, id := range rules[clients[i].Email] {
			if row, ok := hostIds[id]; ok {
				here = append(here, row)
			}
		}
		if len(here) == 0 {
			continue
		}
		var record model.ClientRecord
		if err := tx.Select("id", "client_host_rule_ids").Where("email = ?", clients[i].Email).Take(&record).Error; err != nil {
			return err
		}
		bound := model.NormalizeClientHostRuleIds(append(record.ClientHostRuleIds, here...))
		if err := tx.Model(&model.ClientRecord{}).Where("id = ?", record.Id).
			UpdateColumn("client_host_rule_ids", model.EncodeClientHostRuleIds(bound)).Error; err != nil {
			return err
		}
	}
	return nil
}

func validateInboundsExist(tx *gorm.DB, inboundIds []int) error {
	for _, inboundId := range inboundIds {
		var count int64
		if err := tx.Model(&model.Inbound{}).Where("id = ?", inboundId).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return common.NewError("inbound not found")
		}
	}
	return nil
}

func (s *HostService) GetHosts() ([]*entity.HostGroup, error) {
	var hosts []*model.Host
	err := database.GetDB().Order("inbound_id asc, sort_order asc, id asc").Find(&hosts).Error
	if err != nil {
		return nil, err
	}
	return groupHosts(hosts), nil
}

// GetRawHosts returns every host row with its numeric id, so callers that
// bind by host id (per-client host rule overrides) can list candidates.
func (s *HostService) GetRawHosts() ([]*model.Host, error) {
	var hosts []*model.Host
	err := database.GetDB().Order("sort_order asc, id asc").Find(&hosts).Error
	if err != nil {
		return nil, err
	}
	return hosts, nil
}

func (s *HostService) GetHostsByInbound(inboundId int) ([]*entity.HostGroup, error) {
	var groupIds []string
	if err := database.GetDB().Model(&model.Host{}).Where("inbound_id = ?", inboundId).Distinct().Pluck("group_id", &groupIds).Error; err != nil {
		return nil, err
	}
	if len(groupIds) == 0 {
		return []*entity.HostGroup{}, nil
	}
	var hosts []*model.Host
	if err := database.GetDB().Where("group_id IN ?", groupIds).Order("sort_order asc, id asc").Find(&hosts).Error; err != nil {
		return nil, err
	}
	return groupHosts(hosts), nil
}

func (s *HostService) GetHostGroup(groupId string) (*entity.HostGroup, error) {
	var hosts []*model.Host
	err := database.GetDB().Where("group_id = ?", groupId).Order("sort_order asc, id asc").Find(&hosts).Error
	if err != nil {
		return nil, err
	}
	if len(hosts) == 0 {
		return nil, errHostNotFound
	}
	grouped := groupHosts(hosts)
	if len(grouped) == 0 {
		return nil, errHostNotFound
	}
	return grouped[0], nil
}

func validateHostGroup(req *entity.HostGroup) error {
	if route := strings.TrimSpace(req.VlessRoute); route != "" {
		if _, err := strconv.ParseUint(route, 10, 16); err != nil {
			return errors.New("vlessRoute must be a number from 0 to 65535")
		}
	}
	return validateFinalMaskJSONSalamander(req.FinalMask)
}

func (s *HostService) AddHostGroup(req *entity.HostGroup) ([]*model.Host, error) {
	groupId := req.GroupId
	if groupId == "" {
		groupId = random.NumLower(16)
	}
	if err := validateHostGroup(req); err != nil {
		return nil, err
	}
	created := buildHostRows(groupId, req)

	err := database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := validateInboundsExist(tx, req.InboundIds); err != nil {
			return err
		}
		var taken int64
		if err := tx.Model(&model.Host{}).Where("group_id = ?", groupId).Count(&taken).Error; err != nil {
			return err
		}
		if taken > 0 {
			return common.NewError("host group already exists")
		}
		if req.SortOrder == 0 {
			var last int
			if err := tx.Model(&model.Host{}).Select("COALESCE(MAX(sort_order), 0)").Scan(&last).Error; err != nil {
				return err
			}
			if last > 0 {
				for _, h := range created {
					h.SortOrder = last + 1
				}
			}
		}
		if len(created) > 0 {
			return tx.Create(&created).Error
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (s *HostService) UpdateHostGroup(groupId string, req *entity.HostGroup) ([]*model.Host, error) {
	if err := validateHostGroup(req); err != nil {
		return nil, err
	}
	desired := buildHostRows(groupId, req)

	err := database.GetDB().Transaction(func(tx *gorm.DB) error {
		var existing []*model.Host
		if err := tx.Where("group_id = ?", groupId).Order("id asc").Find(&existing).Error; err != nil {
			return err
		}
		if len(existing) == 0 {
			return errHostNotFound
		}
		if err := validateInboundsExist(tx, req.InboundIds); err != nil {
			return err
		}
		// Exact (inbound, address, port) matches reuse ids so edits keep bindings; a second pass pairs
		// same-inbound leftovers with edits, and rows still unclaimed are deleted.
		type hostKey struct {
			inbound int
			addr    string
			port    int
		}
		byKey := make(map[hostKey][]*model.Host)
		for _, h := range existing {
			k := hostKey{h.InboundId, bareHostAddr(h.Address), h.Port}
			byKey[k] = append(byKey[k], h)
		}
		var toInsert, toUpdate []*model.Host
		var unmatched []*model.Host
		matched := make(map[int]struct{}, len(desired))
		for _, d := range desired {
			k := hostKey{d.InboundId, d.Address, d.Port}
			if q := byKey[k]; len(q) > 0 {
				d.Id = q[0].Id
				d.CreatedAt = q[0].CreatedAt
				byKey[k] = q[1:]
				toUpdate = append(toUpdate, d)
				matched[d.Id] = struct{}{}
			} else {
				unmatched = append(unmatched, d)
			}
		}
		leftovers := make(map[int][]*model.Host)
		for _, h := range existing {
			if _, ok := matched[h.Id]; !ok {
				leftovers[h.InboundId] = append(leftovers[h.InboundId], h)
			}
		}
		for _, d := range unmatched {
			if q := leftovers[d.InboundId]; len(q) > 0 {
				d.Id = q[0].Id
				d.CreatedAt = q[0].CreatedAt
				leftovers[d.InboundId] = q[1:]
				toUpdate = append(toUpdate, d)
				matched[d.Id] = struct{}{}
			} else {
				toInsert = append(toInsert, d)
			}
		}
		var toDelete []int
		for _, h := range existing {
			if _, ok := matched[h.Id]; !ok {
				toDelete = append(toDelete, h.Id)
			}
		}
		if len(toDelete) > 0 {
			if _, err := database.DeleteHosts(tx, "id IN ?", toDelete); err != nil {
				return err
			}
		}
		for _, u := range toUpdate {
			if err := tx.Save(u).Error; err != nil {
				return err
			}
		}
		if len(toInsert) > 0 {
			if err := tx.Create(&toInsert).Error; err != nil {
				return err
			}
		}
		return database.PruneHostGroupClientGroupsTx(tx)
	})
	if err != nil {
		return nil, err
	}
	return desired, nil
}

// MoveInboundSni follows a REALITY inbound to a new SNI: a Host's own SNI overrides serverNames in
// links. The other inbounds of a shared group keep their target, so this one's rows leave it.
func (s *HostService) MoveInboundSni(inboundId int, oldNames []string, newSni string) error {
	move := func(sni string) string {
		if slices.Contains(oldNames, sni) {
			return newSni
		}
		return sni
	}
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		var rows []*model.Host
		if err := tx.Where("inbound_id = ? AND security IN ?", inboundId, []string{"", "same", "reality"}).Find(&rows).Error; err != nil {
			return err
		}
		ownGroup := make(map[string]string)
		for _, h := range rows {
			sni := move(h.Sni)
			pool := make([]string, 0, len(h.Snis))
			for _, name := range h.Snis {
				pool = append(pool, move(name))
			}
			pool = cleanSnis(pool)
			if sni == h.Sni && slices.Equal(pool, h.Snis) {
				continue
			}
			if _, ok := ownGroup[h.GroupId]; !ok {
				own, err := groupOfInboundAlone(tx, h.GroupId, inboundId)
				if err != nil {
					return err
				}
				ownGroup[h.GroupId] = own
			}
			h.Sni, h.Snis, h.GroupId = sni, pool, ownGroup[h.GroupId]
			if err := tx.Save(h).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// groupOfInboundAlone returns the id the rows of one inbound in a host group take when they alone
// change: the group's own when no other inbound is in it, else a new one bound to the same clients.
func groupOfInboundAlone(tx *gorm.DB, groupId string, inboundId int) (string, error) {
	var others int64
	if err := tx.Model(&model.Host{}).Where("group_id = ? AND inbound_id <> ?", groupId, inboundId).Count(&others).Error; err != nil {
		return "", err
	}
	if others == 0 {
		return groupId, nil
	}
	var bound []model.HostGroupClientGroup
	if err := tx.Where("host_group_id = ?", groupId).Find(&bound).Error; err != nil {
		return "", err
	}
	own := random.NumLower(16)
	if len(bound) == 0 {
		return own, nil
	}
	for i := range bound {
		bound[i].HostGroupId = own
	}
	return own, tx.Create(&bound).Error
}

var errHostNotFound = errors.New("host not found")

func (s *HostService) DeleteHostGroup(groupId string) error {
	return s.DeleteHostsGroup([]string{groupId})
}

func (s *HostService) SetHostGroupEnable(groupId string, enable bool) error {
	return s.SetHostsGroupEnable([]string{groupId}, enable)
}

func (s *HostService) SetHostsGroupEnable(groupIds []string, enable bool) error {
	if len(groupIds) == 0 {
		return nil
	}
	changed := database.GetDB().Model(&model.Host{}).Where("group_id IN ?", groupIds).Update("is_disabled", !enable)
	if changed.Error == nil && changed.RowsAffected == 0 {
		return errHostNotFound
	}
	return changed.Error
}

func (s *HostService) DeleteHostsGroup(groupIds []string) error {
	if len(groupIds) == 0 {
		return nil
	}
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("host_group_id IN ?", groupIds).
			Delete(&model.HostGroupClientGroup{}).Error; err != nil {
			return err
		}
		deleted, err := database.DeleteHosts(tx, "group_id IN ?", groupIds)
		if err == nil && deleted == 0 {
			return errHostNotFound
		}
		return err
	})
}

func (s *HostService) ReorderHostGroups(groupIds []string) error {
	if len(groupIds) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(groupIds))
	for _, id := range groupIds {
		if id == "" || seen[id] {
			return common.NewError("host group IDs must be nonempty and unique")
		}
		seen[id] = true
	}
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		var rows []*model.Host
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Order("id ASC").Find(&rows).Error; err != nil {
			return err
		}
		groups := groupHosts(rows)
		known := make(map[string]bool, len(groups))
		ordered := append([]string(nil), groupIds...)
		for _, group := range groups {
			known[group.GroupId] = true
			if !seen[group.GroupId] {
				ordered = append(ordered, group.GroupId)
			}
		}
		for _, id := range groupIds {
			if !known[id] {
				return common.NewError("host group not found")
			}
		}
		for i, groupId := range ordered {
			if err := tx.Model(&model.Host{}).Where("group_id = ?", groupId).Update("sort_order", i).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *HostService) GetAllTags() ([]string, error) {
	var hosts []*model.Host
	err := database.GetDB().Find(&hosts).Error
	if err != nil {
		return nil, err
	}
	set := make(map[string]struct{})
	for _, h := range hosts {
		for _, tag := range h.Tags {
			if tag != "" {
				set[tag] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(set))
	for tag := range set {
		out = append(out, tag)
	}
	sort.Strings(out)
	return out, nil
}

func parseHostAndPort(hostStr string, defaultPort int) (string, int) {
	hostStr = strings.TrimSpace(hostStr)
	if hostStr == "" {
		return "", defaultPort
	}
	if strings.Count(hostStr, ":") > 1 && !strings.Contains(hostStr, "[") {
		return hostStr, defaultPort
	}
	lastColon := strings.LastIndex(hostStr, ":")
	if lastColon != -1 && lastColon < len(hostStr)-1 {
		pStr := hostStr[lastColon+1:]
		if p, err := strconv.Atoi(pStr); err == nil && p >= 0 && p <= 65535 {
			return bareHostAddr(hostStr[:lastColon]), p
		}
	}
	return bareHostAddr(hostStr), defaultPort
}

func clampRandomCount(n int) int {
	if n <= 0 {
		return 1
	}
	if n > 100 {
		return 100
	}
	return n
}

// hostSniPool is the group's SNI pool, primary first: an sni outside the pool (a caller that only
// knows the single field) becomes the primary, replacing a one-entry pool.
func hostSniPool(sni string, pool []string) []string {
	snis := cleanSnis(pool)
	sni = strings.TrimSpace(sni)
	switch {
	case sni == "" || (len(snis) > 0 && snis[0] == sni):
		return snis
	case len(snis) <= 1:
		return []string{sni}
	}
	return append([]string{sni}, slices.DeleteFunc(snis, func(s string) bool { return s == sni })...)
}

func cleanSnis(snis []string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, s := range snis {
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			if _, exists := seen[trimmed]; !exists {
				seen[trimmed] = struct{}{}
				out = append(out, trimmed)
			}
		}
	}
	return out
}
