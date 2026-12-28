package service

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"

	"gorm.io/gorm"
)

// panelListener is a TCP socket the panel itself holds on the host it runs on.
type panelListener struct {
	name string
	bind bindAddr
	port int
}

const (
	webListenerName = "web listener"
	subListenerName = "subscription listener"
)

// settingLookup returns a setting's stored value; "" stands for its default.
type settingLookup func(key string) (string, error)

// panelListenersFrom derives the sockets a set of settings opens the way web.Server
// and sub.Server read them: XUI_PORT beats webPort, subEnable gates the second.
func panelListenersFrom(get settingLookup) ([]panelListener, error) {
	read := func(key string) (string, error) {
		value, err := get(key)
		return effectiveSettingValue(key, value), err
	}
	webListen, err := get("webListen")
	if err != nil {
		return nil, err
	}
	webPort, overridden, overrideErr := config.GetPortOverride()
	if !overridden || overrideErr != nil {
		stored, err := read("webPort")
		if err != nil {
			return nil, err
		}
		if webPort, err = strconv.Atoi(stored); err != nil {
			return nil, common.NewErrorf("panel port %q is not a number", stored)
		}
	}
	listeners := []panelListener{{name: webListenerName, bind: bindAddr{listen: webListen}, port: webPort}}

	subEnable, err := read("subEnable")
	if err != nil {
		return nil, err
	}
	if enabled, err := strconv.ParseBool(subEnable); err != nil || !enabled {
		return listeners, nil
	}
	subListen, err := get("subListen")
	if err != nil {
		return nil, err
	}
	stored, err := read("subPort")
	if err != nil {
		return nil, err
	}
	subPort, err := strconv.Atoi(stored)
	if err != nil {
		return nil, common.NewErrorf("subscription port %q is not a number", stored)
	}
	return append(listeners, panelListener{name: subListenerName, bind: bindAddr{listen: subListen}, port: subPort}), nil
}

func livePanelListeners() ([]panelListener, error) {
	return panelListenersFrom((&SettingService{}).getString)
}

// claims reports whether the TCP bind of an inbound hosted on this panel lands on
// the listener's socket; a node-hosted row binds on another machine.
func (l panelListener) claims(ib *model.Inbound) bool {
	span := inboundPortSpan(ib)
	return ib.NodeID == nil && span.contains(l.port) &&
		collisionTransports(ib, span)&transportTCP != 0 &&
		listenOverlaps(l.bind, inboundBindAddr(ib))
}

func (l panelListener) conflict() *portConflictDetail {
	return &portConflictDetail{PanelListener: l.name, Listen: l.bind.listen, Port: l.port, Transports: transportTCP}
}

func panelListenerClaiming(listeners []panelListener, ib *model.Inbound) *panelListener {
	for i := range listeners {
		if listeners[i].claims(ib) {
			return &listeners[i]
		}
	}
	return nil
}

// checkPanelListenersFree refuses settings that put a panel socket on a local inbound
// row it did not already share one with. Disabled rows count: jobs re-enable them unchecked.
func checkPanelListenersFree(db *gorm.DB, next []panelListener) error {
	current, err := livePanelListeners()
	if err != nil {
		return err
	}
	return checkPanelListenersFreeFrom(db, current, next)
}

func checkPanelListenersFreeFrom(db *gorm.DB, current, next []panelListener) error {
	ports := make([]int, 0, len(next))
	for _, l := range next {
		ports = append(ports, l.port)
	}
	var rows []*model.Inbound
	if err := db.Model(model.Inbound{}).Where("node_id IS NULL AND (port IN ? OR protocol = ?)", ports, model.Tsubasa).
		Order("id").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		// A collision that predates the change must not hold every later save hostage.
		// Preserve that scalar rule, but a Tsubasa range must not let a second
		// listener newly collide just because another one already overlaps.
		if row.Protocol != model.Tsubasa && panelListenerClaiming(current, row) != nil {
			continue
		}
		for _, l := range next {
			if !l.claims(row) {
				continue
			}
			if row.Protocol == model.Tsubasa {
				already := false
				for _, old := range current {
					if old.name == l.name && old.port == l.port && old.claims(row) {
						already = true
						break
					}
				}
				if already {
					continue
				}
			}
			return common.NewErrorf("the panel's %s cannot use port %d: it is already used by inbound %s on %s",
				l.name, l.port, inboundLabel(row.Remark, row.Tag, row.Id), listenLabel(row.Listen))
		}
	}
	return nil
}

// PanelListenerCollisions describes each enabled local inbound that binds a socket the
// panel holds under the stored settings; Xray cannot start while one exists.
func (s *SettingService) PanelListenerCollisions() ([]string, error) {
	listeners, err := livePanelListeners()
	if err != nil {
		return nil, err
	}
	ports := make([]int, 0, len(listeners))
	for _, l := range listeners {
		ports = append(ports, l.port)
	}
	var rows []*model.Inbound
	if err := database.GetDB().Model(model.Inbound{}).
		Where("node_id IS NULL AND enable = ? AND (port IN ? OR protocol = ?)", true, ports, model.Tsubasa).
		Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	var collisions []string
	for _, row := range rows {
		if l := panelListenerClaiming(listeners, row); l != nil {
			collisions = append(collisions, "inbound "+inboundLabel(row.Remark, row.Tag, row.Id)+" cannot start: "+l.conflict().String())
		}
	}
	return collisions, nil
}

func allSettingListeners(all *entity.AllSetting) ([]panelListener, error) {
	values := map[string]string{
		"webListen": all.WebListen,
		"webPort":   strconv.Itoa(all.WebPort),
		"subEnable": strconv.FormatBool(all.SubEnable),
		"subListen": all.SubListen,
		"subPort":   strconv.Itoa(all.SubPort),
	}
	return panelListenersFrom(func(key string) (string, error) { return values[key], nil })
}

// checkListenerSetting is checkPanelListenersFree for one stored key about to change.
func (s *SettingService) checkListenerSetting(key, value string) error {
	next, err := panelListenersFrom(func(k string) (string, error) {
		if k == key {
			return value, nil
		}
		return s.getString(k)
	})
	if err != nil {
		return err
	}
	return checkPanelListenersFree(database.GetDB(), next)
}

// restoredSettingLookup answers with the value in force once a restore finishes:
// this machine's for a kept host-bound key, the backup's for everything else.
func restoredSettingLookup(imported map[string]string, kept hostBoundSnapshot) settingLookup {
	hostBound := make(map[string]struct{}, len(hostBoundSettingKeys))
	for _, key := range hostBoundSettingKeys {
		hostBound[key] = struct{}{}
	}
	return func(key string) (string, error) {
		if _, bound := hostBound[key]; bound && kept.taken {
			return kept.values[key], nil
		}
		return imported[key], nil
	}
}

// restoreListenerConflict refuses a backup whose enabled local inbound would bind a
// socket the restored panel holds: Xray cannot start beside it. Disabled rows pass.
func restoreListenerConflict(inbounds []*model.Inbound, settings map[string]string, kept hostBoundSnapshot) error {
	listeners, err := panelListenersFrom(restoredSettingLookup(settings, kept))
	if err != nil {
		return common.NewErrorf("This file cannot be imported: %v", err)
	}
	for _, ib := range inbounds {
		if !ib.Enable {
			continue
		}
		if l := panelListenerClaiming(listeners, ib); l != nil {
			return common.NewErrorf("Restore refused: inbound %s in this backup cannot start, %s. "+
				"Change the inbound's port or the panel's port, then restore again.",
				inboundLabel(ib.Remark, ib.Tag, ib.Id), l.conflict().String())
		}
	}
	return nil
}

func settingRowsByKey(rows []model.Setting) map[string]string {
	values := make(map[string]string, len(rows))
	for _, row := range rows {
		values[row.Key] = row.Value
	}
	return values
}

// checkSQLiteRestoreListeners runs restoreListenerConflict over a staged SQLite file.
func checkSQLiteRestoreListeners(dbPath string, kept hostBoundSnapshot) error {
	inbounds, settings, err := database.ReadSQLiteInboundsAndSettings(dbPath)
	if err != nil {
		return common.NewErrorf("This file cannot be imported: %v", err)
	}
	return restoreListenerConflict(inbounds, settingRowsByKey(settings), kept)
}

// checkListenAddressLocal refuses a listen address the host cannot bind: the panel
// would fail to start on it and take Xray down with it. Port 0 skips our own socket.
func checkListenAddressLocal(name, listen string) error {
	if listen == "" {
		return nil
	}
	ip := net.ParseIP(listen)
	if ip == nil {
		return common.NewErrorf("the panel's %s address %q is not a valid IP", name, listen)
	}
	if ip.IsUnspecified() {
		return nil
	}
	probe, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", net.JoinHostPort(listen, "0"))
	if err != nil {
		return fmt.Errorf("the panel's %s cannot listen on %s: %w; "+
			"use an address this server has, or leave it empty to listen on all addresses", name, listen, err)
	}
	return probe.Close()
}

// checkChangedListenAddresses probes only listeners that become active or move to a
// new address, so an unchanged stale one never blocks an unrelated save.
func checkChangedListenAddresses(current, next []panelListener) error {
	for _, n := range next {
		changed := true
		for _, c := range current {
			if c.name == n.name {
				changed = c.bind.listen != n.bind.listen
			}
		}
		if !changed {
			continue
		}
		if err := checkListenAddressLocal(n.name, n.bind.listen); err != nil {
			return err
		}
	}
	return nil
}
