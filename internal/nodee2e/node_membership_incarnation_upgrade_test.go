package nodee2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"gorm.io/gorm/clause"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func TestNodeUpgradeBackfillsMembershipIncarnations(t *testing.T) {
	current := panelBinary(t)
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	if old == "" {
		t.Skip("requires the pre-incarnation node baseline")
	}
	master := newPanel(t, old, "pre-incarnation-master")
	peer := newPanel(t, old, "legacy-membership-peer")
	master.start()
	peer.start()
	const keep, remove = "upgrade-keep-ip", "upgrade-remove-client"
	port := freePort(t)
	peer.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("membership-upgrade", port, nil, vlessClient(keep), vlessClient(remove)))
	enrollTrafficNode(t, master, peer)
	eventually(t, settleTimeout, "legacy database has both memberships", func() (bool, string) {
		ib, ok := master.inboundOnPort(port)
		return ok && hasAll(ib.emails(), keep, remove), fmt.Sprint(ib.emails())
	})
	master.stop()
	peer.stop()

	now := time.Now().Unix()
	seed := func(p *panel, address string) {
		t.Helper()
		db, closeDB := p.openDB(false)
		defer closeDB()
		ips, err := model.MarshalClientIpEntries([]model.ClientIpEntry{{IP: address, Timestamp: now}})
		if err != nil {
			t.Fatal(err)
		}
		row := &model.InboundClientIps{ClientEmail: keep, Ips: ips}
		if err := db.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "client_email"}}, DoUpdates: clause.AssignmentColumns([]string{"ips"}),
		}).Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	legacyDB, closeLegacy := master.openDB(true)
	if legacyDB.Migrator().HasColumn(&model.ClientInbound{}, "incarnation") {
		closeLegacy()
		t.Fatal("master baseline already has the incarnation column")
	}
	var oldLinks int64
	err := legacyDB.Table("client_inbounds ci").Joins("JOIN clients c ON c.id = ci.client_id").
		Where("c.email IN ?", []string{keep, remove}).Count(&oldLinks).Error
	closeLegacy()
	if err != nil || oldLinks != 2 {
		t.Fatalf("persisted pre-column memberships = %d, %v", oldLinks, err)
	}
	const firstIP, secondIP = "192.0.2.41", "192.0.2.42"
	seed(master, firstIP)
	seed(peer, secondIP)

	master.upgrade(current)
	master.start()
	peer.start()
	masterDB, closeMaster := master.openDB(true)
	defer closeMaster()
	peerDB, closePeer := peer.openDB(true)
	defer closePeer()
	var identities []string
	if err := masterDB.Table("client_inbounds ci").Joins("JOIN clients c ON c.id = ci.client_id").
		Where("c.email IN ?", []string{keep, remove}).Order("c.email").Pluck("ci.incarnation", &identities).Error; err != nil ||
		len(identities) != 2 || identities[0] == "" || identities[1] == "" || identities[0] == identities[1] {
		t.Fatalf("upgrade did not initialize two distinct identities: %v", err)
	}
	eventually(t, settleTimeout, "IP union propagates from the upgraded master to the peer", func() (bool, string) {
		var hub, edge model.InboundClientIps
		if err := masterDB.Where("client_email = ?", keep).Take(&hub).Error; err != nil {
			return false, err.Error()
		}
		if err := peerDB.Where("client_email = ?", keep).Take(&edge).Error; err != nil {
			return false, err.Error()
		}
		hasUnion := func(row model.InboundClientIps) bool {
			var entries []model.ClientIpEntry
			if json.Unmarshal([]byte(row.Ips), &entries) != nil {
				return false
			}
			var addresses []string
			for _, entry := range entries {
				addresses = append(addresses, entry.IP)
			}
			return slices.Contains(addresses, firstIP) && slices.Contains(addresses, secondIP)
		}
		return hasUnion(hub) && hasUnion(edge), fmt.Sprintf("master=%s peer=%s", hub.Ips, edge.Ips)
	})
	var result struct{ Deleted, SkippedCount int }
	payload := master.call(http.MethodPost, "/panel/api/clients/bulkDel", map[string]any{"emails": []string{remove}})
	if err := json.Unmarshal(payload, &result); err != nil || result.Deleted != 1 || result.SkippedCount != 0 {
		t.Fatalf("bulk delete after upgrade = %s, %v", payload, err)
	}
	eventually(t, settleTimeout, "peer applies upgraded master's delete", func() (bool, string) {
		ib, ok := peer.inboundOnPort(port)
		var pending []model.NodePendingClientDelete
		if err := masterDB.Where("email = ?", remove).Find(&pending).Error; err != nil {
			return false, err.Error()
		}
		return ok && ib.client(keep) != nil && ib.client(remove) == nil && len(pending) == 0,
			fmt.Sprintf("peer clients=%v pending deletes=%d", ib.emails(), len(pending))
	})
}
