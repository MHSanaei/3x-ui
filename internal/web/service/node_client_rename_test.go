package service

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"gorm.io/gorm"
)

const (
	renamedUUID = "11111111-1111-4111-8111-111111111111"
	secondUUID  = "22222222-2222-4222-8222-222222222222"
)

func subscriberEntry(email, id, subID string) string {
	return fmt.Sprintf(`{"email":%q,"id":%q,"subId":%q,"enable":true}`, email, id, subID)
}

func reportFromNode(t *testing.T, nodeID int, tag string, port int, stats []xray.ClientTraffic, entries ...string) {
	t.Helper()
	snap := &runtime.TrafficSnapshot{Inbounds: []*model.Inbound{{
		Tag: tag, Enable: true, Port: port, Protocol: model.VLESS, ClientStats: stats,
		Settings: `{"decryption":"none","clients":[` + strings.Join(entries, ",") + `]}`,
	}}}
	if _, err := (&InboundService{}).setRemoteTrafficLocked(nodeID, snap, false, false); err != nil {
		t.Fatal(err)
	}
}

func clientNamesOn(t *testing.T, db *gorm.DB, tag string) (listed, linked []string) {
	t.Helper()
	var ib model.Inbound
	if err := db.Where("tag = ?", tag).First(&ib).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := ParseInboundSettingsClients(ib.Settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range clients {
		listed = append(listed, c.Email)
	}
	if err := db.Table("clients").Joins("JOIN client_inbounds ci ON ci.client_id = clients.id").Where("ci.inbound_id = ?", ib.Id).
		Pluck("email", &linked).Error; err != nil {
		t.Fatal(err)
	}
	slices.Sort(listed)
	slices.Sort(linked)
	return listed, linked
}

// The client is renamed on the node's own panel, or by another master of the node.
func TestClientRenamedOnItsNodeKeepsItsPlace(t *testing.T) {
	db := initTrafficTestDB(t)
	for id, name := range map[int]string{1: "renames", 2: "another"} {
		seedNodeRow(t, db, &model.Node{Id: id, Name: name, Address: "127.0.0.1", Port: 2096 + id, ApiToken: "tok", Enable: true})
	}
	one, two := subscriberEntry("one", renamedUUID, "subone"), subscriberEntry("two", secondUUID, "subtwo")
	stay := subscriberEntry("stay", "33333333-3333-4333-8333-333333333333", "substay")
	for id, tag := range map[int]string{1: "on-1", 2: "on-2"} {
		createNodeInboundWithSettings(t, db, id, tag, 41000+id, `{"decryption":"none","clients":[]}`)
	}
	reportFromNode(t, 1, "on-1", 41001, []xray.ClientTraffic{{Email: "one", Enable: true, Up: 100, Down: 200}, {Email: "two", Enable: true}}, one, two, stay)
	reportFromNode(t, 1, "on-1", 41001, []xray.ClientTraffic{{Email: "one", Enable: true, Up: 150, Down: 300}, {Email: "two", Enable: true}}, one, two, stay)
	seedMasterInbound(t, db, "local", 41010, two)
	onAnother := nodeInboundID(t, db, "on-2")
	if err := db.Model(&model.Inbound{}).Where("id = ?", onAnother).Update("settings", `{"decryption":"none","clients":[`+two+`]}`).Error; err != nil {
		t.Fatal(err)
	}
	before := map[string]model.ClientRecord{"one": lookupClientRecord(t, "one"), "two": lookupClientRecord(t, "two")}
	if err := db.Create(&model.ClientInbound{ClientId: before["two"].Id, InboundId: onAnother}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Node{}).Where("id IN ?", []int{1, 2}).Update("config_dirty", false).Error; err != nil {
		t.Fatal(err)
	}

	uno, dos := subscriberEntry("uno", renamedUUID, "subone"), subscriberEntry("dos", secondUUID, "subtwo")
	reportFromNode(t, 1, "on-1", 41001, []xray.ClientTraffic{{Email: "uno", Enable: true, Up: 160, Down: 320}, {Email: "dos", Enable: true}}, uno, dos, stay)

	// The other servers know two by that name, so the node does not rename it for them.
	for tag, want := range map[string][]string{"on-1": {"stay", "two", "uno"}, "local": {"two"}, "on-2": {"two"}} {
		listed, linked := clientNamesOn(t, db, tag)
		if !slices.Equal(listed, want) || !slices.Equal(linked, want) {
			t.Errorf("%s: settings list %v, linked are %v, want %v", tag, listed, linked, want)
		}
	}
	for from, to := range map[string]string{"one": "uno", "two": "two"} {
		if got := lookupClientRecord(t, to); got.Id != before[from].Id || got.SubID != before[from].SubID {
			t.Errorf("%s is client %d with subscription %q, want %d and %q", to, got.Id, got.SubID, before[from].Id, before[from].SubID)
		}
	}
	var usage xray.ClientTraffic
	if err := db.Where("email = ?", "uno").Take(&usage).Error; err != nil || usage.Up != 60 || usage.Down != 120 {
		t.Errorf("usage of uno = %d/%d (%v), want 60/120: what it used as one and since", usage.Up, usage.Down, err)
	}
	var dirty []int
	if err := db.Model(&model.Node{}).Where("config_dirty = ?", true).Pluck("id", &dirty).Error; err != nil || len(dirty) > 0 {
		t.Errorf("nodes owed a push = %v (%v), want none", dirty, err)
	}
}

func TestClientsThatAreNotRenamed(t *testing.T) {
	one := subscriberEntry("one", renamedUUID, "subone")
	for _, tc := range []struct {
		name, elsewhere string
		reported        []string
		wantRecords     []string
	}{
		{"another client of the same subscription", "", []string{subscriberEntry("uno", secondUUID, "subone")}, []string{"one"}},
		{"the same credential under another subscription", "", []string{subscriberEntry("uno", renamedUUID, "subuno")}, []string{"one", "uno"}},
		{"a copy beside the client", "", []string{one, subscriberEntry("uno", renamedUUID, "subone")}, []string{"one"}},
		{"two clients in its place", "", []string{subscriberEntry("uno", renamedUUID, "subone"), subscriberEntry("eins", renamedUUID, "subone")}, []string{"one"}},
		{"a name another client has here", subscriberEntry("Uno", secondUUID, "subuno"), []string{subscriberEntry("uno", renamedUUID, "subone")}, []string{"Uno", "one"}},
		{"a name this panel does not allow", "", []string{subscriberEntry("u/no", renamedUUID, "subone")}, []string{"one"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := initTrafficTestDB(t)
			seedNodeRow(t, db, &model.Node{Id: 1, Name: "n1", Address: "127.0.0.1", Port: 2097, ApiToken: "tok", Enable: true})
			createNodeInboundWithSettings(t, db, 1, "on-1", 41001, `{"decryption":"none","clients":[]}`)
			reportFromNode(t, 1, "on-1", 41001, nil, one)
			id := lookupClientRecord(t, "one").Id
			if tc.elsewhere != "" {
				seedMasterInbound(t, db, "local", 41010, tc.elsewhere)
			}
			reportFromNode(t, 1, "on-1", 41001, nil, tc.reported...)
			var records []string
			if err := db.Model(&model.ClientRecord{}).Pluck("email", &records).Error; err != nil {
				t.Fatal(err)
			}
			slices.Sort(records)
			if !slices.Equal(records, tc.wantRecords) || lookupClientRecord(t, "one").Id != id {
				t.Fatalf("clients = %v, want %v", records, tc.wantRecords)
			}
		})
	}
}
