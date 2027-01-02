// Package service provides business logic services for the 3x-ui web panel,
// including inbound/outbound management, user administration, settings, and Xray integration.
package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/amneziawgnet"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/mtproto"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type InboundService struct {
	snapshotMerges  map[int]*nodeMergeCache
	clientService   ClientService
	fallbackService FallbackService
	// FromNodeSync marks a master push: the row was validated where the operator
	// acted, and a node that refuses it only falls out of sync.
	FromNodeSync bool
	// ClearIncompatibleFallbacks is set when the operator explicitly removed the
	// managed fallback rows while changing the inbound to an incompatible configuration.
	ClearIncompatibleFallbacks bool
	// MasterGuid identifies the pushing master panel when FromNodeSync is true.
	MasterGuid string
	// NamesSwitches is a push that says which switches by this panel's own admin it knows of.
	NamesSwitches bool
	// WriteOrigin specifies who initiated an inbound write for provenance transitions.
	WriteOrigin ClientWriteOrigin
	// ArmRestart, when set by an HTTP handler, arms pending Xray restart before a pending receipt releases waiters.
	ArmRestart func()
}

// Virtual daemon lifecycle hooks, overridable by tests.
var (
	virtualTunnelValidateInbound  = virtualtunnel.ValidateInbound
	virtualTunnelPrepareInbound   = virtualtunnel.PrepareInbound
	virtualTunnelStartInbound     = virtualtunnel.StartInbound
	virtualTunnelStopInbound      = virtualtunnel.StopInbound
	virtualTunnelCleanupInbound   = virtualtunnel.CleanupInbound
	virtualTunnelReconcileInbound = virtualtunnel.ReconcileInbound
)

func (s *InboundService) clientSyncService() *ClientService {
	cs := s.clientService
	cs.FromNodeSync = s.FromNodeSync
	cs.MasterGuid = s.MasterGuid
	cs.WriteOrigin = s.WriteOrigin
	return &cs
}

func normalizeTrafficResetDay(day int) int {
	if day < 1 {
		return 1
	}
	return min(day, 31)
}

func normalizeInboundShareAddrStrategy(strategy string) string {
	strategy = strings.TrimSpace(strategy)
	switch strategy {
	case "listen", "custom":
		return strategy
	default:
		return "node"
	}
}

// listOrder returns the configured inbound list order, falling back to id
// order when the setting is unreadable so listing can never fail on it.
func (s *InboundService) listOrder() string {
	mode, err := (&SettingService{}).GetInboundListOrder()
	if err != nil {
		return "id"
	}
	return mode
}

// inboundListOrderSQL maps an order mode to a whitelisted ORDER BY clause;
// table prefixes columns for the joined options query.
func inboundListOrderSQL(mode, table string) string {
	prefix := ""
	if table != "" {
		prefix = table + "."
	}
	switch mode {
	case "remark":
		return prefix + "remark ASC, " + prefix + "id ASC"
	case "port":
		return prefix + "port ASC, " + prefix + "id ASC"
	case "protocol":
		return prefix + "protocol ASC, " + prefix + "id ASC"
	case "subSortIndex":
		return "COALESCE(" + prefix + "sub_sort_index, 1) ASC, " + prefix + "id ASC"
	default:
		return prefix + "id ASC"
	}
}

func normalizeInboundShareAddress(inbound *model.Inbound) {
	if inbound == nil {
		return
	}
	if inbound.Protocol == model.MTProto {
		inbound.ShareAddrStrategy = "listen"
		inbound.ShareAddr = ""
		return
	}
	inbound.ShareAddrStrategy = normalizeInboundShareAddrStrategy(inbound.ShareAddrStrategy)
	if addr, err := normalizeInboundShareHost(inbound.ShareAddr); err == nil {
		inbound.ShareAddr = addr
	} else {
		inbound.ShareAddr = strings.TrimSpace(inbound.ShareAddr)
	}
}

func normalizeInboundShareAddressStrict(inbound *model.Inbound) error {
	if inbound == nil {
		return nil
	}
	if inbound.Protocol == model.MTProto {
		inbound.ShareAddrStrategy = "listen"
		inbound.ShareAddr = ""
		return nil
	}
	inbound.ShareAddrStrategy = normalizeInboundShareAddrStrategy(inbound.ShareAddrStrategy)
	addr, err := normalizeInboundShareHost(inbound.ShareAddr)
	if err != nil {
		return common.NewError("shareAddr must be a host or IP without scheme or port")
	}
	inbound.ShareAddr = addr
	return nil
}

func normalizeInboundShareHost(raw string) (string, error) {
	addr := strings.TrimSpace(raw)
	if addr == "" {
		return "", nil
	}
	if strings.Contains(addr, "://") || strings.HasPrefix(addr, "//") || strings.ContainsAny(addr, "/?#@") {
		return "", fmt.Errorf("invalid share address %q", raw)
	}
	if strings.HasPrefix(addr, "[") {
		if !strings.HasSuffix(addr, "]") {
			return "", fmt.Errorf("invalid IPv6 host %q", raw)
		}
		ip := net.ParseIP(addr[1 : len(addr)-1])
		if ip == nil || ip.To4() != nil {
			return "", fmt.Errorf("invalid IPv6 host %q", raw)
		}
		return "[" + ip.String() + "]", nil
	}
	if strings.Contains(addr, ":") {
		if _, _, err := net.SplitHostPort(addr); err == nil {
			return "", fmt.Errorf("share address must not include port")
		}
		ip := net.ParseIP(addr)
		if ip == nil || ip.To4() != nil {
			return "", fmt.Errorf("invalid IPv6 host %q", raw)
		}
		return "[" + ip.String() + "]", nil
	}
	host, err := netsafe.NormalizeHost(addr)
	if err != nil {
		return "", err
	}
	return host, nil
}

func legacyMtprotoShareAddr(inbound *model.Inbound) string {
	if inbound == nil || inbound.Protocol != model.MTProto || strings.TrimSpace(inbound.ShareAddrStrategy) != "custom" {
		return ""
	}
	addr, err := normalizeInboundShareHost(inbound.ShareAddr)
	if err != nil {
		return ""
	}
	return addr
}

func normalizeInboundShareAddressColumns(tx *gorm.DB) error {
	if tx == nil || !tx.Migrator().HasColumn(&model.Inbound{}, "share_addr_strategy") {
		return nil
	}

	strategyExpr := `CASE TRIM(COALESCE(share_addr_strategy, '')) WHEN 'listen' THEN 'listen' WHEN 'custom' THEN 'custom' ELSE 'node' END`
	if err := tx.Exec(`UPDATE inbounds SET share_addr_strategy = ` + strategyExpr + ` WHERE share_addr_strategy IS NULL OR share_addr_strategy <> ` + strategyExpr).Error; err != nil {
		return err
	}
	hasShareAddr := tx.Migrator().HasColumn(&model.Inbound{}, "share_addr")
	if hasShareAddr {
		if err := tx.Exec(`UPDATE inbounds SET share_addr = TRIM(share_addr) WHERE share_addr IS NOT NULL AND share_addr <> TRIM(share_addr)`).Error; err != nil {
			return err
		}
	}
	if !hasShareAddr {
		return nil
	}
	var rows []struct {
		Id                int
		ShareAddrStrategy string
		ShareAddr         string
	}
	if err := tx.Model(&model.Inbound{}).Select("id", "share_addr_strategy", "share_addr").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		strategy := normalizeInboundShareAddrStrategy(row.ShareAddrStrategy)
		addr, addrErr := normalizeInboundShareHost(row.ShareAddr)
		if addrErr != nil {
			strategy = "node"
			addr = ""
		}
		updates := map[string]any{}
		if strategy != row.ShareAddrStrategy {
			updates["share_addr_strategy"] = strategy
		}
		if addr != row.ShareAddr {
			updates["share_addr"] = addr
		}
		if len(updates) > 0 {
			if err := tx.Model(&model.Inbound{}).Where("id = ?", row.Id).Updates(updates).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// GetInbounds retrieves all inbounds for a specific user with client stats.
func (s *InboundService) GetInbounds(userId int) ([]*model.Inbound, error) {
	inbounds, err := s.getInboundsFromDB(database.GetDB(), userId)
	if err != nil {
		return nil, err
	}
	if err := nameInboundServers(database.GetDB(), s.panelGuid(), inbounds...); err != nil {
		return nil, err
	}
	return inbounds, nil
}

// InboundClientStatsOverLimit probes direct stats and eligible sibling counters
// without fetching inbound settings or materializing stats.
func (s *InboundService) InboundClientStatsOverLimit(userID, limit int) (bool, error) {
	var count int
	// Exact email matches include every row eligible for backfill. Case folding
	// can only reduce the number actually appended by backfillClientStats.
	err := database.GetDB().Raw(`
		SELECT COUNT(*) FROM (
			SELECT 1
			FROM inbounds AS ib
			JOIN client_traffics AS stats ON stats.inbound_id = ib.id
			WHERE ib.user_id = ?
			UNION ALL
			SELECT 1
			FROM inbounds AS ib
			JOIN client_inbounds AS link ON link.inbound_id = ib.id
			JOIN clients AS client ON client.id = link.client_id
			JOIN client_traffics AS stats ON stats.email = client.email
			WHERE ib.user_id = ? AND client.email <> ''
				AND (stats.inbound_id <> ib.id OR stats.inbound_id IS NULL)
			LIMIT ?
		) AS candidate_stats
	`, userID, userID, limit+1).Row().Scan(&count)
	return count > limit, err
}

func (s *InboundService) getInboundsFromDB(db *gorm.DB, userId int) ([]*model.Inbound, error) {
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Where("user_id = ?", userId).
		Order(inboundListOrderSQL(s.listOrder(), "")).Find(&inbounds).Error
	if err == nil {
		err = attachClientStats(db, inbounds)
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	s.enrichClientStats(db, inbounds)
	s.annotateFallbackParents(db, inbounds)
	return inbounds, nil
}

// GetInboundsSlim returns the same list of inbounds as GetInbounds but
// strips every per-client field other than email / enable / comment from
// settings.clients and skips UUID/SubId enrichment on ClientStats. The
// inbounds page only needs those three to roll up client counts and
// render badges, so this trims tens of bytes per client (UUID, password,
// flow, security, totalGB, expiryTime, limitIp, tgId, ...) which adds
// up fast on installs with thousands of clients.
//
// Full client data is still available through GET /panel/api/inbounds/get/:id
// for the edit/info/qr/export/clone flows that need it.
func (s *InboundService) GetInboundsSlim(userId int) ([]*model.Inbound, error) {
	db := database.GetDB()
	inbounds, err := loadSlimInboundRows(context.Background(), db, userId, inboundListOrderSQL(s.listOrder(), ""))
	if err == nil {
		err = attachClientStats(db, inbounds)
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	s.annotateFallbackParents(db, inbounds)
	if err := nameInboundServers(db, s.panelGuid(), inbounds...); err != nil {
		return nil, err
	}
	// Top up stats rows owned by sibling inbounds (multi-attached clients)
	// so the list's depleted/expiring badges see every client; the UUID/SubId
	// enrichment stays skipped.
	s.backfillClientStats(db, inbounds)
	// Slim feeds the panel UI only (masters poll the full list), so the badge
	// math may see the cross-panel totals a master pushed.
	s.overlayInboundsClientStats(db, inbounds)
	if attachErr := attachVirtualInboundClientSettings(db, inbounds); attachErr != nil {
		return nil, attachErr
	}
	return inbounds, nil
}

// slimSettingsClients rewrites the inbound settings JSON so settings.clients[]
// keeps only the fields the list view actually reads. Returns the input
// unchanged when the JSON can't be parsed or has no clients array.
func slimSettingsClients(settings string) string {
	if settings == "" {
		return settings
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(settings), &raw); err != nil {
		return settings
	}
	clients, ok := raw["clients"].([]any)
	if !ok || len(clients) == 0 {
		return settings
	}
	slim := make([]any, 0, len(clients))
	for _, entry := range clients {
		c, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		row := make(map[string]any, 3)
		if v, ok := c["email"]; ok {
			row["email"] = v
		}
		if v, ok := c["enable"]; ok {
			row["enable"] = v
		}
		if v, ok := c["comment"]; ok && v != "" {
			row["comment"] = v
		}
		slim = append(slim, row)
	}
	raw["clients"] = slim
	out, err := json.Marshal(raw)
	if err != nil {
		return settings
	}
	return string(out)
}

// annotateFallbackParents fills FallbackParent on each inbound that is
// the child side of a fallback rule. One DB round-trip serves the full
// list — the frontend needs this to rewrite the child's client-share
// link so it points at the master's reachable endpoint.
func (s *InboundService) annotateFallbackParents(db *gorm.DB, inbounds []*model.Inbound) {
	if len(inbounds) == 0 {
		return
	}
	childIds := make([]int, 0, len(inbounds))
	for _, ib := range inbounds {
		childIds = append(childIds, ib.Id)
	}
	var rows []model.InboundFallback
	if err := db.Where("child_id IN ?", childIds).
		Order("sort_order ASC, id ASC").
		Find(&rows).Error; err != nil {
		return
	}
	first := make(map[int]model.InboundFallback, len(rows))
	for _, r := range rows {
		if _, ok := first[r.ChildId]; !ok {
			first[r.ChildId] = r
		}
	}
	for _, ib := range inbounds {
		if r, ok := first[ib.Id]; ok {
			ib.FallbackParent = &model.FallbackParentInfo{
				MasterId: r.MasterId,
				Path:     r.Path,
			}
		}
	}
}

type InboundOption struct {
	Id             int    `json:"id" example:"1"`
	Remark         string `json:"remark" example:"VLESS-443"`
	Tag            string `json:"tag" example:"in-443-tcp"`
	Protocol       string `json:"protocol" example:"vless"`
	Port           int    `json:"port" example:"443"`
	Enable         bool   `json:"enable" example:"true"`
	Network        string `json:"network,omitempty"`
	Security       string `json:"security,omitempty"`
	TlsFlowCapable bool   `json:"tlsFlowCapable" example:"true"`
	SsMethod       string `json:"ssMethod"`
	WgPublicKey    string `json:"wgPublicKey,omitempty"`
	WgMtu          int    `json:"wgMtu,omitempty"`
	WgDns          string `json:"wgDns,omitempty"`
	// WgClientAllowedIPs is the exported .conf's [Peer] AllowedIPs (#7343).
	WgClientAllowedIPs string `json:"wgClientAllowedIPs,omitempty"`
	MtprotoDomain      string `json:"mtprotoDomain,omitempty"`
	// AwgServer carries the full AmneziaWG server block (keys, subnet,
	// obfuscation params) so the clients page can render a downloadable
	// per-client .conf without a second round trip.
	AwgServer  *amneziawg.ServerSettings `json:"awgServer,omitempty"`
	TuicServer *tuic.TuicServerSettings  `json:"tuicServer,omitempty"`
	// Hosting node; nil for this panel's own inbounds. Lets the clients
	// page map a node filter onto inbound IDs (#4997).
	NodeId *int `json:"nodeId,omitempty"`
	// Share-host resolution inputs, mirroring the subscription's
	// resolveInboundAddress so the clients page renders a node-managed WireGuard
	// Endpoint that points at the node, not the master panel. NodeAddress is the
	// hosting node's externally reachable address (empty for this panel's own
	// inbounds); Listen and ShareAddrStrategy/ShareAddr feed the same
	// node→listen→custom fallback the share/QR links already use.
	NodeAddress       string `json:"nodeAddress,omitempty"`
	Listen            string `json:"listen,omitempty"`
	ShareAddr         string `json:"shareAddr,omitempty"`
	ShareAddrStrategy string `json:"shareAddrStrategy,omitempty"`
	// TlsServerName is a TLS inbound's serverName: the SNI its share links carry unless a host replaces it.
	TlsServerName string `json:"tlsServerName,omitempty"`
}

// ConfigMark is where this panel's configuration stands, for the masters that manage it.
func (s *InboundService) ConfigMark() (model.ConfigMark, error) {
	return database.ConfigMark(database.GetDB())
}

// GetInboundCatalog selects the fields needed for remote inbound lookup and reconciliation.
func (s *InboundService) GetInboundCatalog(userID int) ([]runtime.RemoteInboundOption, error) {
	var inbounds []*model.Inbound
	err := database.GetDB().Model(&model.Inbound{}).
		Select("id", "node_id", "tag", "remark", "listen", "protocol", "port", "origin_node_guid").
		Where("user_id = ?", userID).
		Order("id ASC").
		Find(&inbounds).Error
	if err != nil {
		return nil, err
	}
	if err := nameInboundServers(database.GetDB(), s.panelGuid(), inbounds...); err != nil {
		return nil, err
	}
	catalog := make([]runtime.RemoteInboundOption, 0, len(inbounds))
	for _, ib := range inbounds {
		catalog = append(catalog, runtime.RemoteInboundOption{
			Id: ib.Id, Tag: ib.Tag, Remark: ib.Remark, Listen: ib.Listen, Protocol: ib.Protocol, Port: ib.Port,
			OriginNodeGuid: ib.OriginNodeGuid,
		})
	}
	return catalog, nil
}

type inboundOptionRow struct {
	Id                int    `gorm:"column:id"`
	Remark            string `gorm:"column:remark"`
	Tag               string `gorm:"column:tag"`
	Protocol          string `gorm:"column:protocol"`
	Port              int    `gorm:"column:port"`
	Enable            bool   `gorm:"column:enable"`
	Listen            string `gorm:"column:listen"`
	ShareAddr         string `gorm:"column:share_addr"`
	ShareAddrStrategy string `gorm:"column:share_addr_strategy"`
	NodeId            *int   `gorm:"column:node_id"`
	NodeAddress       string `gorm:"column:node_address"`
	DisableFlow       bool   `gorm:"column:disable_flow"`
	SnapshotRevision  string `gorm:"column:snapshot_revision"`
	StreamSettings    string `gorm:"column:stream_settings"`
	Settings          string `gorm:"column:settings"`
}

const inboundOptionColumns = "inbounds.id, inbounds.remark, inbounds.tag, inbounds.protocol, inbounds.port, inbounds.enable, inbounds.listen, inbounds.share_addr, inbounds.share_addr_strategy, inbounds.node_id, COALESCE(nodes.address, '') AS node_address, inbounds.disable_flow, inbounds.snapshot_revision"

// resolveInboundOptionRows fills hints for rows and rereads cache misses whole so
// each row's metadata and hints share one revision.
func resolveInboundOptionRows(db *gorm.DB, rows []inboundOptionRow, loadFull func([]int) ([]inboundOptionRow, error)) (map[int]inboundOptionRow, map[int]inboundOptionHints, error) {
	fresh := make(map[int]inboundOptionRow, len(rows))
	hints := make(map[int]inboundOptionHints, len(rows))
	var missing []int
	for _, r := range rows {
		fresh[r.Id] = r
		if cached, ok := cachedInboundOptionHints(inboundOptionHintsKey{db, r.Id, r.SnapshotRevision}); ok {
			hints[r.Id] = cached
		} else {
			missing = append(missing, r.Id)
		}
	}
	sort.Ints(missing)
	for _, ids := range chunkInts(missing, sqlInChunk) {
		full, err := loadFull(ids)
		if err != nil {
			return nil, nil, err
		}
		for _, r := range full {
			derived := deriveInboundOptionHints(r.Protocol, r.StreamSettings, r.Settings)
			rememberInboundOptionHints(inboundOptionHintsKey{db, r.Id, r.SnapshotRevision}, derived)
			hints[r.Id] = derived
			r.StreamSettings, r.Settings = "", ""
			fresh[r.Id] = r
		}
	}
	return fresh, hints, nil
}

func inboundOptionRowFlowCapable(r inboundOptionRow, h inboundOptionHints) bool {
	return !r.DisableFlow && h.tlsFlowCapable
}

// GetInboundOptions reads the settings blobs only for inbounds whose structural
// revision it has not derived hints for yet; row metadata is read on every call.
func (s *InboundService) GetInboundOptions(userId int) ([]InboundOption, error) {
	db := database.GetDB()
	userRows := func(columns string) *gorm.DB {
		return db.Table("inbounds").
			Select(columns).
			Joins("LEFT JOIN nodes ON nodes.id = inbounds.node_id").
			Where("inbounds.user_id = ?", userId)
	}
	var rows []inboundOptionRow
	err := userRows(inboundOptionColumns).
		Order(inboundListOrderSQL(s.listOrder(), "inbounds")).
		Scan(&rows).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	fresh, hints, err := resolveInboundOptionRows(db, rows, func(ids []int) ([]inboundOptionRow, error) {
		var full []inboundOptionRow
		err := userRows(inboundOptionColumns+", inbounds.stream_settings, inbounds.settings").
			Where("inbounds.id IN ?", ids).
			Scan(&full).Error
		return full, err
	})
	if err != nil {
		return nil, err
	}

	out := make([]InboundOption, 0, len(rows))
	for _, r := range rows {
		h, ok := hints[r.Id]
		if !ok {
			continue
		}
		if updated, missed := fresh[r.Id]; missed {
			r = updated
		}
		shareAddrStrategy := r.ShareAddrStrategy
		if shareAddrStrategy == "node" {
			shareAddrStrategy = ""
		}
		awgServer, tuicServer := h.serverBlocks()
		out = append(out, InboundOption{
			Id:                 r.Id,
			Remark:             r.Remark,
			Tag:                r.Tag,
			Protocol:           r.Protocol,
			Port:               r.Port,
			Enable:             r.Enable,
			Network:            h.network,
			Security:           h.security,
			TlsServerName:      h.tlsServerName,
			TlsFlowCapable:     inboundOptionRowFlowCapable(r, h),
			SsMethod:           h.ssMethod,
			WgPublicKey:        h.wireguard.PublicKey,
			WgMtu:              h.wireguard.MTU,
			WgDns:              h.wireguard.DNS,
			WgClientAllowedIPs: h.wireguard.ClientAllowedIPs,
			MtprotoDomain:      h.mtprotoDomain,
			AwgServer:          awgServer,
			TuicServer:         tuicServer,
			NodeId:             r.NodeId,
			NodeAddress:        r.NodeAddress,
			Listen:             r.Listen,
			ShareAddr:          r.ShareAddr,
			ShareAddrStrategy:  shareAddrStrategy,
		})
	}
	return out, nil
}

func inboundStreamHints(protocol string, streamSettings string, settings string) (string, string) {
	p := strings.ToLower(protocol)
	if p == "wireguard" || p == "amneziawg" || p == "hysteria" {
		return "udp", ""
	}
	var netHint, secHint string
	if strings.TrimSpace(streamSettings) != "" {
		var raw struct {
			Network  string `json:"network"`
			Security string `json:"security"`
		}
		if err := json.Unmarshal([]byte(streamSettings), &raw); err == nil {
			netHint = raw.Network
			secHint = raw.Security
		}
	}
	if netHint == "" && strings.TrimSpace(settings) != "" {
		var raw struct {
			Network        string `json:"network"`
			AllowedNetwork string `json:"allowedNetwork"`
			UDP            bool   `json:"udp"`
		}
		if err := json.Unmarshal([]byte(settings), &raw); err == nil {
			if raw.Network != "" {
				netHint = raw.Network
			} else if raw.AllowedNetwork != "" {
				netHint = raw.AllowedNetwork
			} else if raw.UDP {
				netHint = "tcp,udp"
			}
		}
	}
	if netHint == "" {
		netHint = "tcp"
	}
	return netHint, secHint
}

type wireguardHints struct {
	PublicKey        string
	MTU              int
	DNS              string
	ClientAllowedIPs string
}

func inboundWireguardHints(protocol string, settings string) wireguardHints {
	if protocol != string(model.WireGuard) || strings.TrimSpace(settings) == "" {
		return wireguardHints{}
	}
	var parsed struct {
		PublicKey        string `json:"publicKey"`
		PubKey           string `json:"pubKey"`
		SecretKey        string `json:"secretKey"`
		MTU              int    `json:"mtu"`
		DNS              string `json:"dns"`
		ClientAllowedIPs string `json:"clientAllowedIPs"`
	}
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return wireguardHints{}
	}
	publicKey := parsed.PublicKey
	if publicKey == "" {
		publicKey = parsed.PubKey
	}
	if publicKey == "" && parsed.SecretKey != "" {
		if derived, err := wgutil.PublicKeyFromPrivate(parsed.SecretKey); err == nil {
			publicKey = derived
		}
	}
	return wireguardHints{PublicKey: publicKey, MTU: parsed.MTU, DNS: parsed.DNS, ClientAllowedIPs: parsed.ClientAllowedIPs}
}

// inboundAmneziaWGServer returns the AmneziaWG server block for the clients
// page's config-download builder, or nil when the inbound isn't AmneziaWG or
// its settings don't parse. PrivateKey is redacted: GetInboundOptions is a
// shared, admin-wide list used to fill dropdowns, not a place a live tunnel
// secret needs to travel — the frontend's own AwgServerOptionSchema never
// reads it, so nothing is lost by not sending it, and it shouldn't widen the
// blast radius of a log capture, proxy cache, or browser devtools screenshot.
func inboundAmneziaWGServer(protocol string, settings string) *amneziawg.ServerSettings {
	if protocol != string(model.AmneziaWG) || strings.TrimSpace(settings) == "" {
		return nil
	}
	var parsed amneziawg.InboundSettings
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil || parsed.Server == nil {
		return nil
	}
	redacted := *parsed.Server
	redacted.PrivateKey = ""
	return &redacted
}

func inboundTuicServer(protocol string, settings string) *tuic.TuicServerSettings {
	if protocol != string(model.TUIC) || strings.TrimSpace(settings) == "" {
		return nil
	}
	inst, ok := tuic.InstanceFromInbound(&model.Inbound{Protocol: model.TUIC, Settings: settings})
	if !ok {
		return nil
	}
	return &tuic.TuicServerSettings{
		Certificate:           inst.Certificate,
		CongestionControl:     inst.CongestionControl,
		ALPN:                  inst.ALPN,
		UDPRelayMode:          inst.UDPRelayMode,
		ZeroRTTHandshake:      inst.ZeroRTTHandshake,
		LogLevel:              inst.LogLevel,
		MaxIdleTime:           inst.MaxIdleTime,
		AuthenticationTimeout: inst.AuthenticationTimeout,
		MaxUdpRelayPacketSize: inst.MaxUdpRelayPacketSize,
		SNI:                   inst.SNI,
	}
}

// inboundMtprotoDomain returns the inbound-level FakeTLS default domain, used by
// the clients UI to seed a new mtproto client's secret with the right fronting
// hostname.
func inboundMtprotoDomain(protocol string, settings string) string {
	if protocol != string(model.MTProto) || strings.TrimSpace(settings) == "" {
		return ""
	}
	var parsed struct {
		FakeTLSDomain string `json:"fakeTlsDomain"`
	}
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return ""
	}
	return strings.TrimSpace(parsed.FakeTLSDomain)
}

// inboundTlsServerName returns a TLS inbound's serverName, the SNI the subscription's share links
// start from (applyShareTLSParams); "" for any other security.
func inboundTlsServerName(streamSettings string) string {
	if strings.TrimSpace(streamSettings) == "" {
		return ""
	}
	var parsed struct {
		Security    string `json:"security"`
		TlsSettings struct {
			ServerName string `json:"serverName"`
		} `json:"tlsSettings"`
	}
	if err := json.Unmarshal([]byte(streamSettings), &parsed); err != nil || parsed.Security != "tls" {
		return ""
	}
	return strings.TrimSpace(parsed.TlsSettings.ServerName)
}

// GetAllInbounds retrieves all inbounds with client stats.
func (s *InboundService) GetAllInbounds() ([]*model.Inbound, error) {
	return s.getAllInbounds(database.GetDB(), false)
}

func (s *InboundService) getAllInbounds(db *gorm.DB, requireComplete bool) ([]*model.Inbound, error) {
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Find(&inbounds).Error
	if err == nil {
		err = attachClientStats(db, inbounds)
	}
	if err != nil && (requireComplete || !errors.Is(err, gorm.ErrRecordNotFound)) {
		return nil, err
	}
	if requireComplete {
		return inbounds, s.enrichClientStatsComplete(db, inbounds)
	}
	s.enrichClientStats(db, inbounds)
	return inbounds, nil
}

// GetInboundResetSchedules lists the inbounds that have a reset schedule, with nothing but that schedule.
func (s *InboundService) GetInboundResetSchedules() ([]model.Inbound, error) {
	var inbounds []model.Inbound
	err := database.GetDB().
		Select("id", "traffic_reset", "traffic_reset_day", "traffic_reset_zone", "preserve_client_traffic", "last_traffic_reset_time").
		Where("traffic_reset NOT IN ?", []string{"", "never"}).Order("id").Find(&inbounds).Error
	return inbounds, err
}

func (s *InboundService) GetClients(inbound *model.Inbound) ([]model.Client, error) {
	return ParseInboundSettingsClients(inbound.Settings)
}

// GetClientsBySubId returns the inbound's clients with the given subscription
// id, resolved from the normalized clients tables (the same source the running
// Xray users are built from) instead of parsing the settings JSON blob.
func (s *InboundService) GetClientsBySubId(inboundId int, subId string, observe func(model.Client, SubscriptionFetchIdentity)) ([]model.Client, error) {
	return s.clientService.ListForInboundBySubId(nil, inboundId, subId, observe)
}

// GetClientsBySubIdWithContext is GetClientsBySubId with a request-local DB read.
func (s *InboundService) GetClientsBySubIdWithContext(ctx context.Context, inboundId int, subId string, observe func(model.Client, SubscriptionFetchIdentity)) ([]model.Client, error) {
	return s.clientService.ListForInboundBySubId(database.GetDB().WithContext(ctx), inboundId, subId, observe)
}

// ListClientsForInbound returns every client attached to the inbound from the
// normalized clients tables — the same source the running Xray config uses —
// instead of parsing the embedded settings JSON, which can hold a stale UUID
// after a client identity change (#6436).
func (s *InboundService) ListClientsForInbound(inboundId int) ([]model.Client, error) {
	return s.clientService.ListForInbound(nil, inboundId)
}

// ListClientsForInboundWithContext is ListClientsForInbound with a request-local DB read.
func (s *InboundService) ListClientsForInboundWithContext(ctx context.Context, inboundId int) ([]model.Client, error) {
	return s.clientService.ListForInbound(database.GetDB().WithContext(ctx), inboundId)
}

func (s *InboundService) GetAllEmails() ([]string, error) {
	db := database.GetDB()
	var emails []string
	query := fmt.Sprintf(
		"SELECT DISTINCT %s %s",
		database.JSONFieldText("client.value", "email"),
		database.JSONClientsFromInbound(),
	)
	if err := db.Raw(query).Scan(&emails).Error; err != nil {
		return nil, err
	}
	return emails, nil
}

type existingClientIdentity struct {
	Email     string
	SubID     string `gorm:"column:sub_id"`
	CreatedAt int64  `gorm:"column:created_at"`
	Owner     string `gorm:"column:replica_owner_guid"`
	Ambiguous bool   `gorm:"-"`
}

func loadExistingClientIdentities(db *gorm.DB, clients []model.Client) (map[string]existingClientIdentity, error) {
	emails := make([]string, 0, len(clients))
	for i := range clients {
		if clients[i].Email != "" {
			emails = append(emails, clients[i].Email)
		}
	}
	result := make(map[string]existingClientIdentity, len(emails))
	if len(emails) == 0 {
		return result, nil
	}
	for _, batch := range chunkStrings(EmailSpellings(emails), sqlInChunk) {
		var rows []existingClientIdentity
		if err := db.Model(&model.ClientRecord{}).
			Select("email, sub_id, created_at, replica_owner_guid").
			Where("LOWER(email) IN ? OR email IN ?", batch, batch).
			Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			key := strings.ToLower(r.Email)
			if prev, exists := result[key]; exists {
				if prev.Email != r.Email {
					prev.Ambiguous = true
					result[key] = prev
				}
				continue
			}
			result[key] = r
		}
	}
	return result, nil
}

// emailIdentitiesForClients returns lower(email)→identity for just the checked
// emails using the clients table instead of scanning every inbound's JSON (#6252).
func (s *InboundService) emailIdentitiesForClients(clients []model.Client) (map[string]existingClientIdentity, error) {
	return loadExistingClientIdentities(database.GetDB(), clients)
}

// normalizeImportedInboundClientsTx revalidates reuse inside tx and returns the
// exact original→canonical email mappings for validated reused clients.
func normalizeImportedInboundClientsTx(tx *gorm.DB, clients []model.Client, rawCreatedAt []int64, now int64) (map[string]string, map[string]string, bool, error) {
	txIdentities, err := loadExistingClientIdentities(tx, clients)
	if err != nil {
		return nil, nil, false, err
	}
	if existEmail := checkEmailsExistAgainstIdentities(clients, txIdentities, ""); existEmail != "" {
		return nil, nil, false, common.NewError("Duplicate email:", existEmail)
	}
	seenLower := make(map[string]string, len(clients))
	var canonicalByOriginal map[string]string
	var canonicalByLower map[string]string
	changed := false
	for i := range clients {
		orig := clients[i].Email
		if orig == "" {
			continue
		}
		lower := strings.ToLower(orig)
		if prevOrig, dup := seenLower[lower]; dup && prevOrig != orig {
			return nil, nil, false, common.NewError("Duplicate email:", orig)
		}
		seenLower[lower] = orig
		rec, ok := txIdentities[lower]
		if !ok {
			continue
		}
		incomingTs := clients[i].CreatedAt
		if i < len(rawCreatedAt) && rawCreatedAt[i] == 0 {
			incomingTs = 0
		}
		nextCreated := reuseExistingClientCreatedAt(rec.CreatedAt, incomingTs)
		if nextCreated == 0 {
			nextCreated = now
		}
		if rec.Email != orig {
			if canonicalByOriginal == nil {
				canonicalByOriginal = make(map[string]string)
				canonicalByLower = make(map[string]string)
			}
			canonicalByOriginal[orig] = rec.Email
			canonicalByLower[lower] = rec.Email
			clients[i].Email = rec.Email
			changed = true
		}
		if nextCreated != clients[i].CreatedAt {
			clients[i].CreatedAt = nextCreated
			changed = true
		}
	}
	return canonicalByOriginal, canonicalByLower, changed, nil
}

// applyCanonicalImportClientStats maps associated imported stats onto validated
// canonical emails and rejects ambiguous case collisions before persistence.
func applyCanonicalImportClientStats(stats []xray.ClientTraffic, canonicalByOriginal, canonicalByLower map[string]string) error {
	if len(stats) == 0 {
		return nil
	}
	seenLower := make(map[string]string, len(stats))
	for i := range stats {
		orig := stats[i].Email
		if orig == "" {
			continue
		}
		lower := strings.ToLower(orig)
		if canon, ok := canonicalByOriginal[orig]; ok {
			stats[i].Email = canon
		} else if canon, ok := canonicalByLower[lower]; ok && orig != canon {
			return common.NewError("Duplicate email:", orig)
		}
		if prevOrig, dup := seenLower[lower]; dup && (prevOrig != orig || canonicalByLower[lower] != "") {
			return common.NewError("Duplicate email:", stats[i].Email)
		}
		seenLower[lower] = orig
	}
	return nil
}

func replaceInboundSettingsClients(rawSettings string, clients []model.Client) (string, error) {
	var settings map[string]any
	if err := json.Unmarshal([]byte(rawSettings), &settings); err != nil || settings == nil {
		return rawSettings, err
	}
	entries, ok := settings["clients"].([]any)
	if !ok || len(entries) != len(clients) {
		settings["clients"] = clients
	} else {
		for i := range clients {
			if cm, ok := entries[i].(map[string]any); ok {
				cm["email"] = clients[i].Email
				cm["created_at"] = clients[i].CreatedAt
				entries[i] = cm
			}
		}
		settings["clients"] = entries
	}
	bs, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", err
	}
	return string(bs), nil
}

// normalizeStreamSettings clears StreamSettings for protocols that don't use it and stores the rest
// under the names every panel reader looks for.
func (s *InboundService) normalizeStreamSettings(inbound *model.Inbound) {
	if isProxyInbound(inbound.Protocol) {
		inbound.StreamSettings = proxyStream(canonicalizeStreamNetworkKey(inbound.StreamSettings))
		return
	}
	protocolsWithStream := map[model.Protocol]bool{
		model.VMESS:       true,
		model.VLESS:       true,
		model.Trojan:      true,
		model.Shadowsocks: true,
		model.Hysteria:    true,
		model.WireGuard:   true,
		model.Tunnel:      true,
		model.MASQUE:      true,
	}

	if !protocolsWithStream[inbound.Protocol] {
		inbound.StreamSettings = ""
		return
	}
	inbound.StreamSettings = canonicalizeStreamNetworkKey(inbound.StreamSettings)
	inbound.StreamSettings = canonicalizeStream(inbound.StreamSettings, func(stream map[string]any) bool {
		return nameDefaultTransport(inbound.Protocol, stream)
	})
	inbound.StreamSettings = canonicalizeStream(inbound.StreamSettings, upgradeStreamLegacyXdns)
	inbound.StreamSettings = canonicalizeStream(inbound.StreamSettings, streamcompat.ReplaceRefusedValues)
	inbound.StreamSettings = canonicalizeXDriveService(inbound.StreamSettings)
	inbound.StreamSettings = syncXhttpDownloadRequestShape(inbound.StreamSettings)
}

// canonicalizeStream stores what heal makes of a posted stream, as GetXrayConfig would heal it on
// every build anyway; the text stays as posted when nothing changed.
func canonicalizeStream(streamSettings string, heal func(stream map[string]any) bool) string {
	if streamSettings == "" {
		return streamSettings
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return streamSettings
	}
	if !heal(stream) {
		return streamSettings
	}
	out, err := json.MarshalIndent(stream, "", "  ")
	if err != nil {
		return streamSettings
	}
	return string(out)
}

// validateInboundBuildInput refuses what xray-core's in-process build would expand without
// bound; certificate paths are checked only where this host is the one opening them.
func validateInboundBuildInput(inbound *model.Inbound) error {
	if err := validateShadowsocksReality(inbound); err != nil {
		return err
	}
	if err := validateProxyStream(inbound); err != nil {
		return err
	}
	if err := validateXhttpDownload(inbound.StreamSettings); err != nil {
		return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := xray.CheckXhttpH2Params([]byte(inbound.StreamSettings)); err != nil {
		return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := xray.CheckStreamBuildCost([]byte(inbound.StreamSettings)); err != nil {
		return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if inbound.NodeID != nil {
		return nil
	}
	if err := xray.CheckInboundCertFiles([]byte(inbound.StreamSettings)); err != nil {
		return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundTLSInvalid)
	}
	return nil
}

// ShadowsocksRealityState is the one export-facing classification: ordinary
// Shadowsocks, valid protected Shadowsocks, or untrustworthy/ambiguous input.
type ShadowsocksRealityState int

const (
	ShadowsocksRealityOrdinary ShadowsocksRealityState = iota
	ShadowsocksRealityProtected
	ShadowsocksRealityInvalid
)

// ClassifyShadowsocksReality detects effective REALITY with core semantics and
// requires the canonical lowercase projection every export path understands.
func ClassifyShadowsocksReality(inbound *model.Inbound) (ShadowsocksRealityState, error) {
	return shadowsocksRealityProtection(inbound)
}

// validateShadowsocksReality keeps the opt-in combination to the one real-core
// path proven safe: RAW/TCP with the Shadowsocks listener restricted to TCP.
func validateShadowsocksReality(inbound *model.Inbound) error {
	_, err := shadowsocksRealityProtection(inbound)
	return err
}

func shadowsocksRealityProtection(inbound *model.Inbound) (ShadowsocksRealityState, error) {
	if inbound == nil || inbound.Protocol != model.Shadowsocks || inbound.StreamSettings == "" {
		return ShadowsocksRealityOrdinary, nil
	}
	stream, err := decodeUniqueTopLevelObject([]byte(inbound.StreamSettings), "network", "method", "security")
	if err != nil {
		return ShadowsocksRealityInvalid, shadowsocksRealityRejection("invalid Shadowsocks streamSettings: %v", err)
	}
	securityRaw, hasSecurity := stream["security"]
	if !hasSecurity || jsonNullValue(securityRaw) {
		return ShadowsocksRealityOrdinary, nil
	}
	security, err := jsonStringValue(securityRaw)
	if err != nil {
		return ShadowsocksRealityInvalid, shadowsocksRealityRejection("invalid Shadowsocks streamSettings security: %v", err)
	}
	// xray-core lowercases security but does not trim it; match that exactly.
	switch strings.ToLower(security) {
	case "", "none", "tls":
		return ShadowsocksRealityOrdinary, nil
	case "reality":
	default:
		return ShadowsocksRealityInvalid, shadowsocksRealityRejection("unknown Shadowsocks streamSettings security %q", security)
	}
	if err := canonicalShadowsocksReality([]byte(inbound.StreamSettings)); err != nil {
		return ShadowsocksRealityInvalid, err
	}
	// StreamConfig.Build gives Method precedence over Network; null means absent.
	transportRaw, hasTransport := stream["method"]
	if !hasTransport || jsonNullValue(transportRaw) {
		transportRaw, hasTransport = stream["network"]
		if !hasTransport || jsonNullValue(transportRaw) {
			hasTransport = false
		}
	}
	if hasTransport {
		transport, err := jsonStringValue(transportRaw)
		if err != nil || !common.IsTCPTransport(transport) {
			return ShadowsocksRealityInvalid, shadowsocksRealityRejection("Shadowsocks REALITY requires the RAW/TCP transport")
		}
	}
	settings, err := decodeUniqueTopLevelObject([]byte(inbound.Settings), "network")
	if err != nil {
		return ShadowsocksRealityInvalid, shadowsocksRealityRejection("invalid Shadowsocks settings: %v", err)
	}
	networkRaw, ok := settings["network"]
	if !ok || jsonNullValue(networkRaw) {
		// NetworkList.Build defaults a nil list to TCP; absent/null is safe.
		return ShadowsocksRealityProtected, nil
	}
	network, err := jsonStringValue(networkRaw)
	if err != nil || !strings.EqualFold(network, "tcp") {
		return ShadowsocksRealityInvalid, shadowsocksRealityRejection(`Shadowsocks REALITY requires settings.network="tcp"; native UDP is not protected by REALITY`)
	}
	return ShadowsocksRealityProtected, nil
}

// canonicalShadowsocksReality rejects protected streams that exports cannot
// project safely: alias keys/values or anything but one REALITY object.
func canonicalShadowsocksReality(streamSettings []byte) error {
	values, err := scanTopLevelValues(streamSettings, "security", "realitySettings")
	if err != nil {
		return shadowsocksRealityRejection("invalid Shadowsocks streamSettings: %v", err)
	}
	security, ok := values["security"]
	if !ok || security.key != "security" {
		return shadowsocksRealityRejection(`Shadowsocks REALITY requires the lowercase "security" field`)
	}
	value, err := jsonStringValue(security.value)
	if err != nil || value != "reality" {
		return shadowsocksRealityRejection(`Shadowsocks REALITY requires "security":"reality" (lowercase)`)
	}
	block, ok := values["realitySettings"]
	if !ok || block.key != "realitySettings" {
		return shadowsocksRealityRejection(`Shadowsocks REALITY requires a lowercase "realitySettings" object`)
	}
	var object map[string]json.RawMessage
	if jsonNullValue(block.value) || json.Unmarshal(block.value, &object) != nil || object == nil {
		return shadowsocksRealityRejection(`Shadowsocks REALITY requires a non-null "realitySettings" object`)
	}
	return nil
}

func shadowsocksRealityRejection(format string, args ...any) error {
	return wirecodec.WithInboundConfigRejection(common.NewErrorf(format, args...), wirecodec.InboundValidationFailed)
}

func jsonNullValue(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// topLevelValue keeps the original key spelling so protected configs can
// require the canonical lowercase form every export path understands.
type topLevelValue struct {
	key   string
	value json.RawMessage
}

// decodeUniqueTopLevelObject rejects duplicate watched keys so a last-wins
// decode cannot wash out an unsafe value. Only watched keys are returned.
func decodeUniqueTopLevelObject(raw []byte, watched ...string) (map[string]json.RawMessage, error) {
	values, err := scanTopLevelValues(raw, watched...)
	if err != nil {
		return nil, err
	}
	out := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		out[key] = value.value
	}
	return out, nil
}

func scanTopLevelValues(raw []byte, watched ...string) (map[string]topLevelValue, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("not a JSON object")
	}
	out := make(map[string]topLevelValue, len(watched))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("invalid object key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		canonical, ok := watchedField(watched, key)
		if !ok {
			continue
		}
		if _, exists := out[canonical]; exists {
			return nil, fmt.Errorf("ambiguous duplicate %q", key)
		}
		out[canonical] = topLevelValue{key: key, value: value}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return out, nil
}

// watchedField matches like encoding/json field lookup (Unicode case folding)
// while keeping the caller's canonical spelling as the result key.
func watchedField(watched []string, key string) (string, bool) {
	for _, field := range watched {
		if strings.EqualFold(field, key) {
			return field, true
		}
	}
	return "", false
}

func jsonStringValue(raw json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	return value, nil
}

// splitRealityTCPMasks sorts a REALITY stream's finalmask.tcp into the masks the core runs there and
// the types that would panic it on the first connection (XTLS/Xray-core#6453).
func splitRealityTCPMasks(stream map[string]any) (kept []any, crashing []string) {
	security, _ := stream["security"].(string)
	if !strings.EqualFold(security, "reality") {
		return nil, nil
	}
	finalmask, _ := stream["finalmask"].(map[string]any)
	tcp, _ := finalmask["tcp"].([]any)
	for _, entry := range tcp {
		if maskcompat.RealityAcceptsTCPMask(entry) {
			kept = append(kept, entry)
			continue
		}
		mask, _ := entry.(map[string]any)
		maskType, _ := mask["type"].(string)
		crashing = append(crashing, fmt.Sprintf("%q", maskType))
	}
	return kept, crashing
}

// validateFinalMaskRealityCombo refuses at save the TCP masks REALITY cannot sit under. Upstream
// documents that combination as unsupported instead of making it fail gracefully.
func validateFinalMaskRealityCombo(streamSettings string) error {
	if streamSettings == "" {
		return nil
	}
	var stream map[string]any
	if err := json.Unmarshal([]byte(streamSettings), &stream); err != nil {
		return nil
	}
	_, crashing := splitRealityTCPMasks(stream)
	if len(crashing) == 0 {
		return nil
	}
	return common.NewErrorf("Finalmask TCP mask %s is not supported with REALITY security — it crashes Xray-core on the first connection (see XTLS/Xray-core#6453). Remove the mask or switch security to tls/none.", strings.Join(crashing, ", "))
}

// stripRealityCrashingMasks drops those masks from a stored stream that never met the save guard (an
// upgrade, a node sync, a restored backup), leaving the rest of its finalmask in force.
func stripRealityCrashingMasks(stream map[string]any) []string {
	kept, crashing := splitRealityTCPMasks(stream)
	if len(crashing) == 0 {
		return nil
	}
	finalmask := stream["finalmask"].(map[string]any)
	if len(kept) == 0 {
		delete(finalmask, "tcp")
	} else {
		finalmask["tcp"] = kept
	}
	if len(finalmask) == 0 {
		delete(stream, "finalmask")
	}
	return crashing
}

// xmcMaskRefusal reports why xray-core refuses a finalmask.tcp entry when it is an xmc mask,
// since one refused mask fails the whole config and stops every other inbound with it.
func xmcMaskRefusal(entry any) error {
	mask, ok := entry.(map[string]any)
	if !ok {
		return nil
	}
	if maskType, _ := mask["type"].(string); !strings.EqualFold(maskType, "xmc") {
		return nil
	}
	settings, err := json.Marshal(mask["settings"])
	if err != nil {
		return err
	}
	return xray.ValidateXMCMask(settings)
}

// stripRefusedXmcMasks removes every xmc finalmask entry xray-core refuses to build, returning
// the first refusal and how many were dropped, and clears finalmask once nothing is left in it.
//
// AddInbound and UpdateInbound reject such a mask at save time, but a row that never went through
// those paths — an upgrade from a panel predating v26.7.28, node sync, a restored backup, a direct
// DB edit — would otherwise fail the whole config build and keep every other inbound offline too.
func stripRefusedXmcMasks(stream map[string]any) (dropped int, reason error) {
	finalmask, ok := stream["finalmask"].(map[string]any)
	if !ok {
		return 0, nil
	}
	tcp, _ := finalmask["tcp"].([]any)
	kept := make([]any, 0, len(tcp))
	for _, entry := range tcp {
		if err := xmcMaskRefusal(entry); err != nil {
			if dropped++; reason == nil {
				reason = err
			}
			continue
		}
		kept = append(kept, entry)
	}
	if dropped == 0 {
		return 0, nil
	}
	if len(kept) == 0 {
		delete(finalmask, "tcp")
	} else {
		finalmask["tcp"] = kept
	}
	if len(finalmask) == 0 {
		delete(stream, "finalmask")
	}
	return dropped, reason
}

// dropEmptyRandPackets removes the leftover empty "packet" from finalmask
// items that also carry a rand, and reports how many it cleared.
//
// xray-core treats even an empty array as a packet, and every item kind is
// exclusive: noise refuses "len(item.Packet) > 0 && item.Rand.To > 0" and
// header-custom refuses "exactly one item kind must be set". Either error
// fails the whole config build, so one such item keeps every inbound offline.
// The panel's mask editor wrote that pair whenever an item was switched to the
// rand-driven array kind, so stored rows carry it; clearing an empty packet
// changes nothing about the mask the admin configured.
func dropEmptyRandPackets(node any) int {
	switch value := node.(type) {
	case map[string]any:
		cleared := 0
		if packet, ok := value["packet"].([]any); ok && len(packet) == 0 && randIsSet(value["rand"]) {
			delete(value, "packet")
			cleared++
		}
		for _, child := range value {
			cleared += dropEmptyRandPackets(child)
		}
		return cleared
	case []any:
		cleared := 0
		for _, child := range value {
			cleared += dropEmptyRandPackets(child)
		}
		return cleared
	default:
		return 0
	}
}

// randIsSet reports whether a finalmask item's rand selects a random packet.
// It is a number on header-custom items and a dash-range string on noise ones.
func randIsSet(value any) bool {
	switch rand := value.(type) {
	case float64:
		return rand > 0
	case string:
		return rand != "" && rand != "0" && rand != "0-0"
	default:
		return false
	}
}

// validateFinalMaskXmc refuses at save an xmc finalmask the core would not build, so the admin gets
// the reason instead of an inbound that GetXrayConfig quietly serves without its obfuscation.
func validateFinalMaskXmc(streamSettings string) error {
	var stream struct {
		Finalmask struct {
			TCP []any `json:"tcp"`
		} `json:"finalmask"`
	}
	if json.Unmarshal([]byte(streamSettings), &stream) != nil {
		return nil
	}
	for _, entry := range stream.Finalmask.TCP {
		if err := xmcMaskRefusal(entry); err != nil {
			return common.NewError("XMC finalmask refused by Xray-core:", err)
		}
	}
	return nil
}

// validateFinalMaskSalamander refuses at save a salamander password the core loads and then refuses
// when the listener opens, which stops every other inbound with it.
func validateFinalMaskSalamander(streamSettings string) error {
	var stream map[string]any
	if json.Unmarshal([]byte(streamSettings), &stream) != nil {
		return nil
	}
	return maskcompat.CheckSalamanderPasswords(stream["finalmask"])
}

const (
	xdriveServiceGoogleDrive       = "google-drive"
	xdriveServiceGoogleDriveLegacy = "Google Drive"
)

// validateXDriveStorage refuses at save the XDRIVE storage xray-core refuses when an inbound starts
// listening (stopping every inbound) or an outbound dials.
func validateXDriveStorage(streamSettings string) error {
	var stream struct {
		Network        string          `json:"network"`
		XDriveSettings json.RawMessage `json:"xdriveSettings"`
	}
	if json.Unmarshal([]byte(streamSettings), &stream) != nil || stream.Network != "xdrive" {
		return nil
	}
	var xd struct {
		Service      string          `json:"service"`
		RemoteFolder string          `json:"remoteFolder"`
		Secrets      []string        `json:"secrets"`
		Template     json.RawMessage `json:"template"`
	}
	if len(stream.XDriveSettings) > 0 && json.Unmarshal(stream.XDriveSettings, &xd) != nil {
		return common.NewError("XDRIVE settings are not a valid object.")
	}
	hasFolder := strings.TrimSpace(xd.RemoteFolder) != ""
	switch xd.Service {
	case "local":
		if !hasFolder {
			return common.NewError(`XDRIVE needs a "remoteFolder": the local folder both ends share.`)
		}
	case xdriveServiceGoogleDrive, xdriveServiceGoogleDriveLegacy:
		if !hasFolder {
			return common.NewError(`XDRIVE needs a "remoteFolder": the id of the shared Google Drive folder.`)
		}
		if len(xd.Secrets) != 3 || slices.ContainsFunc(xd.Secrets, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return common.NewError("Google Drive needs 3 secrets, in order: ClientID, ClientSecret, RefreshToken.")
		}
	case "template":
		if len(xd.Template) == 0 || string(xd.Template) == "null" {
			return common.NewError(`XDRIVE service "template" needs a "template" object describing the storage API.`)
		}
		return validateXDriveTemplate(xd.Template)
	case "s3":
		if err := xray.ValidateXDriveS3(stream.XDriveSettings); err != nil {
			return common.NewError("XDRIVE ", err)
		}
	default:
		return common.NewError(fmt.Sprintf("unsupported XDRIVE service %q: use local, google-drive, template or s3.", xd.Service))
	}
	return nil
}

// validateXDriveInbound refuses what xray-core 26.10.17 refuses on an XDRIVE inbound (#7182): any
// protocol but VLESS, and VLESS without "decryption". Flow is never emitted there and the port is single.
func validateXDriveInbound(protocol, settings, streamSettings string) error {
	var stream struct {
		Network string `json:"network"`
	}
	if json.Unmarshal([]byte(streamSettings), &stream) != nil || stream.Network != "xdrive" {
		return nil
	}
	if protocol != string(model.VLESS) {
		return common.NewError(fmt.Sprintf("XDRIVE carries only VLESS, not %s.", protocol))
	}
	var vless struct {
		Decryption string `json:"decryption"`
	}
	_ = json.Unmarshal([]byte(settings), &vless)
	if !vlessEncValueSet(vless.Decryption) {
		return common.NewError(`XDRIVE needs VLESS encryption: set the inbound's Decryption.`)
	}
	return nil
}

// canonicalizeXDriveService stores the "google-drive" service xray-core 26.10.17 names
// (#7182) in place of "Google Drive", which it still reads with a deprecation warning.
func canonicalizeXDriveService(streamSettings string) string {
	var stream map[string]any
	if json.Unmarshal([]byte(streamSettings), &stream) != nil {
		return streamSettings
	}
	xd, _ := stream["xdriveSettings"].(map[string]any)
	if xd == nil || xd["service"] != xdriveServiceGoogleDriveLegacy {
		return streamSettings
	}
	xd["service"] = xdriveServiceGoogleDrive
	out, err := json.MarshalIndent(stream, "", "  ")
	if err != nil {
		return streamSettings
	}
	return string(out)
}

// validateXDriveTemplate applies the checks of xray-core's newTemplateStorage
// (transport/internet/xdrive/template.go), which only run once the listener starts.
func validateXDriveTemplate(raw json.RawMessage) error {
	type op struct {
		URL        string `json:"url"`
		NamesRegex string `json:"namesRegex"`
	}
	var tmpl struct {
		Put    op `json:"put"`
		Get    op `json:"get"`
		Delete op `json:"delete"`
		List   op `json:"list"`
	}
	if err := json.Unmarshal(raw, &tmpl); err != nil {
		return common.NewError("XDRIVE template is not a valid storage template:", err)
	}
	if tmpl.Put.URL == "" || tmpl.Get.URL == "" || tmpl.List.URL == "" || tmpl.Delete.URL == "" {
		return common.NewError("XDRIVE template needs put, get, list and delete operations, each with a url.")
	}
	if tmpl.List.NamesRegex == "" {
		return common.NewError("XDRIVE template list needs a namesRegex.")
	}
	names, err := regexp.Compile(tmpl.List.NamesRegex)
	if err != nil {
		return common.NewError("XDRIVE template namesRegex does not compile:", err)
	}
	if names.NumSubexp() < 1 {
		return common.NewError("XDRIVE template namesRegex needs one capture group for the object name.")
	}
	return nil
}

// validateFinalMaskJSONSalamander checks a stored whole finalmask: a host's, or the subscription's.
func validateFinalMaskJSONSalamander(finalmask string) error {
	var fm map[string]any
	if json.Unmarshal([]byte(finalmask), &fm) != nil {
		return nil
	}
	return maskcompat.CheckSalamanderPasswords(fm)
}

// normalizeMtprotoSecret rebuilds every mtproto client's FakeTLS secret so it is
// always valid before the row is persisted, and drops the vestigial inbound-level
// secret and adTag: MTProto is multi-client, so mtg and every share link read
// only the per-client values. Leaving an inbound-level secret behind is what
// produced stale links that failed with "incorrect client random".
func (s *InboundService) normalizeMtprotoSecret(inbound *model.Inbound) {
	if inbound.Protocol != model.MTProto {
		return
	}
	if stripped, ok := model.StripMtprotoInboundSecret(inbound.Settings); ok {
		inbound.Settings = stripped
	}
	if stripped, ok := model.StripMtprotoInboundAdTag(inbound.Settings); ok {
		inbound.Settings = stripped
	}
	if healed, ok := model.HealMtprotoClientSecrets(inbound.Settings); ok {
		inbound.Settings = healed
	}
}

// mtprotoRoutesThroughXray reports whether an mtproto inbound is configured to
// egress through the core's router (the loopback SOCKS bridge in §xray.go).
func mtprotoRoutesThroughXray(inbound *model.Inbound) bool {
	if inbound == nil || inbound.Protocol != model.MTProto {
		return false
	}
	var parsed struct {
		RouteThroughXray bool `json:"routeThroughXray"`
	}
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil {
		return false
	}
	return parsed.RouteThroughXray
}

func settingsRouteXrayPort(parsed map[string]any) int {
	switch v := parsed["routeXrayPort"].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}

func parseRouteXrayPort(settings string) int {
	if settings == "" {
		return 0
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(settings), &parsed); err != nil {
		return 0
	}
	return settingsRouteXrayPort(parsed)
}

// localInboundPorts is every port this server's inbounds use: inbound's own, and for each other one its
// public port, its loopback one and its forwards. A disabled one listens on nothing yet: a bind cannot tell.
func localInboundPorts(db *gorm.DB, inbound *model.Inbound) (map[int]bool, error) {
	var others []model.Inbound
	err := db.Select("id", "port", "protocol", "settings").
		Where("node_id IS NULL AND id <> ?", inbound.Id).
		Find(&others).Error
	if err != nil {
		return nil, err
	}
	ports := map[int]bool{inbound.Port: true}
	for i := range others {
		ports[others[i].Port] = true
		switch others[i].Protocol {
		case model.MTProto:
			if mtprotoRoutesThroughXray(&others[i]) {
				ports[parseRouteXrayPort(others[i].Settings)] = true
			}
		case model.TUIC:
			ports[tuic.RelayPortForInbound(others[i].Id)] = true
		case model.AmneziaWG:
			if amneziawgKernelMode(&others[i]) {
				continue
			}
			ports[amneziawgnet.SOCKSPortForInbound(others[i].Id)] = true
			if instance, ok := amneziawg.InstanceFromInbound(&others[i]); ok {
				for _, port := range amneziawgnet.ForwardedPorts(instance) {
					ports[port] = true
				}
			}
		}
	}
	return ports, nil
}

func freeUnreservedPort(reserved map[int]bool) (int, error) {
	for range 100 {
		port, err := mtproto.FreeLocalPort()
		if err != nil || !reserved[port] {
			return port, err
		}
	}
	return 0, errors.New("every port the system offered belongs to an inbound")
}

// normalizeMtprotoXrayPort guarantees a routed mtproto inbound carries a stable
// loopback egress port in its settings, so the generated Xray SOCKS bridge and
// the mtg sidecar agree on where mtg dials out. The port is backend-owned: it is
// allocated once when routing is first enabled and preserved across edits
// (carried over from oldSettings, which wins over any value the client echoed
// back). When routing is off it — together with the now-inert outbound
// selection — is stripped so a disabled bridge leaves nothing stale behind.
//
// It returns an error when an egress port cannot be allocated or persisted, so
// the caller refuses the save rather than storing a routed-but-portless inbound,
// which would otherwise route no traffic and have its mtg metrics skipped (see
// mtproto_job) — silently losing its accounting.
func (s *InboundService) normalizeMtprotoXrayPort(db *gorm.DB, inbound *model.Inbound, oldSettings string) error {
	if inbound.Protocol != model.MTProto {
		return nil
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil || parsed == nil {
		return nil
	}
	routed, _ := parsed["routeThroughXray"].(bool)
	if !routed {
		_, hadPort := parsed["routeXrayPort"]
		_, hadTag := parsed["outboundTag"]
		if !hadPort && !hadTag {
			return nil
		}
		delete(parsed, "routeXrayPort")
		delete(parsed, "outboundTag")
		if bs, err := json.MarshalIndent(parsed, "", "  "); err == nil {
			inbound.Settings = string(bs)
		} else {
			logger.Warning("mtproto: failed to marshal settings after disabling routing:", err)
		}
		return nil
	}

	// Prefer the already-stored port (carried across edits), then any value the
	// client sent. One that another inbound uses is replaced by a fresh one.
	port := parseRouteXrayPort(oldSettings)
	if inbound.NodeID != nil {
		// The port is free or taken on the node's host, not here: the node's own
		// panel allocates it, and node sync brings its choice back as oldSettings.
		if port <= 0 {
			delete(parsed, "routeXrayPort")
		} else {
			parsed["routeXrayPort"] = port
		}
		bs, err := json.MarshalIndent(parsed, "", "  ")
		if err != nil {
			return common.NewError("mtproto: could not persist the Xray egress port:", err)
		}
		inbound.Settings = string(bs)
		return nil
	}
	if port <= 0 {
		port = settingsRouteXrayPort(parsed)
	}
	reserved, err := localInboundPorts(db, inbound)
	if err != nil {
		return err
	}
	if port <= 0 || reserved[port] {
		port, err = freeUnreservedPort(reserved)
		if err != nil {
			return common.NewError("mtproto: could not allocate an Xray egress port:", err)
		}
	}
	if settingsRouteXrayPort(parsed) == port {
		return nil
	}
	parsed["routeXrayPort"] = port
	bs, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return common.NewError("mtproto: could not persist the Xray egress port:", err)
	}
	inbound.Settings = string(bs)
	return nil
}

// AddInbound creates a new inbound configuration.
// It validates port uniqueness, client email uniqueness, and required fields,
// then saves the inbound to the database and optionally adds it to the running Xray instance.
// Returns the created inbound, whether Xray needs restart, and any error.
func (s *InboundService) AddInbound(inbound *model.Inbound) (*model.Inbound, bool, error) {
	return s.AddInboundContext(context.Background(), inbound)
}

func (s *InboundService) AddInboundContext(ctx context.Context, inbound *model.Inbound) (*model.Inbound, bool, error) {
	defer InvalidateSubData()
	inbound.Id = 0
	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		if inbound.NodeID != nil {
			return inbound, false, common.NewErrorf("%s inbounds cannot be assigned to a node", inbound.Protocol)
		}
		if err := virtualTunnelValidateInbound(inbound); err != nil {
			return inbound, false, err
		}
	}
	// An export names the server the inbound ran on. The new one has none until its node takes it.
	inbound.OriginNodeGuid = ""
	if s.FromNodeSync {
		inbound.Settings, _ = model.SettingsForOtherPanel(inbound.Settings)
	}
	canonicalizeSettingsNames(inbound)
	if err := s.adoptWireguardPeers(inbound); err != nil {
		return inbound, false, err
	}
	joined, err := s.takeJoinedClients(inbound, nil)
	if err != nil {
		return inbound, false, err
	}
	if err := normalizeVlessFallbacks(inbound); err != nil {
		return nil, false, err
	}
	if err := normalizeTuicSettings(inbound); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	legacyShareAddr := legacyMtprotoShareAddr(inbound)
	inbound.TrafficResetDay = normalizeTrafficResetDay(inbound.TrafficResetDay)
	// Normalize streamSettings based on protocol
	s.normalizeStreamSettings(inbound)
	if s.FromNodeSync {
		if err := validatePushedInbound(database.GetDB(), inbound, nil); err != nil {
			return inbound, false, err
		}
	} else if err := setOwnResetZone(inbound); err != nil {
		return inbound, false, err
	}
	if err := validateEnabledInboundTLS(inbound); err != nil {
		return inbound, false, err
	}
	if err := validateInboundEnvRefs(inbound); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := validateInboundBuildInput(inbound); err != nil {
		return inbound, false, err
	}
	if err := validateFinalMaskRealityCombo(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateFinalMaskXmc(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateFinalMaskSalamander(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateXDriveStorage(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateXDriveInbound(string(inbound.Protocol), inbound.Settings, inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateShadowsocks2022Inbound(inbound.Protocol, inbound.Settings); err != nil {
		return inbound, false, err
	}
	if err := validateVlessTestseed(string(inbound.Protocol), inbound.Settings); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := validateTunSettings(string(inbound.Protocol), inbound.Settings); err != nil {
		return inbound, false, err
	}
	if err := validateClientConfigAllowedIPs(inbound.Protocol, inbound.Settings); err != nil {
		return inbound, false, err
	}
	s.normalizeMtprotoSecret(inbound)
	if err := s.normalizeAmneziaWGSettings(inbound, nil); err != nil {
		return inbound, false, err
	}
	if inbound.NodeID != nil {
		if err := checkNodeCanHostProtocol(database.GetDB(), *inbound.NodeID, inbound.Protocol); err != nil {
			return inbound, false, err
		}
	}
	if !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		if err := validateInboundCoreBuild(inbound, nil); err != nil {
			return inbound, false, err
		}
	}
	// A master may be older than this check, or have stored the inbound before it.
	if !s.FromNodeSync {
		if err := validateSingleUDPListener(inbound, nil); err != nil {
			return inbound, false, err
		}
	}
	dropUnusableMixedIP(inbound)
	if err := s.validateNodeTrafficReset(inbound, nil); err != nil {
		return inbound, false, err
	}
	inbound.SubSortIndex = normalizeSubSortIndex(inbound.SubSortIndex)
	if err := normalizeInboundShareAddressStrict(inbound); err != nil {
		return inbound, false, err
	}

	tag, err := s.resolveInboundTag(inbound, 0)
	if err != nil {
		return inbound, false, err
	}
	inbound.Tag = tag

	normalizeLegacyClientSettings(inbound)
	clients, err := s.GetClients(inbound)
	if err != nil {
		return inbound, false, err
	}
	if err := validateClientsRenewal(clients); err != nil {
		return inbound, false, err
	}
	if err := validateClientsKeepAlive(inbound.Protocol, clients); err != nil {
		return inbound, false, err
	}
	// What the client API refuses; a master's push may carry a legacy name or limit.
	if !s.FromNodeSync {
		if err := validateClientsNames(clients); err != nil {
			return inbound, false, err
		}
		for _, client := range clients {
			if err := validateNewClientLimits(client); err != nil {
				return inbound, false, fmt.Errorf("client %q: %w", client.Email, err)
			}
		}
	}
	if inbound.Protocol == model.WireGuard {
		if err := s.prepareWireguardPeers(clients); err != nil {
			return inbound, false, err
		}
	}
	for _, traffic := range inbound.ClientStats {
		if err := validateClientRenewal(model.Client{Reset: traffic.Reset, ResetDay: traffic.ResetDay, ResetWeekday: traffic.ResetWeekday}); err != nil {
			return inbound, false, err
		}
	}
	existingIdentities, err := s.emailIdentitiesForClients(clients)
	if err != nil {
		return inbound, false, err
	}
	if existEmail := checkEmailsExistAgainstIdentities(clients, existingIdentities, s.clientSyncService().pushingMaster()); existEmail != "" {
		return inbound, false, common.NewError("Duplicate email:", existEmail)
	}

	if inbound.DisableFlow {
		if stripped, changed := stripClientFlows(inbound.Settings); changed {
			inbound.Settings = stripped
		}
		for i := range clients {
			clients[i].Flow = ""
		}
	}

	// Ensure created_at and updated_at on clients in settings and normalized delta match.
	now := time.Now().UnixMilli()
	rawCreatedAt := make([]int64, len(clients))
	for i := range clients {
		rawCreatedAt[i] = clients[i].CreatedAt
	}
	if len(clients) > 0 {
		var settings map[string]any
		if err2 := json.Unmarshal([]byte(inbound.Settings), &settings); err2 == nil && settings != nil {
			updatedClients := make([]model.Client, 0, len(clients))
			for _, c := range clients {
				if c.CreatedAt == 0 {
					c.CreatedAt = now
				}
				c.UpdatedAt = now
				updatedClients = append(updatedClients, c)
			}
			settings["clients"] = updatedClients
			if bs, err3 := json.MarshalIndent(settings, "", "  "); err3 == nil {
				inbound.Settings = string(bs)
				clients = updatedClients
			} else {
				logger.Debug("Unable to marshal inbound settings with timestamps:", err3)
			}
		} else if err2 != nil {
			logger.Debug("Unable to parse inbound settings for timestamps:", err2)
		}
	}

	// Defensively fix any Shadowsocks-2022 client PSK whose length doesn't match
	// the inbound method (e.g. an API caller supplied a wrong-size key).
	if normalized, changed := normalizeShadowsocksClientKeys(inbound.Settings); changed {
		inbound.Settings = normalized
		if clients, err = s.GetClients(inbound); err != nil {
			return inbound, false, err
		}
	}

	// Secure client ID
	ssMethod := shadowsocksMethodOf(inbound)
	usesFlow := inboundCanEnableTlsFlow(string(inbound.Protocol), inbound.StreamSettings, inbound.Settings)
	for _, client := range clients {
		if err := validateClientProtocolCredentials(inbound.Protocol, client); err != nil {
			return inbound, false, err
		}
		// The config leaves out a client that is off; a push the node refuses would hold back every later one.
		if client.Enable && !s.FromNodeSync {
			if err := checkNewClientID(inbound.Protocol, client); err != nil {
				return inbound, false, err
			}
			if usesFlow {
				if err := checkNewClientFlow(inbound.Protocol, client); err != nil {
					return inbound, false, err
				}
			}
			if inbound.Protocol == model.Shadowsocks {
				if err := checkShadowsocksPassword(ssMethod, client); err != nil {
					return inbound, false, err
				}
			}
		}
		if inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG {
			if _, err := normalizeWireguardAllowedIPs(client.AllowedIPs); err != nil {
				return inbound, false, err
			}
		}
	}

	if err := validateTuicClientEmails(inbound.Protocol, clients); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}

	needRestart := false
	var postCommitApply func()
	baseInboundID := inbound.Id
	baseSettings := inbound.Settings
	baseClients := slices.Clone(clients)
	baseStats := slices.Clone(inbound.ClientStats)
	err = runSerializedTxAdmitted(ctx, s.FromNodeSync, func(tx *gorm.DB) error {
		inbound.Id = baseInboundID
		inbound.Settings = baseSettings
		txClients := slices.Clone(baseClients)
		txStats := slices.Clone(baseStats)
		inbound.ClientStats = txStats
		var undone []string
		if !s.FromNodeSync {
			var canonicalByOriginal, canonicalByLower map[string]string
			var changed bool
			if len(txClients) > 0 {
				var normErr error
				canonicalByOriginal, canonicalByLower, changed, normErr = normalizeImportedInboundClientsTx(tx, txClients, rawCreatedAt, now)
				if normErr != nil {
					return normErr
				}
			}
			if err := applyCanonicalImportClientStats(txStats, canonicalByOriginal, canonicalByLower); err != nil {
				return err
			}
			if changed {
				updatedSettings, sErr := replaceInboundSettingsClients(baseSettings, txClients)
				if sErr != nil {
					return sErr
				}
				inbound.Settings = updatedSettings
			}
		} else if err := joined.check(tx); err != nil {
			return err
		} else if fields, readable := settingsObject(baseSettings); readable {
			entries, _ := fields["clients"].([]any)
			judged, switched, err := judgePushedSwitches(tx, strings.TrimSpace(s.MasterGuid),
				pushedSwitchStamps(s.NamesSwitches, inbound), entries, txClients, nil)
			if err != nil {
				return err
			}
			if len(switched.kept) > 0 {
				txClients = judged
				if inbound.Settings, err = encodeSettings(fields); err != nil {
					return err
				}
			}
			undone = switched.undone
		}
		clientEmails := clientEmailsFromClients(txClients)
		if err := s.normalizeMtprotoXrayPort(tx, inbound, ""); err != nil {
			return err
		}
		conflict, cErr := checkPortConflictTx(tx, inbound, 0)
		if cErr != nil {
			return cErr
		}
		if conflict != nil {
			return wirecodec.WithInboundConfigRejection(common.NewError(conflict.String()), wirecodec.InboundPortConflict)
		}
		markDirty := false
		inbound.Up, inbound.Down = clampTrafficCounter(inbound.Up), clampTrafficCounter(inbound.Down)
		if err := tx.Omit("ClientStats").Save(inbound).Error; err != nil {
			return err
		}
		// Embedded AmneziaWG owns a relay port derived from its local row id.
		if inbound.NodeID == nil && inbound.Protocol == model.AmneziaWG && !amneziawgKernelMode(inbound) {
			if self := amneziawgnetSocksSelfConflict(inbound, inbound.Id); self != "" {
				return common.NewError(self)
			}
			conflict, cErr := checkAmneziawgnetSocksRelayCollision(tx, inbound.Id)
			if cErr != nil {
				return cErr
			}
			if conflict != nil {
				return common.NewError(conflict.String())
			}
			conflict, cErr = checkAmneziawgnetSocksReverseConflict(tx, inbound.Id)
			if cErr != nil {
				return cErr
			}
			if conflict != nil {
				return common.NewError(conflict.String())
			}
			// The clients' forward specs were validated while this row had no id,
			// so the ports it now derives were never in the guard's context.
			if aErr := s.checkAmneziaWGForwardedPorts(tx, inbound.Settings); aErr != nil {
				return aErr
			}
		}
		if inbound.NodeID == nil && inbound.Protocol == model.TUIC {
			if self := tuicRelaySelfConflict(inbound, inbound.Id); self != "" {
				return common.NewError(self)
			}
			conflict, cErr := checkTuicRelayCollision(tx, inbound.Id)
			if cErr != nil {
				return cErr
			}
			if conflict != nil {
				return common.NewError(conflict.String())
			}
			conflict, cErr = checkTuicRelayReverseConflict(tx, inbound.Id)
			if cErr != nil {
				return cErr
			}
			if conflict != nil {
				return common.NewError(conflict.String())
			}
		}
		// Emails seeded here (import's ClientStats, e.g. the controller's forced
		// Enable=true on every imported stat row) are authoritative for this call
		// and must not be clobbered by the AddClientStat loop below, which derives
		// its enable/total/expiry/reset from Settings.clients[] instead — a second,
		// possibly-stale source for the same columns on a plain (non-import) create.
		statEmails := make(map[string]bool, len(inbound.ClientStats))
		for i := range inbound.ClientStats {
			if inbound.ClientStats[i].Email == "" {
				continue
			}
			statEmails[inbound.ClientStats[i].Email] = true
			inbound.ClientStats[i].Id = 0
			inbound.ClientStats[i].InboundId = inbound.Id
			inbound.ClientStats[i].Up = clampTrafficCounter(inbound.ClientStats[i].Up)
			inbound.ClientStats[i].Down = clampTrafficCounter(inbound.ClientStats[i].Down)
			if err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "email"}},
				DoNothing: true,
			}).Create(&inbound.ClientStats[i]).Error; err != nil {
				return err
			}
		}
		for _, client := range txClients {
			if statEmails[client.Email] {
				continue
			}
			if err := s.AddClientStat(tx, inbound.Id, &client); err != nil {
				return err
			}
		}
		if err := s.clientSyncService().SyncInbound(tx, inbound.Id, txClients); err != nil {
			return err
		}
		if err := noteClientSwitch(tx, undone, true); err != nil {
			return err
		}
		if _, err := database.CreateHostsFromExternalProxy(tx, inbound.Id, inbound.StreamSettings); err != nil {
			return err
		}
		if err := database.CreateHostFromMtprotoCustomShareAddr(tx, inbound.Id, legacyShareAddr); err != nil {
			return err
		}
		if inbound.NodeID != nil {
			nodeID := *inbound.NodeID
			if err := (&NodeService{}).EnsureInboundTagAllowedTx(tx, nodeID, inbound.Tag); err != nil {
				return err
			}
		}
		if inbound.Enable && !virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
			if inbound.NodeID != nil {
				markDirty = true
			} else {
				rt, push, _, perr := s.nodePushPlan(inbound)
				if perr != nil {
					return perr
				}
				if push {
					// Snapshot only DB metadata inside tx; build runtime JSON post-commit (#7652).
					snap, sErr := s.loadRuntimeInboundSnapshot(tx, inbound, clientEmails, true)
					if sErr != nil {
						logger.Debug("Unable to prepare runtime inbound config:", sErr)
						if inbound.Protocol != model.MTProto && inbound.Protocol != model.TUIC {
							needRestart = true
						}
					} else {
						committedInbound := *inbound
						postCommitApply = func() {
							payload, bErr := buildRuntimeInboundFromSnapshot(&committedInbound, snap)
							if bErr != nil {
								logger.Debug("Unable to prepare runtime inbound config:", bErr)
								if committedInbound.Protocol != model.MTProto && committedInbound.Protocol != model.TUIC {
									needRestart = true
								}
								return
							}
							if err1 := rt.AddInbound(context.Background(), payload); err1 == nil {
								logger.Debug("New inbound added on", rt.Name(), ":", committedInbound.Tag)
							} else {
								logger.Debug("Unable to add inbound on", rt.Name(), ":", err1)
								if committedInbound.Protocol != model.MTProto && committedInbound.Protocol != model.TUIC {
									needRestart = true
								}
							}
						}
					}
				}
			}
		}
		if markDirty && inbound.NodeID != nil {
			return (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID)
		}
		return nil
	}, nil)
	if err != nil {
		return inbound, false, err
	}
	if postCommitApply != nil {
		postCommitApply()
	}

	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) {
		if _, err := virtualTunnelPrepareInbound(inbound); err != nil {
			return inbound, false, fmt.Errorf("failed to prepare tunnel: %w", err)
		}
		if inbound.Enable {
			if err := virtualTunnelStartInbound(inbound); err != nil {
				return inbound, false, fmt.Errorf("failed to start tunnel: %w", err)
			}
		}
	}

	// A routed mtproto inbound is not an Xray inbound itself, so the runtime
	// push above only (re)starts the mtg sidecar. The egress SOCKS bridge lives
	// in the generated config, so force a regen to wire it in.
	if mtprotoRoutesThroughXray(inbound) {
		needRestart = true
	}

	return inbound, needRestart, err
}

// CheckInboundPortConflict reports a port or listener conflict for an inbound.
func (s *InboundService) CheckInboundPortConflict(inbound *model.Inbound) error {
	if inbound == nil {
		return errors.New("inbound is nil")
	}
	conflict, err := checkPortConflictTx(database.GetDB(), inbound, inbound.Id)
	if err != nil {
		return err
	}
	if conflict != nil {
		return common.NewError(conflict.String())
	}
	return nil
}

func differentInboundHosts(a, b *int) bool {
	if a == nil || b == nil {
		return a != b
	}
	return *a != *b
}

func (s *InboundService) DelInbound(id int) (bool, error) {
	defer InvalidateSubData()
	needRestart, nodePush, err := s.delInbound(id)
	if nodePush != nil {
		nodePush()
	}
	return needRestart, err
}

// delInbound deletes the central row and returns the node push instead of running
// it, so a bulk delete can fan the pushes out once every row is gone.
func (s *InboundService) delInbound(id int) (bool, func(), error) {
	db := database.GetDB()

	needRestart, fallbackLost := false, false
	var postCommitApply, nodePush func()
	var ib model.Inbound
	loadErr := db.Model(model.Inbound{}).Where("id = ?", id).First(&ib).Error
	localVirtual := loadErr == nil && ib.NodeID == nil && virtualtunnel.IsVirtualInboundProtocol(ib.Protocol)
	if loadErr == nil {
		shouldPushToRuntime := ib.NodeID != nil || ib.Enable
		if localVirtual {
			postCommitApply = func() { virtualTunnelCleanupInbound(ib.Id) }
		} else if shouldPushToRuntime {
			if ib.NodeID != nil {
				rt, push, _, perr := s.nodePushPlan(&ib)
				if perr != nil {
					logger.Warning("DelInbound: node runtime lookup failed, deleting central row anyway:", perr)
				} else if push {
					nodePush = func() {
						if err1 := rt.DelInbound(context.Background(), &ib); err1 == nil {
							logger.Debug("Inbound deleted on", rt.Name(), ":", ib.Tag)
						} else {
							logger.Warning("DelInbound on", rt.Name(), "failed after commit:", err1)
						}
					}
				}
			} else {
				rt, push, _, perr := s.nodePushPlan(&ib)
				if perr != nil {
					logger.Warning("DelInbound: runtime lookup failed, deleting central row anyway:", perr)
				} else if push {
					postCommitApply = func() {
						if err1 := rt.DelInbound(context.Background(), &ib); err1 == nil {
							logger.Debug("Inbound deleted on", rt.Name(), ":", ib.Tag)
						} else {
							logger.Warning("DelInbound on", rt.Name(), "failed after commit:", err1)
							needRestart = true
						}
					}
				} else {
					needRestart = true
				}
			}
		} else {
			logger.Debug("DelInbound: skipping runtime push for disabled local inbound id:", id)
		}
	} else {
		logger.Debug("DelInbound: inbound not found, id:", id)
	}

	if err := runSerializedTx(func(tx *gorm.DB) error {
		var stored model.Inbound
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Select("id", "node_id", "origin_node_guid", "tag", "port", "protocol", "listen", "settings", "stream_settings", "node_delivered_fp").
			Where("id = ?", id).Find(&stored).Error; err != nil {
			return err
		}
		if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, id); err != nil {
			return err
		}
		if loadErr == nil && stored.Id != 0 && (differentInboundHosts(ib.NodeID, stored.NodeID) || ib.Tag != stored.Tag) {
			return inboundmove.ErrIdentityMismatch
		}
		if loadErr == nil && ib.NodeID != nil {
			if err := recordNodeInboundDeleteTx(tx, &stored); err != nil {
				return err
			}
			ib.RemoteId = stored.RemoteId
			if err := unselectUntakenTagTx(tx, &stored); err != nil {
				return err
			}
		}
		fallbackServers, err := s.deleteInboundRow(tx, id)
		if err != nil {
			return err
		}
		if loadErr == nil && ib.NodeID != nil {
			fallbackServers = append(fallbackServers, *ib.NodeID)
		}
		for _, server := range uniqueInts(fallbackServers) {
			if server == 0 {
				fallbackLost = true
			} else if err := (&NodeService{}).MarkNodeDirtyTx(tx, server); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return needRestart, nil, err
	}
	if postCommitApply != nil {
		postCommitApply()
	}
	if loadErr == nil && ib.NodeID == nil && !localVirtual {
		if ib.Enable && needRestart {
			noteLocalXrayRevocation(&ib)
		} else {
			xrayState.noteConfigChange()
		}
	}
	if loadErr == nil && ib.Tag != "" && !localVirtual {
		if routingChanged, syncErr := (&XraySettingService{}).RemoveInboundTagReferences(ib.Tag); syncErr != nil {
			logger.Warning("DelInbound: sync routing on inbound delete failed:", syncErr)
		} else if routingChanged {
			needRestart = true
		}
	}
	if !database.IsPostgres() {
		var count int64
		if err := db.Model(&model.Inbound{}).Count(&count).Error; err != nil {
			return needRestart, nodePush, err
		}
		if count == 0 {
			if err := db.Exec("DELETE FROM sqlite_sequence WHERE name = ?", "inbounds").Error; err != nil {
				return needRestart, nodePush, err
			}
		}
	}
	// Drop the egress SOCKS bridge a routed mtproto inbound left in the config.
	if mtprotoRoutesThroughXray(&ib) || fallbackLost {
		needRestart = true
	}
	return needRestart, nodePush, nil
}

// deleteInboundRow removes an inbound and every row keyed by its id, which SQLite hands out again. It returns
// the servers whose inbounds fell back to it, as forgetInboundTx does.
func (s *InboundService) deleteInboundRow(tx *gorm.DB, id int) ([]int, error) {
	if err := s.clientService.DetachInbound(tx, id); err != nil {
		return nil, err
	}
	fallbackServers, err := s.fallbackService.forgetInboundTx(tx, id)
	if err != nil {
		return nil, err
	}
	if err := tx.Delete(model.Inbound{}, id).Error; err != nil {
		return nil, err
	}
	if err := database.ForgetNodeInboundTx(tx, id); err != nil {
		return nil, err
	}
	if _, err := database.DeleteHosts(tx, "inbound_id = ?", id); err != nil {
		return nil, err
	}
	if err := database.PruneHostGroupClientGroupsTx(tx); err != nil {
		return nil, err
	}
	// Drop the deleted inbound from any sub-balancer that selects it; a
	// dangling id would emit a member no subscriber can resolve (#5648).
	var balancers []model.SubBalancer
	if err := tx.Find(&balancers).Error; err != nil {
		return nil, err
	}
	for i := range balancers {
		before := balancers[i].InboundIds
		balancers[i].InboundIds = slices.DeleteFunc(before, func(b int) bool { return b == id })
		if len(balancers[i].InboundIds) == len(before) {
			continue
		}
		if err := tx.Save(&balancers[i]).Error; err != nil {
			return nil, err
		}
	}
	return fallbackServers, nil
}

type BulkDelInboundResult struct {
	Deleted int                    `json:"deleted"`
	Skipped []BulkDelInboundReport `json:"skipped,omitempty"`
}

type BulkDelInboundReport struct {
	Id     int    `json:"id"`
	Reason string `json:"reason"`
}

// DelInbounds removes every inbound in the list, reusing the single-delete
// path per id. Failures are recorded in Skipped and processing continues for
// the rest; the aggregated needRestart is returned so the caller restarts
// xray at most once.
func (s *InboundService) DelInbounds(ids []int) (BulkDelInboundResult, bool, error) {
	defer InvalidateSubData()
	result := BulkDelInboundResult{}
	needRestart := false
	var pushIDs []int
	var nodePushes []func()
	for _, id := range ids {
		r, nodePush, err := s.delInbound(id)
		if nodePush != nil {
			pushIDs = append(pushIDs, id)
			nodePushes = append(nodePushes, nodePush)
		}
		if err != nil {
			result.Skipped = append(result.Skipped, BulkDelInboundReport{Id: id, Reason: err.Error()})
			continue
		}
		result.Deleted++
		if r {
			needRestart = true
		}
	}
	// Rows go one at a time for the shared routing rewrite; only node pushes fan out.
	fanoutInboundResults(pushIDs, nodeFanoutConcurrency, func(i int) struct{} {
		nodePushes[i]()
		return struct{}{}
	})
	return result, needRestart, nil
}

func (s *InboundService) GetInbound(id int) (*model.Inbound, error) {
	db := database.GetDB()
	inbound := &model.Inbound{}
	err := db.Model(model.Inbound{}).First(inbound, id).Error
	if err != nil {
		return nil, err
	}
	return inbound, nil
}

// GetInboundsByIDs loads the requested inbound rows in chunked IN queries.
func (s *InboundService) GetInboundsByIDs(ids []int) (map[int]*model.Inbound, error) {
	out := make(map[int]*model.Inbound, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	db := database.GetDB()
	for _, batch := range chunkInts(uniqueInts(ids), sqlInChunk) {
		var rows []*model.Inbound
		if err := db.Model(&model.Inbound{}).Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.Id] = r
		}
	}
	return out, nil
}

// GetInboundRemarks returns the remarks of the given inbounds keyed by id
// without loading their settings; ids that do not exist are absent.
func (s *InboundService) GetInboundRemarks(ids []int) (map[int]string, error) {
	return inboundNames(ids, "remark", func(ib *model.Inbound) string { return ib.Remark })
}

// InboundTagsByID is GetInboundRemarks for the tags.
func (s *InboundService) InboundTagsByID(ids []int) (map[int]string, error) {
	return inboundNames(ids, "tag", func(ib *model.Inbound) string { return ib.Tag })
}

func inboundNames(ids []int, column string, name func(*model.Inbound) string) (map[int]string, error) {
	db := database.GetDB()
	names := make(map[int]string, len(ids))
	for _, batch := range chunkInts(ids, sqlInChunk) {
		var rows []model.Inbound
		if err := db.Select("id", column).Where("id IN ?", batch).Find(&rows).Error; err != nil {
			return nil, err
		}
		for i := range rows {
			names[rows[i].Id] = name(&rows[i])
		}
	}
	return names, nil
}

// annotateLocalOriginGuid fills OriginNodeGuid for this panel's OWN inbounds
// (NodeID == nil) with the panel's stable GUID; inbounds synced from a node
// already carry the originating node's GUID. Read-time only (not persisted) so
// the per-inbound online view can scope by GUID uniformly across a chain of
// nodes (#4983).
func (s *InboundService) annotateLocalOriginGuid(inbounds []*model.Inbound) {
	if len(inbounds) == 0 {
		return
	}
	guid := s.panelGuid()
	if guid == "" {
		return
	}
	for _, ib := range inbounds {
		if ib.OriginNodeGuid == "" && ib.NodeID == nil {
			ib.OriginNodeGuid = guid
		}
	}
}

func (s *InboundService) GetInboundDetail(id int) (*model.Inbound, error) {
	db := database.GetDB()
	inbound := &model.Inbound{}
	err := db.Model(model.Inbound{}).Preload("ClientStats").First(inbound, id).Error
	if err != nil {
		return nil, err
	}
	s.enrichClientStats(db, []*model.Inbound{inbound})
	s.overlayInboundsClientStats(db, []*model.Inbound{inbound})
	s.annotateLocalOriginGuid([]*model.Inbound{inbound})
	return inbound, nil
}

// SetInboundSubSortIndex changes only the subscription sort order, so a
// reorder cannot carry a stale settings/client payload over another edit.
func (s *InboundService) SetInboundSubSortIndex(id int, index int) error {
	defer InvalidateSubData()
	index = normalizeSubSortIndex(index)
	inbound, err := s.GetInbound(id)
	if err != nil {
		return err
	}
	if inbound.SubSortIndex == index {
		return nil
	}

	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, id); err != nil {
			return err
		}
		if err := tx.Model(model.Inbound{}).Where("id = ?", id).
			Update("sub_sort_index", index).Error; err != nil {
			return err
		}
		if inbound.NodeID != nil {
			return (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID)
		}
		return nil
	}); err != nil {
		return err
	}
	inbound.SubSortIndex = index

	if inbound.NodeID == nil {
		return nil
	}
	rt, push, _, perr := s.nodePushPlan(inbound)
	if perr != nil {
		return perr
	}
	if push {
		narrow, ok := rt.(interface {
			SetInboundSubSortIndex(context.Context, *model.Inbound, int) error
		})
		if !ok {
			return fmt.Errorf("runtime %s does not support narrow subscription ordering updates", rt.Name())
		}
		if err := narrow.SetInboundSubSortIndex(context.Background(), inbound, index); err != nil {
			logger.Warning("SetInboundSubSortIndex: remote metadata update on", rt.Name(), "failed:", err)
		}
	}
	return nil
}

func (s *InboundService) SetInboundEnable(id int, enable bool) (bool, error) {
	defer InvalidateSubData()
	dbGen := database.ConnectionGeneration()
	inbound, err := s.GetInbound(id)
	if err != nil {
		return false, err
	}
	if inbound.Enable == enable {
		return false, nil
	}
	localVirtual := inbound.NodeID == nil && virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol)
	if localVirtual && enable {
		if err := virtualTunnelValidateInbound(inbound); err != nil {
			return false, err
		}
		if _, err := virtualTunnelPrepareInbound(inbound); err != nil {
			return false, fmt.Errorf("failed to prepare tunnel: %w", err)
		}
	}
	stream := inbound.StreamSettings
	if enable {
		if err := validateInboundTLSCertificates(stream, inbound.NodeID == nil); err != nil {
			return false, err
		}
	}

	db := database.GetDB()
	changed := false
	var turn *nodeConfigTurn
	defer func() {
		if turn != nil {
			turn.release()
		}
	}()
	if err := runSerializedTxThen(func(tx *gorm.DB) error {
		if database.ConnectionGeneration() != dbGen {
			return ErrDatabaseRestoring
		}
		var stored model.Inbound
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&stored, id).Error; err != nil {
			return err
		}
		if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, id); err != nil {
			return err
		}
		if differentInboundHosts(inbound.NodeID, stored.NodeID) || inbound.Tag != stored.Tag ||
			(enable && stored.StreamSettings != stream) {
			return inboundmove.ErrIdentityMismatch
		}
		inbound = &stored
		if inbound.Enable == enable {
			return nil
		}
		update := map[string]any{"enable": enable}
		if enable {
			if err := storedInboundCoreError(inbound); err != nil {
				return common.NewErrorf("Xray-core refuses this inbound: %v", err)
			}
		}
		// A restored, cloned or hand-edited row may reach activation with unchecked ports.
		if enable && inbound.NodeID == nil {
			settings := inbound.Settings
			if err := s.normalizeMtprotoXrayPort(tx, inbound, settings); err != nil {
				return err
			}
			if inbound.Settings != settings {
				update["settings"] = inbound.Settings
			}
			conflict, err := checkPortConflictTx(tx, inbound, id)
			if err != nil {
				return err
			}
			if conflict != nil {
				return common.NewError(conflict.String())
			}
		}
		if err := tx.Model(model.Inbound{}).Where("id = ?", id).Updates(update).Error; err != nil {
			return err
		}
		changed = true
		if inbound.NodeID != nil {
			if err := scopeRosterTx(tx, inbound); err != nil {
				return err
			}
			return (&NodeService{}).MarkNodeDirtyTx(tx, *inbound.NodeID)
		}
		return nil
	}, func() {
		if changed && inbound.NodeID != nil {
			turn = reserveNodeConfigTurn(*inbound.NodeID, id, nodeClientDelta)
		}
	}); err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	if localVirtual {
		inbound.Enable = enable
		if enable {
			if err := virtualTunnelStartInbound(inbound); err != nil {
				_ = database.GetDB().Model(&model.Inbound{}).Where("id = ?", id).Update("enable", false).Error
				return false, fmt.Errorf("failed to start tunnel: %w", err)
			}
		} else if err := virtualTunnelStopInbound(inbound.Id); err != nil {
			return false, fmt.Errorf("failed to stop tunnel: %w", err)
		}
		return false, nil
	}
	if inbound.NodeID == nil {
		xrayState.noteConfigChange()
	}
	inbound.Enable = enable
	if inbound.NodeID != nil && turn == nil {
		return false, nil
	}

	needRestart := false
	rt, push, _, perr := s.nodePushPlan(inbound)
	if perr != nil {
		return false, perr
	}

	// Remote nodes interpret DelInbound as a real row delete (it hits
	// panel/api/inbounds/del/:id on the remote), so toggling the enable
	// switch on a remote inbound used to wipe the row entirely (#4402).
	// PATCH the remote row via UpdateInbound instead — preserves the
	// settings/client history and just flips the enable flag.
	if inbound.NodeID != nil {
		if push {
			ctx, cancel := nodePushContext()
			defer cancel()
			if !turn.wait(ctx) || !turn.queue.acquireLive() {
				return false, nil
			}
			defer turn.queue.releaseLive()
			nodeID := *inbound.NodeID
			if err := checkNodeDeliveryPeer(ctx, db, rt, nodeID, dbGen); err != nil {
				if remote, ok := rt.(*runtime.Remote); ok {
					remote.ForgetPushedInbound(inbound.Tag)
				}
				return false, nil
			}
			sent, err := s.buildInboundForNodePush(db.WithContext(ctx), inbound)
			if err != nil {
				logger.Warningf("SetInboundEnable: prepare inbound %d for node %d: %v", inbound.Id, nodeID, err)
				return false, nil
			}
			if err := joinsOfNode(db.WithContext(ctx), nodeID).name(sent, false); err != nil {
				logger.Warningf("SetInboundEnable: read what node %d runs: %v", nodeID, err)
				return false, nil
			}
			if err := rt.UpdateInbound(ctx, sent, sent); err != nil {
				if remote, ok := rt.(*runtime.Remote); ok {
					remote.ForgetPushedInbound(inbound.Tag)
				}
				logger.Warning("SetInboundEnable: remote UpdateInbound on", rt.Name(), "failed:", err)
				if err := loosenInboundBase(ctx, sent, nodeID); err != nil {
					logger.Warningf("SetInboundEnable: record the attempt to push inbound %d to node %d: %v", inbound.Id, nodeID, err)
				}
			} else if rem, ok := rt.(*runtime.Remote); ok {
				if pErr := persistInboundDeliveredFingerprint(ctx, deliveredFingerprintGuard{
					inboundID:  inbound.Id,
					nodeID:     nodeID,
					generation: dbGen,
					remote:     rem,
					rosterMark: inbound.RosterRemovalMark,
				}, sent); pErr != nil {
					rem.ForgetPushedInbound(inbound.Tag)
					logger.Warningf("SetInboundEnable: persist delivered baseline for node %d inbound %d failed: %v", nodeID, inbound.Id, pErr)
				}
			}
		}
		return false, nil
	}

	if mtprotoRoutesThroughXray(inbound) {
		needRestart = true
	}

	if !push {
		if !enable {
			noteLocalXrayRevocation(inbound)
		}
		return true, nil
	}

	if err := rt.DelInbound(context.Background(), inbound); err != nil &&
		!strings.Contains(err.Error(), "not found") {
		logger.Debug("SetInboundEnable: DelInbound on", rt.Name(), "failed:", err)
		needRestart = true
	}
	if !enable {
		if needRestart {
			noteLocalXrayRevocation(inbound)
		}
		return needRestart, nil
	}

	runtimeInbound, err := s.buildInboundForLocalRuntime(db, inbound)
	if err != nil {
		logger.Debug("SetInboundEnable: build runtime config failed:", err)
		return true, nil
	}
	if err := rt.AddInbound(context.Background(), runtimeInbound); err != nil {
		logger.Debug("SetInboundEnable: AddInbound on", rt.Name(), "failed:", err)
		needRestart = true
	}
	return needRestart, nil
}

// existing holds the stored clients, or none across a protocol switch, where each needs the credential of
// the new protocol.
func validateUpdatedInboundClients(protocol model.Protocol, ssMethod string, clients, existing []model.Client, newProtocol bool) error {
	if err := validateClientsRenewal(clients); err != nil {
		return err
	}
	if err := validateClientsKeepAliveAgainstExisting(protocol, clients, existing); err != nil {
		return err
	}
	for _, client := range clients {
		if newProtocol {
			if err := validateNewClientCredentials(protocol, client); err != nil {
				return err
			}
			if protocol == model.Shadowsocks {
				if err := checkShadowsocksPassword(ssMethod, client); err != nil {
					return err
				}
			}
		}
		switch protocol {
		case model.Hysteria, model.MASQUE, model.TUIC:
			if err := validateClientProtocolCredentials(protocol, client); err != nil {
				return err
			}
		case model.WireGuard, model.AmneziaWG:
			if _, err := normalizeWireguardAllowedIPs(client.AllowedIPs); err != nil {
				return err
			}
		}
	}
	return validateTuicClientEmails(protocol, clients)
}

func (s *InboundService) UpdateInbound(inbound *model.Inbound) (*model.Inbound, bool, error) {
	return s.UpdateInboundContext(context.Background(), inbound)
}

func (s *InboundService) UpdateInboundContext(ctx context.Context, inbound *model.Inbound) (*model.Inbound, bool, error) {
	defer InvalidateSubData()
	var pushSum [32]byte
	if s.FromNodeSync {
		raw, _ := json.Marshal([]any{
			strings.TrimSpace(s.MasterGuid), inbound, inbound.RosterScoped, inbound.RemovedClients, inbound.RemovedStamps,
			inbound.NamesChanges, inbound.ChangedFields, inbound.ChangedClients, inbound.JoinedClients,
		})
		pushSum = sha256.Sum256(raw)
	}
	oldInbound, err := s.GetInbound(inbound.Id)
	if err != nil {
		return inbound, false, err
	}
	if s.FromNodeSync {
		inbound.Settings, _ = model.SettingsForOtherPanel(inbound.Settings)
	}
	var checkedAgainst model.Inbound
	mergesChanges := s.FromNodeSync && inbound.NamesChanges
	if mergesChanges {
		checkedAgainst = *oldInbound
		if err := keepUnclaimedParts(inbound, oldInbound); err != nil {
			return inbound, false, err
		}
	}
	canonicalizeSettingsNames(inbound)
	joined, err := s.takeJoinedClients(inbound, oldInbound)
	if err != nil {
		return inbound, false, err
	}
	legacyShareAddr := legacyMtprotoShareAddr(inbound)
	inbound.TrafficResetDay = normalizeTrafficResetDay(inbound.TrafficResetDay)
	// Normalize streamSettings based on protocol
	s.normalizeStreamSettings(inbound)
	if err := validateFinalMaskRealityCombo(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateFinalMaskXmc(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateFinalMaskSalamander(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateXDriveStorage(inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateXDriveInbound(string(inbound.Protocol), inbound.Settings, inbound.StreamSettings); err != nil {
		return inbound, false, err
	}
	if err := validateShadowsocks2022Inbound(inbound.Protocol, inbound.Settings); err != nil {
		return inbound, false, err
	}
	if err := validateVlessTestseed(string(inbound.Protocol), inbound.Settings); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := validateTunSettings(string(inbound.Protocol), inbound.Settings); err != nil {
		return inbound, false, err
	}
	if err := validateClientConfigAllowedIPs(inbound.Protocol, inbound.Settings); err != nil {
		return inbound, false, err
	}
	s.normalizeMtprotoSecret(inbound)

	// Restore the stored NodeID before any host-scoped check so a node inbound
	// stays scoped to its own node (the payload's nodeId is unreliable, often absent).
	requestedNodeID := inbound.NodeID
	inbound.NodeID = oldInbound.NodeID
	if (virtualtunnel.IsVirtualInboundProtocol(oldInbound.Protocol) || virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol)) &&
		oldInbound.Protocol != inbound.Protocol {
		return inbound, false, errors.New("virtual tunnel protocol can not be changed here")
	}
	if virtualtunnel.IsVirtualInboundProtocol(inbound.Protocol) && (inbound.NodeID != nil || requestedNodeID != nil) {
		return inbound, false, common.NewErrorf("%s inbounds cannot be assigned to a node", inbound.Protocol)
	}
	// Operator edits keep the persisted enable flag. Node pushes carry the desired flag.
	if !s.FromNodeSync {
		inbound.Enable = oldInbound.Enable
	}
	if err := s.validateNodeTrafficReset(inbound, oldInbound); err != nil {
		return inbound, false, err
	}
	if err := normalizeVlessFallbacks(inbound); err != nil {
		return nil, false, err
	}
	if err := normalizeTuicSettings(inbound); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if err := s.normalizeAmneziaWGSettings(inbound, oldInbound); err != nil {
		return inbound, false, err
	}
	inbound.SubSortIndex = normalizeSubSortIndex(inbound.SubSortIndex)

	if err := validateInboundEnvRefs(inbound); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
	}
	if s.FromNodeSync {
		if err := validatePushedInbound(database.GetDB(), inbound, oldInbound); err != nil {
			return inbound, false, err
		}
	}
	if err := validateEnabledInboundTLS(inbound); err != nil {
		return inbound, false, err
	}
	if err := validateInboundBuildInput(inbound); err != nil {
		return inbound, false, err
	}
	if err := validateInboundCoreBuild(inbound, oldInbound); err != nil {
		return inbound, false, err
	}
	if !s.FromNodeSync {
		if err := validateSingleUDPListener(inbound, oldInbound); err != nil {
			return inbound, false, err
		}
	}
	dropUnusableMixedIP(inbound)
	// The node assignment is the stored one, so only a protocol change can
	// introduce one; a row adopted from a node keeps the protocol it arrived with.
	if inbound.NodeID != nil && inbound.Protocol != oldInbound.Protocol {
		if err := checkNodeCanHostProtocol(database.GetDB(), *inbound.NodeID, inbound.Protocol); err != nil {
			return inbound, false, err
		}
	}
	if err := checkNodeKeepsProxyStream(database.GetDB(), inbound); err != nil {
		return inbound, false, wirecodec.WithInboundConfigRejection(err, wirecodec.InboundCapabilityUnsupported)
	}

	// Capture the pre-edit protocol and routing state before oldInbound is
	// overwritten with the new values further down, then ensure a routed
	// inbound keeps a stable egress port (reusing the one already stored).
	oldProtocol := oldInbound.Protocol
	oldRoutedMtproto := mtprotoRoutesThroughXray(oldInbound)
	if err := s.normalizeMtprotoXrayPort(database.GetDB(), inbound, oldInbound.Settings); err != nil {
		return inbound, false, err
	}

	tag := oldInbound.Tag
	oldBits := inboundTransports(oldInbound.Protocol, oldInbound.StreamSettings, oldInbound.Settings)
	oldPort := oldInbound.Port
	oldTagWasAuto := isAutoGeneratedTag(tag, oldPort, oldInbound.NodeID, oldBits)
	oldTagWasFormerAuto := isAutoGeneratedTag(tag, oldPort, oldInbound.NodeID, formerTagTransports(oldInbound))

	// Decode incoming payload off the serialized writer (#7652); skip it when
	// an existing push receipt already matches this pushSum (#7674).
	var (
		fields               map[string]any
		fieldsOK             bool
		incomingClients      []model.Client
		incomingClientsErr   error
		incomingDecoded      bool
		inboundVlessDecrypt  bool
		inboundCanEnableFlow bool
	)
	decodeIncoming := func() error {
		if incomingDecoded {
			return nil
		}
		fields, fieldsOK = settingsObject(inbound.Settings)
		if s.FromNodeSync && fieldsOK {
			if clients, ok := fields["clients"].([]any); ok {
				preChanged := false
				method, _ := fields["method"].(string)
				if regenerateMismatchedShadowsocksKeys(method, clients) {
					preChanged = true
					logger.Warning("Shadowsocks inbound", inbound.Id, "method change resized keys; regenerated mismatched client PSK(s)")
				}
				if inbound.DisableFlow && clearClientFlows(clients) {
					preChanged = true
				}
				if preChanged {
					encodedSettings, encErr := encodeSettings(fields)
					if encErr != nil {
						return encErr
					}
					inbound.Settings = encodedSettings
				}
			}
		}
		incomingClients, incomingClientsErr = ParseInboundSettingsClients(inbound.Settings)
		inboundVlessDecrypt = inbound.Protocol == model.VLESS && vlessDecryptionEnabled(inbound.Settings)
		inboundCanEnableFlow = !inbound.DisableFlow && inboundCanEnableTlsFlow(string(inbound.Protocol), inbound.StreamSettings, inbound.Settings)
		incomingDecoded = true
		return nil
	}
	likelyReceiptReplay := false
	if raw, ok := nodePushReceipt.Load(oldInbound.Id); s.FromNodeSync && ok {
		if rec, ok := raw.(*inboundPushReceipt); ok && rec.pushSum == pushSum && rec.committedState != ([32]byte{}) {
			likelyReceiptReplay = true
		}
	}
	if !likelyReceiptReplay {
		if err := decodeIncoming(); err != nil {
			return inbound, false, err
		}
	}

	var needRestart, fallbackChanged, mtprotoRoutingChanged, applyFailed bool
	var runningBefore model.Inbound
	var storedClientsSnapshot, newClientsSnapshot []model.Client
	var committedState [32]byte
	var switched pushedSwitches
	var postCommitApply func()
	var publishedReceipt, matchedReceipt *inboundPushReceipt

	txErr := runSerializedTxAdmitted(ctx, s.FromNodeSync, func(tx *gorm.DB) error {
		// Re-read inside the writer: a traffic tick since the read above moved the
		// counters and may have renewed or disabled clients.
		stored := &model.Inbound{}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(stored, inbound.Id).Error; err != nil {
			return err
		}
		if err := inboundmove.CheckInboundFence(tx.Statement.Context, tx, stored.Id); err != nil {
			return err
		}
		if differentInboundHosts(oldInbound.NodeID, stored.NodeID) {
			return inboundmove.ErrIdentityMismatch
		}
		if !s.FromNodeSync && stored.Enable != oldInbound.Enable {
			return common.NewError("Inbound enable state changed during the edit. Reload the inbound and try again.")
		}
		running := *stored
		oldInbound = stored
		if raw, ok := nodePushReceipt.Load(stored.Id); s.FromNodeSync && ok {
			if rec, ok := raw.(*inboundPushReceipt); ok && rec.pushSum == pushSum && rec.committedState != ([32]byte{}) && rec.committedState == inboundPushStateSum(tx, stored.Id) {
				matchedReceipt = rec
				return nil
			}
		}
		if err := joined.check(tx); err != nil {
			return err
		}
		if mergesChanges {
			if same, err := samePushedParts(checkedAgainst, *stored); err != nil {
				return err
			} else if !same {
				return errPushOutrun
			}
		}
		if err := decodeIncoming(); err != nil {
			return err
		}
		var storedClients []model.Client
		if stored.Settings == inbound.Settings && incomingClientsErr == nil {
			storedClients = slices.Clone(incomingClients)
		} else {
			var parseErr error
			storedClients, parseErr = ParseInboundSettingsClients(stored.Settings)
			if parseErr != nil {
				return parseErr
			}
		}
		kept := false
		var newClients []model.Client
		// The form posts back the clients and enable it loaded; both have their
		// own endpoints, so only a master's push may change them here.
		if !s.FromNodeSync {
			storedFields, storedOK := settingsObject(stored.Settings)
			if storedOK && fieldsOK && fields != nil && keepStoredClients(fields, storedFields) {
				kept = true
				newClients = slices.Clone(storedClients)
			}
		}
		if !kept {
			if incomingClientsErr != nil {
				return incomingClientsErr
			}
			newClients = incomingClients
		}
		var retained map[string]struct{}
		if s.FromNodeSync && inbound.RosterScoped && inbound.Protocol == stored.Protocol {
			if newClients, retained, err = s.keepUnremovedClients(tx, inbound, stored, fields, storedClients, newClients); err != nil {
				return err
			}
		}
		if s.FromNodeSync {
			entries, _ := fields["clients"].([]any)
			if newClients, switched, err = judgePushedSwitches(tx, strings.TrimSpace(s.MasterGuid),
				pushedSwitchStamps(s.NamesSwitches, inbound), entries, newClients, storedClients); err != nil {
				return err
			}
		}
		periodsMoved := false
		if !s.FromNodeSync {
			entries, _ := fields["clients"].([]any)
			if periodsMoved, err = keepRunningPeriods(tx, entries, newClients); err != nil {
				return err
			}
		}
		// On the clients actually saved: a protocol switch keeps the stored ones.
		var sameProtocolClients []model.Client
		if inbound.Protocol == stored.Protocol {
			sameProtocolClients = storedClients
		}
		newProtocol := inbound.Protocol != stored.Protocol && !s.FromNodeSync
		ssMethod, _ := fields["method"].(string)
		if err := validateUpdatedInboundClients(inbound.Protocol, ssMethod, newClients, sameProtocolClients, newProtocol); err != nil {
			return wirecodec.WithInboundConfigRejection(err, wirecodec.InboundValidationFailed)
		}
		clearFallbacks := s.ClearIncompatibleFallbacks && !s.FromNodeSync &&
			!inboundCanHostFallbacksWithDecryption(inbound.Protocol, inbound.StreamSettings, inboundVlessDecrypt)
		if !clearFallbacks {
			if err := validateVlessManagedFallbacksWithDecryption(tx, inbound.Id, inbound.Protocol, inboundVlessDecrypt); err != nil {
				return err
			}
		}
		conflict, cErr := checkPortConflictTx(tx, inbound, inbound.Id)
		if cErr != nil {
			return cErr
		}
		if conflict != nil {
			return wirecodec.WithInboundConfigRejection(common.NewError(conflict.String()), wirecodec.InboundPortConflict)
		}
		removedFallbacks := false
		if clearFallbacks {
			result := tx.Where("master_id = ?", inbound.Id).Delete(&model.InboundFallback{})
			if result.Error != nil {
				return result.Error
			}
			// The old runtime config still has those fallbacks. Do not treat this
			// update as a users-only change based on the now-empty database rows.
			removedFallbacks = result.RowsAffected > 0
		}
		if err := s.updateClientTraffics(tx, inbound.Id, storedClients, newClients); err != nil {
			return err
		}
		if err := database.SyncHostsFromExternalProxy(tx, inbound.Id, running.StreamSettings, inbound.StreamSettings); err != nil {
			return err
		}

		if clients, ok := fields["clients"].([]any); ok {
			changed := stampClientTimestamps(clients, storedClients, time.Now().Unix()*1000)

			// For form saves keepStoredClients may have swapped in stored clients;
			// node pushes already ran these pure steps off the writer.
			if !s.FromNodeSync {
				method, _ := fields["method"].(string)
				if regenerateMismatchedShadowsocksKeys(method, clients) {
					changed = true
					logger.Warning("Shadowsocks inbound", inbound.Id, "method change resized keys; regenerated mismatched client PSK(s)")
				}
				if inbound.DisableFlow && clearClientFlows(clients) {
					changed = true
				}
			}

			// Re-gate Vision now that the new stream/encryption is known; inbound.Settings still names the
			// saved top-level keys. A master did this before its push: here it undoes a flow it took away.
			if !s.FromNodeSync && inboundCanEnableFlow && s.restoreVisionFlow(tx, clients) {
				changed = true
			}

			if changed || kept || periodsMoved || len(switched.kept) > 0 {
				if inbound.Settings, err = encodeSettings(fields); err != nil {
					return err
				}
				if changed {
					if newClients, err = ParseInboundSettingsClients(inbound.Settings); err != nil {
						return err
					}
				}
			}
		} else if kept {
			if inbound.Settings, err = encodeSettings(fields); err != nil {
				return err
			}
		}

		oldInbound.Total = inbound.Total
		oldInbound.Remark = inbound.Remark
		oldInbound.SubSortIndex = inbound.SubSortIndex
		oldInbound.ExcludeFromSub = inbound.ExcludeFromSub
		oldInbound.Enable = inbound.Enable
		oldInbound.ExpiryTime = inbound.ExpiryTime
		// A schedule set on this panel runs by its clock; one that still manages the inbound sends its zone again.
		if !s.FromNodeSync && oldInbound.NodeID == nil &&
			(oldInbound.TrafficReset != inbound.TrafficReset || normalizeTrafficResetDay(oldInbound.TrafficResetDay) != inbound.TrafficResetDay) {
			oldInbound.TrafficResetZone = ""
		}
		oldInbound.TrafficReset = inbound.TrafficReset
		oldInbound.TrafficResetDay = inbound.TrafficResetDay
		if inbound.PreserveClientTraffic != nil {
			oldInbound.PreserveClientTraffic = inbound.PreserveClientTraffic
		}
		inbound.PreserveClientTraffic = oldInbound.PreserveClientTraffic
		if s.FromNodeSync && inbound.TrafficResetZone != "" {
			oldInbound.TrafficResetZone = inbound.TrafficResetZone
		}
		inbound.TrafficResetZone = oldInbound.TrafficResetZone
		oldInbound.Listen = inbound.Listen
		oldInbound.Port = inbound.Port
		oldInbound.Protocol = inbound.Protocol
		oldInbound.DisableFlow = inbound.DisableFlow
		oldInbound.Settings = inbound.Settings
		oldInbound.StreamSettings = inbound.StreamSettings
		oldInbound.Sniffing = inbound.Sniffing
		if strings.TrimSpace(inbound.ShareAddrStrategy) == "" {
			normalizeInboundShareAddress(oldInbound)
			inbound.ShareAddrStrategy = oldInbound.ShareAddrStrategy
			inbound.ShareAddr = oldInbound.ShareAddr
		} else {
			if err := normalizeInboundShareAddressStrict(inbound); err != nil {
				return err
			}
			oldInbound.ShareAddrStrategy = inbound.ShareAddrStrategy
			oldInbound.ShareAddr = inbound.ShareAddr
			if err := database.CreateHostFromMtprotoCustomShareAddr(tx, inbound.Id, legacyShareAddr); err != nil {
				return err
			}
		}
		// A tag of the former rule stays until the edit moves the inbound; a push keeps its master's tag.
		moved := inbound.Port != oldPort || inboundTransports(inbound.Protocol, inbound.StreamSettings, inbound.Settings) != oldBits
		if !s.FromNodeSync && inbound.Tag == tag && (oldTagWasAuto || oldTagWasFormerAuto && moved) {
			inbound.Tag = ""
		}
		resolvedTag, err := s.resolveInboundTag(inbound, inbound.Id)
		if err != nil {
			return err
		}
		oldInbound.Tag = resolvedTag
		inbound.Tag = oldInbound.Tag

		if oldInbound.NodeID == nil {
			rt, push, _, perr := s.nodePushPlan(oldInbound)
			if perr != nil {
				return perr
			}
			if !push {
				needRestart = true
			} else if servedOutsideXray(oldProtocol) || servedOutsideXray(oldInbound.Protocol) {
				oldSnapshot := *oldInbound
				oldSnapshot.Tag = tag
				oldSnapshot.Protocol = oldProtocol
				committedInbound := *oldInbound
				var runtimeSnap *runtimeInboundSnapshot
				pushable := true
				if inbound.Enable {
					var err2 error
					runtimeSnap, err2 = s.loadRuntimeInboundSnapshot(tx, oldInbound, clientEmailsFromClients(newClients), true)
					if err2 != nil {
						logger.Debug("Unable to prepare runtime inbound config:", err2)
						pushable = false
					}
				}
				newProtocolIsSidecar := servedOutsideXray(oldInbound.Protocol)
				if pushable {
					postCommitApply = func() {
						payload := &committedInbound
						if committedInbound.Enable {
							built, err2 := buildRuntimeInboundFromSnapshot(&committedInbound, runtimeSnap)
							if err2 != nil {
								logger.Debug("Unable to prepare runtime inbound config:", err2)
								if newProtocolIsSidecar {
									applyFailed = true
								} else {
									needRestart = true
								}
								return
							}
							payload = built
						}
						if err2 := rt.UpdateInbound(context.Background(), &oldSnapshot, payload); err2 == nil {
							logger.Debug("Updated inbound applied on", rt.Name(), ":", committedInbound.Tag)
						} else {
							logger.Debug("Unable to update inbound on", rt.Name(), ":", err2)
							if !newProtocolIsSidecar {
								needRestart = true
								if !isLocalXrayStoppedErr(err2) {
									applyFailed = true
								}
							} else {
								applyFailed = true
							}
						}
					}
				} else if newProtocolIsSidecar {
					applyFailed = true
				} else {
					needRestart = true
				}
			} else {
				oldSnapshot := *oldInbound
				oldSnapshot.Tag = tag
				committedInbound := *oldInbound
				runningCopy := running
				var runtimeSnap, runningSnap *runtimeInboundSnapshot
				if inbound.Enable {
					var err2 error
					runtimeSnap, err2 = s.loadRuntimeInboundSnapshot(tx, oldInbound, clientEmailsFromClients(newClients), true)
					if err2 != nil {
						logger.Debug("Unable to prepare runtime inbound config:", err2)
						needRestart = true
					}
				}
				if runtimeSnap != nil && running.Enable && !removedFallbacks {
					if running.Protocol == committedInbound.Protocol && running.Protocol != model.TUIC {
						runningSnap = &runtimeInboundSnapshot{fallbacks: runtimeSnap.fallbacks}
					} else {
						// Unbuildable means unknown running state: the rebuild below covers it.
						runningSnap, _ = s.loadRuntimeInboundSnapshot(tx, &running, clientEmailsFromClients(storedClients), false)
					}
				}
				postCommitApply = func() {
					var runtimeInbound, runningInbound *model.Inbound
					if committedInbound.Enable {
						if runtimeSnap == nil {
							applyFailed = true
							return
						}
						var err2 error
						runtimeInbound, err2 = buildRuntimeInboundFromSnapshot(&committedInbound, runtimeSnap)
						if err2 != nil {
							logger.Debug("Unable to prepare runtime inbound config:", err2)
							needRestart = true
							applyFailed = true
							return
						}
					}
					if runtimeInbound != nil && runningSnap != nil {
						runningInbound, _ = buildRuntimeInboundFromSnapshot(&runningCopy, runningSnap)
					}
					if runningInbound != nil && applyInboundUserOps(rt, runningInbound, runtimeInbound) {
						return
					}
					add := func() error { return rt.AddInbound(context.Background(), runtimeInbound) }
					if local, ok := rt.(*runtime.Local); ok && runtimeInbound != nil {
						var err error
						add, err = local.PrepareAddInbound(runtimeInbound)
						if err != nil {
							logger.Warning("Inbound", committedInbound.Tag, "cannot be replaced on", rt.Name(), "without a restart:", err)
							needRestart = true
							applyFailed = true
							return
						}
					}
					if err2 := rt.DelInbound(context.Background(), &oldSnapshot); err2 == nil {
						logger.Debug("Old inbound deleted on", rt.Name(), ":", tag)
					} else if runtimeInbound == nil && !strings.Contains(err2.Error(), "not found") {
						logger.Debug("Unable to delete disabled inbound on", rt.Name(), ":", err2)
						needRestart = true
						if !isLocalXrayStoppedErr(err2) {
							applyFailed = true
						}
					}
					if runtimeInbound == nil {
						return
					}
					if err2 := add(); err2 == nil {
						logger.Debug("Updated inbound added on", rt.Name(), ":", committedInbound.Tag)
					} else {
						logger.Debug("Unable to update inbound on", rt.Name(), ":", err2)
						needRestart = true
						if !isLocalXrayStoppedErr(err2) {
							applyFailed = true
						}
					}
				}
			}
		} else {
			nodeID := *oldInbound.NodeID
			if err := (&NodeService{}).EnsureInboundTagAllowedTx(tx, nodeID, oldInbound.Tag); err != nil {
				return err
			}
			if running.Tag != oldInbound.Tag {
				if err := unselectUntakenTagTx(tx, &running); err != nil {
					return err
				}
				if err := keepNodeInboundTagTx(tx, &running); err != nil {
					return err
				}
			}
		}

		if err := tx.Save(oldInbound).Error; err != nil {
			return err
		}
		// A master's running fallback was built from this child's listen, port and PROXY flag;
		// re-adding only the child would leave the master pointing at the old ones.
		fallbackChanged = false
		if fallbackTargetChanged(&running, oldInbound) {
			linked, err := s.fallbackService.HasDerivedFallbackTo(tx, oldInbound.Id)
			if err != nil {
				return err
			}
			if linked {
				needRestart = true
				fallbackChanged = true
			}
		}
		clientSync := s.clientSyncService()
		clientSync.retainedEmails = retained
		if s.FromNodeSync {
			clientSync.pushedOver = storedClients
		}
		if err := clientSync.SyncInbound(tx, oldInbound.Id, newClients); err != nil {
			return err
		}
		if err := noteClientSwitch(tx, switched.undone, true); err != nil {
			return err
		}
		if oldInbound.NodeID != nil {
			if err := (&NodeService{}).MarkNodeDirtyTx(tx, *oldInbound.NodeID); err != nil {
				return err
			}
		}
		// (Re)generate the Xray config whenever routing was or is now enabled, so
		// the egress SOCKS bridge is added, moved, or dropped to match the new
		// settings.
		mtprotoRoutingChanged = mtprotoRoutesThroughXray(inbound) || oldRoutedMtproto
		if mtprotoRoutingChanged {
			needRestart = true
		}
		if oldInbound.NodeID == nil {
			runningBefore = running
			storedClientsSnapshot = storedClients
			newClientsSnapshot = newClients
		}
		// A client kept off is judged again when the same push comes back.
		if s.FromNodeSync && len(switched.kept) == 0 && !mtprotoRoutesThroughXray(oldInbound) {
			committedState = inboundPushStateSum(tx, oldInbound.Id)
		}
		return nil
	}, func() {
		if matchedReceipt != nil {
			return
		}
		notePushedSwitchOffs(strings.TrimSpace(s.MasterGuid), switched.off)
		if committedState != ([32]byte{}) {
			publishedReceipt = &inboundPushReceipt{
				pushSum:        pushSum,
				committedState: committedState,
				done:           make(chan struct{}),
			}
			nodePushReceipt.Store(oldInbound.Id, publishedReceipt)
		} else {
			nodePushReceipt.Delete(oldInbound.Id)
		}
	})
	if txErr != nil {
		if publishedReceipt != nil {
			publishedReceipt.failed.Store(true)
			nodePushReceipt.CompareAndDelete(oldInbound.Id, publishedReceipt)
			close(publishedReceipt.done)
		}
		return inbound, false, txErr
	}
	if matchedReceipt != nil {
		select {
		case <-matchedReceipt.done:
		case <-ctx.Done():
			return inbound, false, ctx.Err()
		}
		if matchedReceipt.failed.Load() {
			return inbound, false, wirecodec.InboundApplyFailed
		}
		return oldInbound, false, nil
	}

	receiptOK := false
	if publishedReceipt != nil {
		defer func() {
			if !receiptOK {
				publishedReceipt.failed.Store(true)
				nodePushReceipt.CompareAndDelete(oldInbound.Id, publishedReceipt)
			}
			close(publishedReceipt.done)
		}()
	}
	InvalidateInboundSettingsCache(oldInbound.Id)
	var revokesAccess bool
	if inbound.NodeID == nil {
		xrayConfigChanged := fallbackChanged || mtprotoRoutingChanged || inboundXrayConfigChanged(&runningBefore, oldInbound, storedClientsSnapshot, newClientsSnapshot)
		if xrayConfigChanged {
			revokesAccess = inboundUpdateRevokesAccess(&runningBefore, oldInbound, storedClientsSnapshot, newClientsSnapshot)
			xrayState.noteConfigChange()
		}
	}
	if postCommitApply != nil {
		postCommitApply()
	}
	if revokesAccess && needRestart {
		noteLocalXrayRevocation(oldInbound)
	}
	// After the rename is committed, point any routing rules / loopback outbounds
	// in xrayTemplateConfig at the new tag (oldInbound.Tag now holds the resolved
	// new tag; tag holds the pre-edit one). Done post-commit so a sync failure
	// can't roll back the inbound edit.
	if tag != oldInbound.Tag {
		if routingChanged, syncErr := (&XraySettingService{}).PropagateInboundTagRename(tag, oldInbound.Tag); syncErr != nil {
			logger.Warning("UpdateInbound: sync routing on tag rename failed:", syncErr)
		} else if routingChanged {
			needRestart = true
		}
	}
	if needRestart && s.ArmRestart != nil {
		s.ArmRestart()
	}
	receiptOK = !applyFailed
	return inbound, needRestart, nil
}

type inboundPushReceipt struct {
	pushSum        [32]byte
	committedState [32]byte
	done           chan struct{}
	failed         atomic.Bool
}

func isLocalXrayStoppedErr(err error) bool {
	return err != nil && (errors.Is(err, xray.ErrXrayNotRunning) || strings.Contains(err.Error(), "local xray is not running"))
}

type inboundPushStateRow struct {
	InboundRevision   string  `gorm:"column:inbound_revision"`
	ClientID          *int    `gorm:"column:client_id"`
	FlowOverride      *string `gorm:"column:flow_override"`
	ClientRevision    *string `gorm:"column:client_revision"`
	ReplicaOwnerGuid  *string `gorm:"column:replica_owner_guid"`
	ReplicaProvenance *string `gorm:"column:replica_provenance"`
	TrafficID         *int    `gorm:"column:traffic_id"`
	TrafficInboundID  *int    `gorm:"column:traffic_inbound_id"`
	Enable            *bool   `gorm:"column:enable"`
	ExpiryTime        *int64  `gorm:"column:expiry_time"`
	Total             *int64  `gorm:"column:total"`
	Reset             *int    `gorm:"column:reset"`
	ResetDay          *int    `gorm:"column:reset_day"`
	ResetWeekday      *int    `gorm:"column:reset_weekday"`
	ResetMax          *int    `gorm:"column:reset_max"`
}

func inboundPushStateSum(tx *gorm.DB, id int) (sum [32]byte) {
	var rows []inboundPushStateRow
	if tx.Raw(`SELECT ib.snapshot_revision AS inbound_revision, ci.client_id AS client_id, ci.flow_override AS flow_override, c.snapshot_revision AS client_revision, c.replica_owner_guid AS replica_owner_guid, c.replica_provenance AS replica_provenance, ct.id AS traffic_id, ct.inbound_id AS traffic_inbound_id, ct.enable AS enable, ct.expiry_time AS expiry_time, ct.total AS total, ct.reset AS reset, ct.reset_day AS reset_day, ct.reset_weekday AS reset_weekday, ct.reset_max AS reset_max FROM inbounds ib LEFT JOIN client_inbounds ci ON ci.inbound_id = ib.id LEFT JOIN clients c ON c.id = ci.client_id LEFT JOIN client_traffics ct ON c.email <> '' AND ct.email = c.email WHERE ib.id = ? ORDER BY ci.client_id, ct.id`, id).Scan(&rows).Error == nil && len(rows) > 0 {
		raw, _ := json.Marshal([2]any{database.ConnectionGeneration(), rows})
		return sha256.Sum256(raw)
	}
	return sum
}

func inboundUpdateRevokesAccess(before, after *model.Inbound, beforeClients, afterClients []model.Client) bool {
	if !before.Enable {
		return false
	}
	if !after.Enable || before.Protocol != after.Protocol {
		return true
	}
	if len(beforeClients) <= len(afterClients) {
		allKept := true
		for i := range beforeClients {
			if clientEditRevokesAccess(&beforeClients[i], &afterClients[i]) {
				allKept = false
				break
			}
		}
		if allKept {
			return false
		}
	}
	nextByEmail := make(map[string]*model.Client, len(afterClients))
	var blankEnabled []*model.Client
	for i := range afterClients {
		if !afterClients[i].Enable {
			continue
		}
		if email := strings.ToLower(strings.TrimSpace(afterClients[i].Email)); email != "" {
			nextByEmail[email] = &afterClients[i]
		} else {
			blankEnabled = append(blankEnabled, &afterClients[i])
		}
	}
	for i := range beforeClients {
		oldC := &beforeClients[i]
		if !oldC.Enable {
			continue
		}
		if email := strings.ToLower(strings.TrimSpace(oldC.Email)); email != "" {
			newC, ok := nextByEmail[email]
			if !ok || clientEditRevokesAccess(oldC, newC) {
				return true
			}
			continue
		}
		matched := false
		for _, cand := range blankEnabled {
			if !clientEditRevokesAccess(oldC, cand) {
				matched = true
				break
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

func inboundXrayConfigChanged(before, after *model.Inbound, beforeClients, afterClients []model.Client) bool {
	if before.Enable != after.Enable ||
		before.DisableFlow != after.DisableFlow ||
		before.Port != after.Port ||
		before.Protocol != after.Protocol ||
		before.Tag != after.Tag ||
		before.Listen != after.Listen ||
		before.StreamSettings != after.StreamSettings ||
		before.Sniffing != after.Sniffing {
		return true
	}
	if len(beforeClients) != len(afterClients) {
		return true
	}
	for i := range beforeClients {
		if clientRuntimeConfigChanged(&beforeClients[i], &afterClients[i]) {
			return true
		}
	}
	if before.Settings == after.Settings {
		return false
	}
	return !inboundSettingsWithoutClientsEqual(before.Settings, after.Settings)
}

func inboundSettingsWithoutClientsEqual(a, b string) bool {
	var rawA, rawB map[string]json.RawMessage
	if json.Unmarshal([]byte(a), &rawA) != nil || json.Unmarshal([]byte(b), &rawB) != nil {
		return a == b
	}
	delete(rawA, "clients")
	delete(rawB, "clients")
	if len(rawA) != len(rawB) {
		return false
	}
	ma := make(map[string]any, len(rawA))
	mb := make(map[string]any, len(rawB))
	for k, va := range rawA {
		vb, ok := rawB[k]
		if !ok {
			return false
		}
		var decA, decB any
		if json.Unmarshal(va, &decA) != nil || json.Unmarshal(vb, &decB) != nil {
			return a == b
		}
		ma[k], mb[k] = decA, decB
	}
	ba, errA := json.Marshal(ma)
	bb, errB := json.Marshal(mb)
	return errA == nil && errB == nil && string(ba) == string(bb)
}

// servedOutsideXray: these protocols run under their own manager, whose update
// reconfigures in place where a Del+Add would drop every live session.
func servedOutsideXray(protocol model.Protocol) bool {
	return protocol == model.MTProto || protocol == model.TUIC || protocol == model.AmneziaWG
}

// applyLocalSidecar hands the manager of a servedOutsideXray inbound its current clients.
func (s *InboundService) applyLocalSidecar(inboundID int, protocol model.Protocol) {
	switch protocol {
	case model.MTProto:
		s.applyLocalMtproto(inboundID)
	case model.AmneziaWG:
		s.applyLocalAmneziaWG(inboundID)
	case model.TUIC:
		s.applyLocalTuic(inboundID)
	}
}

// applyInboundUserOps handles client-only changes in place, or returns false
// when the handler must be rebuilt.
func applyInboundUserOps(rt runtime.Runtime, running, next *model.Inbound) bool {
	diff, ok := xray.InboundUserOps(running.GenXrayInboundConfig(), next.GenXrayInboundConfig())
	if !ok {
		return false
	}
	if next.Protocol == model.WireGuard {
		if !diff.Empty() {
			if len(diff.RemovedUsers) > 0 {
				xrayState.noteLocalRevocation()
			}
			// Peers and the config snapshot move together, and now: a peer removed on a
			// node kept its tunnel until the node's next reconcile tick.
			(&XrayService{}).ReconcileNow()
		}
		return true
	}
	ctx := context.Background()
	for _, u := range diff.RemovedUsers {
		if err := rt.RemoveUser(ctx, next, u.Email); err != nil && !xray.IsMissingUserErr(err) {
			logger.Debug("Unable to remove client", u.Email, "in place on", rt.Name(), ":", err)
			return false
		}
	}
	for _, u := range diff.AddedUsers {
		err := rt.AddUser(ctx, next, u.User)
		if xray.IsUserExistsErr(err) {
			if err = rt.RemoveUser(ctx, next, u.Email); err == nil {
				err = rt.AddUser(ctx, next, u.User)
			}
		}
		if err != nil {
			logger.Debug("Unable to add client", u.Email, "in place on", rt.Name(), ":", err)
			return false
		}
	}
	logger.Debug("Inbound clients updated in place on", rt.Name(), ":", next.Tag)
	return true
}

// hostsManagedFallbacks reports that the fallback rules of inbound are rows of this panel.
func hostsManagedFallbacks(inbound *model.Inbound) bool {
	return inbound != nil && inbound.Id != 0 && (inbound.Protocol == model.VLESS || inbound.Protocol == model.Trojan)
}

func (s *InboundService) loadManagedFallbacksForBuild(tx *gorm.DB, inbound *model.Inbound) ([]map[string]any, error) {
	if !hostsManagedFallbacks(inbound) {
		return nil, nil
	}
	return s.fallbackService.BuildFallbacksJSON(tx, inbound.Id)
}

func resolveInboundFallbacksForBuild(built *model.Inbound, fallbacks []map[string]any) ([]map[string]any, error) {
	vlessDecryption := built.Protocol == model.VLESS && vlessDecryptionEnabled(built.Settings)
	if built.Protocol == model.VLESS && vlessDecryption && built.Id != 0 && len(fallbacks) > 0 {
		return nil, vlessFallbackConflict(built.Id)
	}
	if !inboundCanHostFallbacksWithDecryption(built.Protocol, built.StreamSettings, vlessDecryption) {
		return nil, nil
	}
	return fallbacks, nil
}

func attachFallbacksToSettings(settings map[string]any, fallbacks []map[string]any) {
	generic := make([]any, 0, len(fallbacks))
	for _, f := range fallbacks {
		generic = append(generic, f)
	}
	settings["fallbacks"] = generic
}

// A node mirrors this payload into its own DB, so every client must survive:
// filtering one out makes the node delete it, and the master then mirrors that.
func (s *InboundService) buildInboundForNodePush(tx *gorm.DB, inbound *model.Inbound) (*model.Inbound, error) {
	built, _, err := s.prepareInboundForNode(tx, inbound)
	return built, err
}

// prepareInboundForNode is buildInboundForNodePush. A rule to an inbound that is off leads nowhere there, but one the
// node has stays: without it the host is set up anew. unsure are the dests of those the base does not tell about.
func (s *InboundService) prepareInboundForNode(tx *gorm.DB, inbound *model.Inbound) (built *model.Inbound, unsure []string, err error) {
	built, idle, err := s.buildInboundForNode(tx, inbound)
	if err != nil || len(idle) == 0 {
		return built, nil, err
	}
	nodeID := 0
	if inbound.NodeID != nil {
		nodeID = *inbound.NodeID
	}
	onNode := func(ib *model.Inbound) bool {
		changed, _, named := runtime.InboundChanges(ib, nodeID)
		return named && !slices.Contains(changed, runtime.InboundPartProtocol)
	}
	if onNode(built) {
		return built, nil, nil
	}
	without, err := withFallbacksWhere(built, func(rule map[string]any) bool { return !slices.Contains(idle, ruleDest(rule)) })
	if err != nil || onNode(without) {
		return without, nil, err
	}
	return built, idle, nil
}

// buildInboundForNode is inbound with all of its fallback rules, and the dests of those that lead to an inbound that is off.
func (s *InboundService) buildInboundForNode(tx *gorm.DB, inbound *model.Inbound) (built *model.Inbound, idle []string, err error) {
	if inbound == nil {
		return nil, nil, fmt.Errorf("inbound is nil")
	}
	copied := *inbound
	built = &copied
	if err := normalizeVlessFallbacks(built); err != nil {
		return nil, nil, err
	}
	if !hostsManagedFallbacks(built) {
		return built, nil, nil
	}
	rules, idle, err := s.fallbackService.buildFallbacks(tx, built.Id)
	if err != nil {
		return nil, nil, err
	}
	rules, err = resolveInboundFallbacksForBuild(built, rules)
	if err != nil || len(rules) == 0 {
		return built, nil, err
	}
	built, err = withFallbacks(built, rules)
	return built, idle, err
}

// withFallbacks is built with these fallback rules in place of its own.
func withFallbacks(built *model.Inbound, rules []map[string]any) (*model.Inbound, error) {
	changed := *built
	settings := map[string]any{}
	if err := json.Unmarshal([]byte(built.Settings), &settings); err != nil {
		return nil, err
	}
	delete(settings, "fallbacks")
	if len(rules) > 0 {
		attachFallbacksToSettings(settings, rules)
	}
	encoded, err := json.MarshalIndent(settings, "", "  ")
	changed.Settings = string(encoded)
	return &changed, err
}

// withFallbacksWhere is built with only those of its fallback rules that keep takes.
func withFallbacksWhere(built *model.Inbound, keep func(rule map[string]any) bool) (*model.Inbound, error) {
	rules := settingsFallbacks(built.Settings)
	kept := slices.DeleteFunc(slices.Clone(rules), func(rule map[string]any) bool { return !keep(rule) })
	if len(kept) == len(rules) {
		return built, nil
	}
	return withFallbacks(built, kept)
}

// buildInboundAsHeld is the push of inbound as its node has it: a rule the node does not report is not there, and
// stays a difference until it is.
func (s *InboundService) buildInboundAsHeld(tx *gorm.DB, inbound *model.Inbound, reported string) (*model.Inbound, error) {
	built, _, err := s.buildInboundForNode(tx, inbound)
	if err != nil {
		return nil, err
	}
	held := settingsFallbacks(reported)
	return withFallbacksWhere(built, func(rule map[string]any) bool {
		return slices.ContainsFunc(held, func(r map[string]any) bool { return reflect.DeepEqual(r, rule) })
	})
}

// ruleDest is where rule leads, written as a node names it when it refuses the rule.
func ruleDest(rule map[string]any) string {
	for key, dest := range rule {
		if foldKey(key) == "dest" {
			return fmt.Sprint(dest)
		}
	}
	return ""
}

func settingsFallbacks(settings string) []map[string]any {
	var fields struct{ Fallbacks []map[string]any }
	if json.Unmarshal([]byte(settings), &fields) != nil {
		return nil
	}
	return fields.Fallbacks
}

// Strips disabled clients on top of the node payload. Safe only because the
// target here is an in-memory Xray/mtg config, not another panel's database.
func (s *InboundService) buildInboundForLocalRuntime(tx *gorm.DB, inbound *model.Inbound) (*model.Inbound, error) {
	return s.stripDisabledClients(tx, inbound, true)
}

type runtimeInboundSnapshot struct {
	fallbacks      []map[string]any
	disabled       map[string]struct{}
	tuicTrafficIDs map[string]int
}

func clientEmailsFromClients(clients []model.Client) []string {
	emails := make([]string, 0, len(clients))
	for i := range clients {
		emails = append(emails, clients[i].Email)
	}
	return emails
}

func (s *InboundService) loadRuntimeInboundSnapshot(tx *gorm.DB, inbound *model.Inbound, emails []string, byStatsRow bool) (*runtimeInboundSnapshot, error) {
	if inbound == nil {
		return nil, fmt.Errorf("inbound is nil")
	}
	fallbacks, err := s.loadManagedFallbacksForBuild(tx, inbound)
	if err != nil {
		return nil, err
	}
	snap := &runtimeInboundSnapshot{fallbacks: fallbacks}
	if byStatsRow && len(emails) > 0 {
		disabled, err := trafficDisabledEmails(tx, emails)
		if err != nil {
			return nil, err
		}
		snap.disabled = disabled
	}
	if inbound.Protocol == model.TUIC && len(emails) > 0 {
		snap.tuicTrafficIDs = make(map[string]int)
		for _, batch := range chunkStrings(emails, sqlInChunk) {
			var rows []xray.ClientTraffic
			if err := tx.Select("id", "email").Where("email IN ?", batch).Find(&rows).Error; err != nil {
				return nil, err
			}
			for _, row := range rows {
				snap.tuicTrafficIDs[row.Email] = row.Id
			}
		}
	}
	return snap, nil
}

func buildRuntimeInboundFromSnapshot(inbound *model.Inbound, snap *runtimeInboundSnapshot) (*model.Inbound, error) {
	if inbound == nil {
		return nil, fmt.Errorf("inbound is nil")
	}
	built := *inbound
	if err := normalizeVlessFallbacks(&built); err != nil {
		return nil, err
	}
	var snapFallbacks []map[string]any
	if snap != nil {
		snapFallbacks = snap.fallbacks
	}
	activeFallbacks, err := resolveInboundFallbacksForBuild(&built, snapFallbacks)
	if err != nil {
		return nil, err
	}
	settings := map[string]any{}
	if err := json.Unmarshal([]byte(built.Settings), &settings); err != nil {
		return nil, err
	}
	return buildRuntimeInboundFromParsed(&built, settings, activeFallbacks, snap)
}

func buildRuntimeInboundFromParsed(built *model.Inbound, settings map[string]any, activeFallbacks []map[string]any, snap *runtimeInboundSnapshot) (*model.Inbound, error) {
	if len(activeFallbacks) > 0 {
		attachFallbacksToSettings(settings, activeFallbacks)
	}
	clients, ok := settings["clients"].([]any)
	if !ok {
		if len(activeFallbacks) > 0 {
			modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
			if err != nil {
				return nil, err
			}
			built.Settings = string(modifiedSettings)
		}
		return built, nil
	}

	var disabled map[string]struct{}
	var trafficIDs map[string]int
	if snap != nil {
		disabled = snap.disabled
		trafficIDs = snap.tuicTrafficIDs
	}
	ssMethod, _ := settings["method"].(string)
	finalClients := make([]any, 0, len(clients))
	for _, client := range clients {
		c, ok := client.(map[string]any)
		if !ok {
			continue
		}
		email, _ := c["email"].(string)
		if _, off := disabled[email]; off {
			continue
		}
		if manualEnable, ok := c["enable"].(bool); ok && !manualEnable {
			continue
		}
		id, _ := c["id"].(string)
		password, _ := c["password"].(string)
		if err := clientCoreError(built.Protocol, ssMethod, id, password); err != nil {
			warnClientLeftOut(built.Tag, email, err)
			continue
		}
		if built.Protocol == model.VLESS {
			keepReadableVlessFields(built.Tag, email, c)
		}
		if built.Protocol == model.TUIC {
			delete(c, "traffic_id")
			if id := trafficIDs[email]; id > 0 {
				c["traffic_id"] = id
			}
		}
		finalClients = append(finalClients, c)
	}
	settings["clients"] = finalClients
	switch built.Protocol {
	case model.Shadowsocks:
		xray.LockShadowsocks2022(settings)
	case model.VLESS:
		// The core config never carries it. Dropped while decoded, the config
		// generator need not decode and re-encode every client to drop it itself.
		delete(settings, "encryption")
	}

	modifiedSettings, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, err
	}
	built.Settings = string(modifiedSettings)
	return built, nil
}

func (s *InboundService) stripDisabledClients(tx *gorm.DB, inbound *model.Inbound, byStatsRow bool) (*model.Inbound, error) {
	if inbound == nil {
		return nil, fmt.Errorf("inbound is nil")
	}
	built := *inbound
	if err := normalizeVlessFallbacks(&built); err != nil {
		return nil, err
	}
	settings := map[string]any{}
	if err := json.Unmarshal([]byte(built.Settings), &settings); err != nil {
		return nil, err
	}
	var emails []string
	if byStatsRow || built.Protocol == model.TUIC {
		if clients, ok := settings["clients"].([]any); ok {
			emails = make([]string, 0, len(clients))
			for _, client := range clients {
				if fields, ok := client.(map[string]any); ok {
					email, _ := fields["email"].(string)
					emails = append(emails, email)
				}
			}
		}
	}
	snap, err := s.loadRuntimeInboundSnapshot(tx, &built, emails, byStatsRow)
	if err != nil {
		return nil, err
	}
	activeFallbacks, err := resolveInboundFallbacksForBuild(&built, snap.fallbacks)
	if err != nil {
		return nil, err
	}
	return buildRuntimeInboundFromParsed(&built, settings, activeFallbacks, snap)
}

// updateClientTraffics syncs the ClientTraffic rows with the inbound's clients
// list: removes rows for emails that disappeared, inserts rows for newly-added
// emails. Uses sets for O(N) lookup — the previous nested-loop implementation
// was O(N²) and degraded into multi-second pauses on inbounds with thousands
// of clients (toggling, saving, or deleting any such inbound felt frozen).
func (s *InboundService) updateClientTraffics(tx *gorm.DB, inboundId int, oldClients, newClients []model.Client) error {
	// Email is the unique key for ClientTraffic rows. Clients without an
	// email have no stats row to sync — skip them on both sides instead of
	// risking a unique-constraint hit or accidental delete of an unrelated row.
	oldEmails := make(map[string]struct{}, len(oldClients))
	for i := range oldClients {
		if oldClients[i].Email == "" {
			continue
		}
		oldEmails[oldClients[i].Email] = struct{}{}
	}
	newEmails := make(map[string]struct{}, len(newClients))
	for i := range newClients {
		if newClients[i].Email == "" {
			continue
		}
		newEmails[newClients[i].Email] = struct{}{}
	}

	// Drop stats rows for removed emails — but not when a sibling inbound
	// still references the email, since the row is the shared accumulator.
	var removedIPs []string
	for i := range oldClients {
		email := oldClients[i].Email
		if email == "" {
			continue
		}
		if _, kept := newEmails[email]; kept {
			continue
		}
		stillUsed, err := s.emailUsedByOtherInbounds(tx, email, inboundId)
		if err != nil {
			return err
		}
		if stillUsed {
			continue
		}
		if err := s.DelClientStat(tx, email); err != nil {
			return err
		}
		removedIPs = append(removedIPs, email)
	}
	// The IP-limit job must not keep tracking removed clients (#4963).
	if err := s.delClientIPsByEmails(tx, removedIPs); err != nil {
		return err
	}
	keptEmails := make([]string, 0, len(newClients))
	keptClients := make(map[string]*model.Client, len(newClients))
	for i := range newClients {
		email := newClients[i].Email
		if email == "" {
			continue
		}
		if _, existed := oldEmails[email]; existed {
			keptEmails = append(keptEmails, email)
			keptClients[email] = &newClients[i]
			continue
		}
		if err := s.AddClientStat(tx, inboundId, &newClients[i]); err != nil {
			return err
		}
	}
	return s.updateDriftedClientStats(tx, keptEmails, keptClients)
}

func (s *InboundService) GetInboundTags() (string, error) {
	db := database.GetDB()
	var inboundTags []string
	err := db.Model(model.Inbound{}).Select("tag").Find(&inboundTags).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	tags, _ := json.Marshal(inboundTags)
	return string(tags), nil
}

func (s *InboundService) GetClientReverseTags() (string, error) {
	db := database.GetDB()
	var inbounds []model.Inbound
	err := db.Model(model.Inbound{}).Select("settings").Where("protocol = ?", "vless").Find(&inbounds).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "[]", err
	}

	tagSet := make(map[string]struct{})
	for _, inbound := range inbounds {
		var settings map[string]any
		if err := json.Unmarshal([]byte(inbound.Settings), &settings); err != nil {
			continue
		}
		clients, ok := settings["clients"].([]any)
		if !ok {
			continue
		}
		for _, client := range clients {
			clientMap, ok := client.(map[string]any)
			if !ok {
				continue
			}
			reverse, ok := clientMap["reverse"].(map[string]any)
			if !ok {
				continue
			}
			tag, _ := reverse["tag"].(string)
			tag = strings.TrimSpace(tag)
			if tag != "" {
				tagSet[tag] = struct{}{}
			}
		}
	}

	rawTags := make([]string, 0, len(tagSet))
	for tag := range tagSet {
		rawTags = append(rawTags, tag)
	}
	sort.Strings(rawTags)

	result, _ := json.Marshal(rawTags)
	return string(result), nil
}

func (s *InboundService) SearchInbounds(query string) ([]*model.Inbound, error) {
	db := database.GetDB()
	var inbounds []*model.Inbound
	err := db.Model(model.Inbound{}).Where("remark like ?", "%"+query+"%").Find(&inbounds).Error
	if err == nil {
		err = attachClientStats(db, inbounds)
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	return inbounds, nil
}
