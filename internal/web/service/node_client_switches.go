package service

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// clientSwitchNote records a switch of clients, in the transaction that makes it.
type clientSwitchNote func(tx *gorm.DB, emails []string, enable bool) error

// stampClientSwitch marks clients as switched by this panel's own admin, or for one, so that the panels managing
// this one can tell it from a cut-off by the limits here.
func stampClientSwitch(tx *gorm.DB, emails []string, enable bool) error {
	now := time.Now().UnixMilli()
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		if err := tx.Model(&xray.ClientTraffic{}).Where("email IN ?", batch).Updates(map[string]any{
			"switched_at": gorm.Expr(database.GreatestExpr("switched_at + 1", "?"), now), "switched_off": !enable,
		}).Error; err != nil {
			return err
		}
	}
	return nil
}

// noteClientSwitch is stampClientSwitch for a switch that also overrules those made on the nodes so far.
func noteClientSwitch(tx *gorm.DB, emails []string, enable bool) error {
	for _, batch := range chunkStrings(emails, sqlInChunk) {
		if err := tx.Model(&model.NodeClientSwitch{}).Where("email IN ?", batch).
			Updates(map[string]any{"known_at": gorm.Expr("told_at"), "off_here": false}).Error; err != nil {
			return err
		}
	}
	return stampClientSwitch(tx, emails, enable)
}

// pushedSwitchStamps reads the switches a pushed inbound knows of; nil is a panel of a build that does not say.
func pushedSwitchStamps(named bool, inbound *model.Inbound) map[string]int64 {
	if !named {
		return nil
	}
	known := make(map[string]int64, len(inbound.SwitchEmails))
	if len(inbound.SwitchStamps) == len(inbound.SwitchEmails) {
		for i, email := range inbound.SwitchEmails {
			known[email] = inbound.SwitchStamps[i]
		}
	}
	return known
}

// loadKnownSwitchesTx gives each inbound the switches made on its node that the next push of it may undo.
func loadKnownSwitchesTx(tx *gorm.DB, inbounds []*model.Inbound) error {
	byID := make(map[int]*model.Inbound, len(inbounds))
	for _, ib := range inbounds {
		if ib.NodeID != nil {
			ib.SwitchEmails, ib.SwitchStamps = nil, nil
			byID[ib.Id] = ib
		}
	}
	for _, batch := range chunkInts(slices.Sorted(maps.Keys(byID)), sqlInChunk) {
		var rows []struct {
			InboundID int
			Email     string
			KnownAt   int64
		}
		if err := tx.Table("node_client_switches sw").Select("ib.id AS inbound_id, sw.email, sw.known_at").
			Joins("JOIN clients c ON c.email = sw.email").
			Joins("JOIN client_inbounds ci ON ci.client_id = c.id").
			Joins("JOIN inbounds ib ON ib.id = ci.inbound_id AND ib.node_id = sw.node_id").
			Where("ib.id IN ? AND sw.known_at > 0", batch).Order("sw.email").Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			ib := byID[row.InboundID]
			ib.SwitchEmails, ib.SwitchStamps = append(ib.SwitchEmails, row.Email), append(ib.SwitchStamps, row.KnownAt)
		}
	}
	return nil
}

// updateUserOn sends a node one client, with the switch by the node's own admin that this panel knows of.
func updateUserOn(ctx context.Context, rt runtime.Runtime, ib *model.Inbound, email string, client model.Client) (runtime.ClientApplyResult, error) {
	if ib.NodeID != nil && client.Enable {
		over, err := clientsOverNodeLimit(database.GetDB(), *ib.NodeID)
		if err != nil {
			return runtime.ClientApplyResult{}, err
		}
		_, off := over[client.Email]
		client.Enable = !off
	}
	if ib.NodeID != nil && client.Enable {
		var known []int64
		if err := database.GetDB().Model(&model.NodeClientSwitch{}).Where("node_id = ? AND email = ?", *ib.NodeID, email).
			Pluck("known_at", &known).Error; err != nil {
			return runtime.ClientApplyResult{}, err
		}
		if len(known) > 0 {
			client.KnownSwitch = known[0]
		}
	}
	return rt.UpdateUser(ctx, ib, email, client)
}

// nodeSwitches judges, for one report of a node, the switches its own admin made there.
type nodeSwitches struct {
	nodeID    int
	rows      map[string]model.NodeClientSwitch
	changed   map[string]struct{}
	elsewhere map[string]struct{}
	// held are the clients the node's admin keeps off there while they are on here.
	held    map[string]struct{}
	on, off []string
}

func loadNodeSwitches(tx *gorm.DB, nodeID int, snap *runtime.TrafficSnapshot) (*nodeSwitches, error) {
	var stored []model.NodeClientSwitch
	if err := tx.Where("node_id = ?", nodeID).Find(&stored).Error; err != nil {
		return nil, err
	}
	switches := &nodeSwitches{
		nodeID: nodeID, rows: make(map[string]model.NodeClientSwitch, len(stored)), changed: map[string]struct{}{},
		held: map[string]struct{}{},
	}
	for _, row := range stored {
		switches.rows[row.Email] = row
	}
	for _, ib := range snap.Inbounds {
		if ib == nil {
			continue
		}
		for i := range ib.ClientStats {
			if cs := &ib.ClientStats[i]; cs.SwitchedAt > switches.rows[cs.Email].KnownAt && cs.SwitchedOff && !cs.Enable {
				switches.held[cs.Email] = struct{}{}
			}
		}
	}
	var err error
	switches.elsewhere, err = hostedElsewhere(tx, nodeID, switches.held)
	return switches, err
}

// judge takes over a switch of a client that runs only there: off, and on again if it is off here because of the
// node or of limits that allow it now. One that runs elsewhere too stays as it is here, and off there.
func (sw *nodeSwitches) judge(cs *xray.ClientTraffic, on, allowedBefore, allowed bool) (enable, taken bool) {
	row := sw.rows[cs.Email]
	if cs.SwitchedAt <= row.KnownAt {
		return on, false
	}
	row.NodeId, row.Email, row.ToldAt = sw.nodeID, cs.Email, cs.SwitchedAt
	enable = on
	_, shared := sw.elsewhere[cs.Email]
	switch offThere := cs.SwitchedOff && !cs.Enable; {
	case offThere && shared:
		if sw.rows[cs.Email] != row {
			sw.rows[cs.Email], sw.changed[cs.Email] = row, struct{}{}
		}
		return on, false
	case offThere && on:
		enable, row.OffHere = false, true
		sw.off = append(sw.off, cs.Email)
	case cs.Enable && !cs.SwitchedOff && !on && allowed && (row.OffHere || !allowedBefore):
		enable, row.OffHere = true, false
		sw.on = append(sw.on, cs.Email)
	}
	row.KnownAt = cs.SwitchedAt
	sw.rows[cs.Email], sw.changed[cs.Email] = row, struct{}{}
	delete(sw.held, cs.Email)
	return enable, enable != on
}

// adopt starts from the state in which this panel takes a client over from the node.
func (sw *nodeSwitches) adopt(cs *xray.ClientTraffic) {
	sw.rows[cs.Email] = model.NodeClientSwitch{
		NodeId: sw.nodeID, Email: cs.Email, ToldAt: cs.SwitchedAt, KnownAt: cs.SwitchedAt, OffHere: !cs.Enable,
	}
	if cs.SwitchedAt > 0 || !cs.Enable {
		sw.changed[cs.Email] = struct{}{}
	}
	delete(sw.held, cs.Email)
}

// save writes what judge decided, once the traffic rows hold the usage of the report.
func (sw *nodeSwitches) save(tx *gorm.DB) error {
	rows := make([]model.NodeClientSwitch, 0, len(sw.changed))
	for _, email := range slices.Sorted(maps.Keys(sw.changed)) {
		rows = append(rows, sw.rows[email])
	}
	if len(rows) > 0 {
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "node_id"}, {Name: "email"}},
			DoUpdates: clause.AssignmentColumns([]string{"told_at", "known_at", "off_here"}),
		}).CreateInBatches(rows, sqliteMaxVars/5).Error; err != nil {
			return err
		}
	}
	var log []model.ClientChangeLog
	for _, taken := range []struct {
		emails []string
		enable bool
	}{{sw.off, false}, {sw.on, true}} {
		for _, batch := range chunkStrings(taken.emails, sqlInChunk) {
			if err := tx.Model(&xray.ClientTraffic{}).Where("email IN ?", batch).Update("enable", taken.enable).Error; err != nil {
				return err
			}
		}
		if err := stampClientSwitch(tx, taken.emails, taken.enable); err != nil {
			return err
		}
		for _, email := range taken.emails {
			log = append(log, model.ClientChangeLog{
				Email: email, Field: "enable", Source: clientChangeSourceNode,
				OldValue: strconv.FormatBool(!taken.enable), NewValue: strconv.FormatBool(taken.enable),
			})
		}
	}
	return logClientChangesTx(tx, log)
}

// notHeld leaves out the clients a node keeps off because its own admin switched them off.
func (sw *nodeSwitches) notHeld(emails []string) []string {
	return slices.DeleteFunc(emails, func(email string) bool {
		_, held := sw.held[email]
		return held
	})
}

// clientsOffHere picks, out of clients a panel pushes as on, those that are off on another inbound here.
func clientsOffHere(tx *gorm.DB, pushed []model.Client) ([]model.Client, error) {
	byEmail := make(map[string]*model.Client, len(pushed))
	for i := range pushed {
		if email := strings.TrimSpace(pushed[i].Email); email != "" && pushed[i].Enable {
			byEmail[email] = &pushed[i]
		}
	}
	var off []model.Client
	for _, batch := range chunkStrings(slices.Sorted(maps.Keys(byEmail)), sqlInChunk) {
		var emails []string
		if err := tx.Model(&model.ClientRecord{}).Where("email IN ? AND enable = ?", batch, false).
			Where("EXISTS (SELECT 1 FROM client_inbounds ci WHERE ci.client_id = clients.id)").
			Order("email").Pluck("email", &emails).Error; err != nil {
			return nil, err
		}
		for _, email := range emails {
			off = append(off, *byEmail[email])
		}
	}
	return off, nil
}
