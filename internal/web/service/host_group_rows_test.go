package service

import (
	"slices"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func addHostGroup(t *testing.T, group entity.HostGroup) *entity.HostGroup {
	t.Helper()
	rows, err := (&HostService{}).AddHostGroup(&group)
	if err != nil {
		t.Fatalf("AddHostGroup: %v", err)
	}
	return hostGroup(t, rows[0].GroupId)
}

func hostGroup(t *testing.T, groupId string) *entity.HostGroup {
	t.Helper()
	group, err := (&HostService{}).GetHostGroup(groupId)
	if err != nil {
		t.Fatalf("GetHostGroup %q: %v", groupId, err)
	}
	return group
}

func rowPlaces(t *testing.T, groupId string) []string {
	t.Helper()
	var rows []*model.Host
	if err := database.GetDB().Where("group_id = ?", groupId).Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	places := make([]string, 0, len(rows))
	for _, row := range rows {
		places = append(places, formatHostAddr(row.Address, row.Port))
	}
	return places
}

// TestHostGroupPortIsTheOneEveryAddressHas: an address without a port uses the port of its inbound. The
// group showed the port of its first row, and saving it unchanged gave that port to all of them.
func TestHostGroupPortIsTheOneEveryAddressHas(t *testing.T) {
	for _, tc := range []struct {
		name  string
		port  int
		hosts []string
		want  int
		rows  []string
	}{
		{"one address without a port", 0, []string{"a.example:443", "b.example"}, 0, []string{"a.example:443", "b.example"}},
		{"different ports", 0, []string{"a.example:443", "b.example:8443"}, 0, []string{"a.example:443", "b.example:8443"}},
		{"one port for all", 443, []string{"a.example", "b.example"}, 443, []string{"a.example:443", "b.example:443"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupConflictDB(t)
			ib := mkNodeInbound(t, 4600, model.VLESS, `{"clients":[]}`)
			group := addHostGroup(t, entity.HostGroup{InboundIds: []int{ib.Id}, Remark: "cdn", Hosts: tc.hosts, Port: tc.port})
			if group.Port != tc.want {
				t.Errorf("group port = %d, want %d", group.Port, tc.want)
			}
			if _, err := (&HostService{}).UpdateHostGroup(group.GroupId, group); err != nil {
				t.Fatal(err)
			}
			if got := rowPlaces(t, group.GroupId); !slices.Equal(got, tc.rows) {
				t.Errorf("addresses after an unchanged save = %v, want %v", got, tc.rows)
			}
		})
	}
}

func TestHostGroupStoresAnAddressOncePerInbound(t *testing.T) {
	setupConflictDB(t)
	ib := mkNodeInbound(t, 4600, model.VLESS, `{"clients":[]}`)
	group := addHostGroup(t, entity.HostGroup{
		InboundIds: []int{ib.Id, ib.Id}, Remark: "cdn", Port: 443, Hosts: []string{"a.example", " a.example:443 ", "a.example:8443"},
	})
	if got, want := rowPlaces(t, group.GroupId), []string{"a.example:443", "a.example:8443"}; !slices.Equal(got, want) {
		t.Errorf("stored addresses = %v, want %v", got, want)
	}
}

// TestAddHostGroupRefusesAnIdInUse: the rows joined the group that has the id, and its next save
// gave them its settings.
func TestAddHostGroupRefusesAnIdInUse(t *testing.T) {
	setupConflictDB(t)
	ib := mkNodeInbound(t, 4600, model.VLESS, `{"clients":[]}`)
	group := addHostGroup(t, entity.HostGroup{GroupId: "cdn", InboundIds: []int{ib.Id}, Remark: "cdn", Hosts: []string{"a.example"}})
	again := *group
	again.Hosts = []string{"b.example"}
	if _, err := (&HostService{}).AddHostGroup(&again); err == nil || strings.TrimSpace(err.Error()) != "host group already exists" {
		t.Errorf("err = %v, want host group already exists", err)
	}
	if got := rowPlaces(t, "cdn"); !slices.Equal(got, []string{"a.example"}) {
		t.Errorf("addresses = %v, want the group as it was", got)
	}
}

func TestHostGroupWritesRefuseAnUnknownGroup(t *testing.T) {
	svc := &HostService{}
	for name, write := range map[string]func() error{
		"delete":       func() error { return svc.DeleteHostGroup("gone") },
		"delete many":  func() error { return svc.DeleteHostsGroup([]string{"gone", "lost"}) },
		"disable":      func() error { return svc.SetHostGroupEnable("gone", false) },
		"disable many": func() error { return svc.SetHostsGroupEnable([]string{"gone", "lost"}, false) },
	} {
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			if err := write(); err == nil || strings.TrimSpace(err.Error()) != "host not found" {
				t.Errorf("err = %v, want host not found", err)
			}
		})
	}
}

// TestMoveInboundSniGivesTheInboundItsOwnHostGroup: a group is one set of settings, and the page shows
// its first row. With the new SNI left in the shared group, its next save undid the move.
func TestMoveInboundSniGivesTheInboundItsOwnHostGroup(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	moved := mkNodeInbound(t, 4600, model.VLESS, `{"clients":[]}`)
	other := mkNodeInbound(t, 4601, model.VLESS, `{"clients":[]}`)
	group := addHostGroup(t, entity.HostGroup{
		InboundIds: []int{other.Id, moved.Id}, Remark: "cdn", Hosts: []string{"a.example", "b.example"}, Sni: "old.example",
	})
	if err := (&ClientService{}).CreateGroup("vip", []string{group.GroupId}); err != nil {
		t.Fatal(err)
	}
	var before []model.Host
	if err := db.Where("inbound_id = ?", moved.Id).Order("id").Find(&before).Error; err != nil {
		t.Fatal(err)
	}

	svc := &HostService{}
	if err := svc.MoveInboundSni(moved.Id, []string{"old.example"}, "new.example"); err != nil {
		t.Fatal(err)
	}
	groups, err := svc.GetHosts()
	if err != nil || len(groups) != 2 {
		t.Fatalf("host groups = %+v, %v; want the inbound moved out of the shared one", groups, err)
	}
	for _, g := range groups {
		if _, err := svc.UpdateHostGroup(g.GroupId, g); err != nil {
			t.Fatal(err)
		}
	}
	for id, sni := range map[int]string{moved.Id: "new.example", other.Id: "old.example"} {
		var rows []model.Host
		if err := db.Where("inbound_id = ?", id).Order("id").Find(&rows).Error; err != nil || len(rows) != 2 {
			t.Fatalf("rows of inbound %d = %+v, %v", id, rows, err)
		}
		for i, row := range rows {
			if row.Sni != sni || id == moved.Id && row.Id != before[i].Id {
				t.Errorf("inbound %d row = id %d sni %q, want the same row with %q", id, row.Id, row.Sni, sni)
			}
		}
	}
	summary, err := (&ClientService{}).ListGroups()
	if err != nil || len(findGroupSummary(summary, "vip").HostGroupIds) != 2 {
		t.Errorf("host rules of vip = %+v, %v; want both parts of the group it had", summary, err)
	}
}

// TestAdoptedHostGroupStaysApartFromOneWithTheSameId: ids are unique on one panel only. Joined, a save
// of the local group rewrote the addresses the node had sent.
func TestAdoptedHostGroupStaysApartFromOneWithTheSameId(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	local := mkNodeInbound(t, 4600, model.VLESS, `{"clients":[]}`)
	addHostGroup(t, entity.HostGroup{GroupId: "cdn", InboundIds: []int{local.Id}, Remark: "ours", Hosts: []string{"ours.example"}})
	const nodeID = 60
	if err := db.Create(&model.Node{Id: nodeID, Name: "n", Address: "10.0.0.6", Port: 2053, ApiToken: "t", Guid: "n-guid"}).Error; err != nil {
		t.Fatal(err)
	}
	inbound := func(id, port int, tag string) *model.Inbound {
		return &model.Inbound{Id: id, Tag: tag, Enable: true, Port: port, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	}
	theirs := &entity.HostGroup{GroupId: "cdn", InboundIds: []int{1, 2}, Hosts: []string{"theirs.example:443", "bare.example"}, Port: 443, Remark: "theirs"}
	svc := &InboundService{}
	for _, inbounds := range [][]*model.Inbound{{inbound(1, 443, "n-1")}, {inbound(1, 443, "n-1"), inbound(2, 444, "n-2")}} {
		if _, err := svc.setRemoteTrafficLocked(nodeID, &runtime.TrafficSnapshot{Inbounds: inbounds, HostGroups: []*entity.HostGroup{theirs}}, false, false); err != nil {
			t.Fatal(err)
		}
	}

	groups, err := (&HostService{}).GetHosts()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, g := range groups {
		got[g.Remark] = append(got[g.Remark], strings.Join(g.Hosts, ","))
	}
	if len(groups) != 2 || !slices.Equal(got["ours"], []string{"ours.example"}) || !slices.Equal(got["theirs"], []string{"theirs.example:443,bare.example"}) {
		t.Errorf("host groups = %v, want one of ours and one of the node's for both of its inbounds", got)
	}
}

// TestHostGroupRefusesAVlessRouteNoLinkCanCarry: the subscription leaves out a route it cannot read, so
// a mistyped one was stored and its links silently took another way.
func TestHostGroupRefusesAVlessRouteNoLinkCanCarry(t *testing.T) {
	setupConflictDB(t)
	seedInboundConflict(t, "route", "", 443, model.VLESS, "", `{"clients":[]}`)
	svc := &HostService{}
	group := addHostGroup(t, entity.HostGroup{InboundIds: []int{1}, Hosts: []string{"a.example"}, VlessRoute: " 443 "})

	const want = "vlessRoute must be a number from 0 to 65535"
	for _, route := range []string{"65536", "-1", "+443", "fast"} {
		bad := entity.HostGroup{InboundIds: []int{1}, Hosts: []string{"b.example"}, VlessRoute: route}
		if _, err := svc.AddHostGroup(&bad); err == nil || err.Error() != want {
			t.Errorf("adding route %q: error = %v, want %q", route, err, want)
		}
		if _, err := svc.UpdateHostGroup(group.GroupId, &bad); err == nil || err.Error() != want {
			t.Errorf("updating to route %q: error = %v, want %q", route, err, want)
		}
	}
}

// A range bracketed around its address alone is the same range: it was stored with the brackets and came
// back inside a second pair, which the next port change cut in the middle.
func TestHostGroupReturnsABracketedRangeItCanRead(t *testing.T) {
	setupConflictDB(t)
	ib := mkInbound(t, 47310, model.VLESS, `{"clients":[]}`)
	svc := &HostService{}
	const want = "[2001:db8::/64]:443"
	rows, err := svc.AddHostGroup(&entity.HostGroup{InboundIds: []int{ib.Id}, Remark: "range", Hosts: []string{"[2001:db8::]/64:443"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := hostGroup(t, rows[0].GroupId).Hosts; !slices.Equal(got, []string{want}) {
		t.Errorf("hosts = %q, want %q", got, want)
	}

	// A row an older build stored is the same place: saving the group keeps its id.
	if err := database.GetDB().Model(rows[0]).Update("address", "[2001:db8::]/64").Error; err != nil {
		t.Fatal(err)
	}
	group := hostGroup(t, rows[0].GroupId)
	if !slices.Equal(group.Hosts, []string{want}) {
		t.Errorf("hosts of an older row = %q, want %q", group.Hosts, want)
	}
	group.Hosts = []string{"new.example:443", want}
	if _, err := svc.UpdateHostGroup(group.GroupId, group); err != nil {
		t.Fatal(err)
	}
	var kept model.Host
	if err := database.GetDB().First(&kept, rows[0].Id).Error; err != nil || kept.Address != "2001:db8::/64" {
		t.Errorf("row %d is now %q (%v), want it to stay the range", rows[0].Id, kept.Address, err)
	}
}
