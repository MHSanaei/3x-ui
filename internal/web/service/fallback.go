package service

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"github.com/xtls/xray-core/infra/conf"
	"gorm.io/gorm"
)

type FallbackService struct{}

// FallbackInput is the payload shape POSTed by the inbound form.
type FallbackInput struct {
	ChildId   int    `json:"childId"`
	Name      string `json:"name"`
	Alpn      string `json:"alpn"`
	Path      string `json:"path"`
	Dest      string `json:"dest"`
	Xver      int    `json:"xver"`
	SortOrder int    `json:"sortOrder"`
}

// GetByMaster returns every fallback rule attached to the master inbound.
func (s *FallbackService) GetByMaster(masterId int) ([]model.InboundFallback, error) {
	var rows []model.InboundFallback
	err := database.GetDB().
		Where("master_id = ?", masterId).
		Order("sort_order ASC, id ASC").
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// GetParentForChild finds the first fallback rule that points at childId.
// Used by client-link generation: when a child inbound is attached as a
// fallback, its client links should advertise the master's address+port
// and TLS instead of the child's loopback listen.
func (s *FallbackService) GetParentForChild(childId int) (*model.InboundFallback, error) {
	var row model.InboundFallback
	err := database.GetDB().
		Where("child_id = ?", childId).
		Order("sort_order ASC, id ASC").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// SetByMaster replaces the master's entire fallback list atomically.
func (s *FallbackService) SetByMaster(masterId int, items []FallbackInput) error {
	return runSerializedTx(func(tx *gorm.DB) error {
		var master model.Inbound
		if err := tx.First(&master, masterId).Error; err != nil {
			return err
		}
		if len(items) > 0 && !inboundCanHostFallbacks(&master) {
			return fmt.Errorf("inbound %d cannot host fallbacks: use TCP with TLS/REALITY and disable VLESS decryption first", masterId)
		}
		if err := checkFallbackTargets(tx, &master, items); err != nil {
			return err
		}
		if err := tx.Where("master_id = ?", masterId).Delete(&model.InboundFallback{}).Error; err != nil {
			return err
		}
		for i, c := range items {
			childId := c.ChildId
			if childId == masterId {
				childId = 0
			}
			if childId <= 0 && strings.TrimSpace(c.Dest) == "" {
				continue
			}
			row := model.InboundFallback{
				MasterId:  masterId,
				ChildId:   childId,
				Name:      c.Name,
				Alpn:      c.Alpn,
				Path:      c.Path,
				Dest:      c.Dest,
				Xver:      c.Xver,
				SortOrder: c.SortOrder,
			}
			if row.SortOrder == 0 {
				row.SortOrder = i
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		built, err := s.BuildFallbacksJSON(tx, masterId)
		if err != nil {
			return err
		}
		if err := checkFallbacksBuild(built); err != nil || master.NodeID == nil {
			return err
		}
		return (&NodeService{}).MarkNodeDirtyTx(tx, *master.NodeID)
	})
}

// checkFallbackTargets refuses targets the host does not reach under their own address, as they run on another
// server, and any change while the host or a target is moved to one.
func checkFallbackTargets(tx *gorm.DB, host *model.Inbound, items []FallbackInput) error {
	ids := []int{host.Id}
	local := make(map[int]bool)
	for _, item := range items {
		if item.ChildId > 0 {
			ids = append(ids, item.ChildId)
			local[item.ChildId] = local[item.ChildId] || strings.TrimSpace(item.Dest) == ""
		}
	}
	onServer, err := inboundsOnServer(tx, host.NodeID, host.Id)
	if err != nil {
		return err
	}
	for _, batch := range chunkInts(ids, sqlInChunk) {
		if err := inboundmove.CheckInboundFences(tx.Statement.Context, tx, batch); err != nil {
			return err
		}
		var targets []model.Inbound
		if err := tx.Select("id", "remark", "tag", "node_id", "origin_node_guid").Where("id IN ?", batch).Order("id").Find(&targets).Error; err != nil {
			return err
		}
		for i := range targets {
			if target := &targets[i]; local[target.Id] && !onServer(target) {
				return fmt.Errorf("inbound %d (%s) runs on another server; set a destination that leads there, or choose an inbound on the same server", target.Id, cmp.Or(target.Remark, target.Tag))
			}
		}
	}
	return nil
}

// checkFallbacksBuild refuses a list the core would refuse at startup, for VLESS and Trojan alike.
func checkFallbacksBuild(built []map[string]any) error {
	if len(built) == 0 {
		return nil
	}
	raw, err := json.Marshal(built)
	if err != nil {
		return err
	}
	var fallbacks []*conf.VLessInboundFallback
	if err := json.Unmarshal(raw, &fallbacks); err != nil {
		return err
	}
	_, err = (&conf.VLessInboundConfig{Decryption: "none", Fallbacks: fallbacks}).Build()
	return err
}

// fallbackDest is where the core reaches a child inbound: its unix socket without the file mode
// that may follow the name, or its address.
func fallbackDest(child *model.Inbound) string {
	listen := strings.TrimSpace(child.Listen)
	if strings.HasPrefix(listen, "/") || strings.HasPrefix(listen, "@") {
		name, _, _ := strings.Cut(listen, ",")
		return name
	}
	listen = strings.Trim(listen, "[]")
	if listen == "" || listen == "0.0.0.0" || listen == "::" || listen == "::0" {
		listen = "127.0.0.1"
	}
	return net.JoinHostPort(listen, strconv.Itoa(child.Port))
}

// hostsOnNode are the inbounds of the node whose fallbacks are kept in rows.
func (s *FallbackService) hostsOnNode(tx *gorm.DB, nodeID int) (map[int]struct{}, error) {
	var ids []int
	if err := tx.Model(&model.InboundFallback{}).Distinct("master_id").
		Where("master_id IN (?)", tx.Model(&model.Inbound{}).Select("id").Where("node_id = ?", nodeID)).
		Pluck("master_id", &ids).Error; err != nil {
		return nil, err
	}
	hosts := make(map[int]struct{}, len(ids))
	for _, id := range ids {
		hosts[id] = struct{}{}
	}
	return hosts, nil
}

func (s *FallbackService) BuildFallbacksJSON(tx *gorm.DB, masterId int) ([]map[string]any, error) {
	all, _, err := s.buildFallbacks(tx, masterId)
	return all, err
}

// buildFallbacks also gives the rules without those that take their target from a child that is off.
func (s *FallbackService) buildFallbacks(tx *gorm.DB, masterId int) (all, serving []map[string]any, err error) {
	if tx == nil {
		tx = database.GetDB()
	}
	var rows []model.InboundFallback
	if err := tx.Where("master_id = ?", masterId).
		Order("sort_order ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, nil
	}

	childIds := make([]int, 0, len(rows))
	for i := range rows {
		childIds = append(childIds, rows[i].ChildId)
	}
	var children []model.Inbound
	if err := tx.Where("id IN ?", childIds).Find(&children).Error; err != nil {
		return nil, nil, err
	}
	byId := make(map[int]*model.Inbound, len(children))
	for i := range children {
		byId[children[i].Id] = &children[i]
	}

	all, serving = make([]map[string]any, 0, len(rows)), make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		serves := true
		dest := strings.TrimSpace(r.Dest)
		xver := r.Xver
		if dest == "" {
			child, ok := byId[r.ChildId]
			if !ok {
				continue
			}
			dest, serves = fallbackDest(child), child.Enable
			// A child that accepts PROXY protocol rejects a fallback without the header (#6835);
			// deriving it here keeps the row right through either order of toggling.
			if xver == 0 && acceptsProxyProtocol(child.StreamSettings) {
				xver = 1
			}
		}
		entry := map[string]any{
			"dest": dest,
		}
		if r.Name != "" {
			entry["name"] = r.Name
		}
		if r.Alpn != "" {
			entry["alpn"] = r.Alpn
		}
		if r.Path != "" {
			entry["path"] = r.Path
		}
		if xver > 0 {
			entry["xver"] = xver
		}
		all = append(all, entry)
		if serves {
			serving = append(serving, entry)
		}
	}
	return all, serving, nil
}

// forgetInboundTx drops the rules of an inbound that is deleted. It returns where inbounds fell back to it and
// have to be built again: node ids, 0 for this panel.
func (s *FallbackService) forgetInboundTx(tx *gorm.DB, id int) ([]int, error) {
	var servers []int
	if err := tx.Model(&model.Inbound{}).Distinct("COALESCE(node_id, 0)").
		Where("id <> ? AND id IN (?)", id, tx.Model(&model.InboundFallback{}).Select("master_id").Where("child_id = ? AND TRIM(dest) = ''", id)).
		Pluck("COALESCE(node_id, 0)", &servers).Error; err != nil {
		return nil, err
	}
	return servers, database.ForgetFallbacksTx(tx, "= ?", id)
}

// HasDerivedFallbackTo reports whether a master's fallback takes its dest and xver from childId.
func (s *FallbackService) HasDerivedFallbackTo(tx *gorm.DB, childId int) (bool, error) {
	var n int64
	err := tx.Model(&model.InboundFallback{}).Where("child_id = ? AND TRIM(dest) = ''", childId).Count(&n).Error
	return n > 0, err
}

// fallbackTargetChanged reports whether an edit changed what a derived fallback is built from.
func fallbackTargetChanged(before, after *model.Inbound) bool {
	return before.Listen != after.Listen || before.Port != after.Port ||
		acceptsProxyProtocol(before.StreamSettings) != acceptsProxyProtocol(after.StreamSettings)
}

// proxyProtocolTransportKey maps the transports whose settings carry acceptProxyProtocol;
// RAW is stored as tcp, older rows say raw.
var proxyProtocolTransportKey = map[string]string{
	"tcp":         "tcpSettings",
	"raw":         "tcpSettings",
	"ws":          "wsSettings",
	"httpupgrade": "httpupgradeSettings",
}

// acceptsProxyProtocol reports whether an inbound's listener expects a PROXY header, via
// sockopt or its transport, the two places xray-core wraps the listener.
func acceptsProxyProtocol(streamSettings string) bool {
	var stream map[string]any
	if json.Unmarshal([]byte(streamSettings), &stream) != nil {
		return false
	}
	if sockopt, _ := stream["sockopt"].(map[string]any); sockopt["acceptProxyProtocol"] == true {
		return true
	}
	network, _ := stream["network"].(string)
	key, ok := proxyProtocolTransportKey[strings.ToLower(network)]
	if !ok {
		return false
	}
	transport, _ := stream[key].(map[string]any)
	return transport["acceptProxyProtocol"] == true
}
