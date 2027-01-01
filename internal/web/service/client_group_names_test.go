package service

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func groupNames(t *testing.T, svc *ClientService) string {
	t.Helper()
	rows, err := svc.ListGroups()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Name)
	}
	return strings.Join(names, " ")
}

func TestGroupWritesRefuseAGroupThatIsNotThere(t *testing.T) {
	svc := &ClientService{}
	for _, tc := range []struct {
		name  string
		write func() error
		want  string
	}{
		{"rename", func() error { _, err := svc.RenameGroup("gone", "new"); return err }, "group not found"},
		{"rename with host rules", func() error { _, err := svc.UpdateGroup("gone", "new", nil); return err }, "group not found"},
		{"host rules", func() error { _, err := svc.SetGroupHostGroups("gone", nil); return err }, "group not found"},
		{"reset", func() error { return svc.ResetGroupTraffic("gone") }, "group not found"},
		{"rename onto another group", func() error { _, err := svc.RenameGroup("VIP", "staff"); return err }, "group already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTrafficTestDB(t)
			for _, name := range []string{"VIP", "Staff"} {
				if err := svc.CreateGroup(name, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.write(); err == nil || err.Error() != tc.want {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if got := groupNames(t, svc); got != "Staff VIP" {
				t.Errorf("groups = %q, want the two that were there", got)
			}
		})
	}
}

// TestRenameGroupFindsItInAnyCase: names differ by more than case, so "vip" is the group VIP, and a
// rename that only changes its case does not collide with itself.
func TestRenameGroupFindsItInAnyCase(t *testing.T) {
	initTrafficTestDB(t)
	svc := &ClientService{}
	if err := svc.CreateGroup("VIP", nil); err != nil {
		t.Fatal(err)
	}
	seedGroupedClient(t, "alice", "VIP", 0, 0)

	if affected, err := svc.RenameGroup("vip", "Vip"); err != nil || affected != 1 {
		t.Fatalf("rename = %d, %v; want its one client", affected, err)
	}
	var rec model.ClientRecord
	if err := database.GetDB().Where("email = ?", "alice").First(&rec).Error; err != nil {
		t.Fatal(err)
	}
	if got := groupNames(t, svc); got != "Vip" || rec.Group != "Vip" {
		t.Errorf("groups = %q, client in %q; want both Vip", got, rec.Group)
	}
}

// TestGroupFilterTakesNamesWithACommaInQuotes: the filter is a CSV list, and split on every comma it
// looked for groups that do not exist.
func TestGroupFilterTakesNamesWithACommaInQuotes(t *testing.T) {
	initTrafficTestDB(t)
	svc := &ClientService{}
	for email, group := range map[string]string{"a": "Berlin, Mitte", "b": "Berlin", "c": `the "old" ones`, "d": "vip"} {
		seedGroupedClient(t, email, group, 0, 0)
	}
	for filter, want := range map[string]string{
		`"Berlin, Mitte"`:          "a",
		`vip, "berlin, mitte"`:     "a d",
		`"the ""old"" ones",vip`:   "c d",
		`the "old" ones`:           "c",
		`Berlin,,vip`:              "b d",
		`"Berlin, Mitte",Berlin,x`: "a b",
	} {
		page, err := svc.ListPaged(&InboundService{}, &SettingService{}, ClientPageParams{Page: 1, PageSize: 10, Group: filter, Sort: "email"})
		if err != nil {
			t.Fatal(err)
		}
		emails := make([]string, 0, len(page.Items))
		for _, item := range page.Items {
			emails = append(emails, item.Email)
		}
		if got := strings.Join(emails, " "); got != want {
			t.Errorf("group=%s lists %q, want %q", filter, got, want)
		}
	}
}

// TestInboundFilterWithoutAUsableIdListsNobody: the page sends an id no inbound has when the chosen
// nodes host none. It was dropped, and the filter with it, so "select all" took every client.
func TestInboundFilterWithoutAUsableIdListsNobody(t *testing.T) {
	initTrafficTestDB(t)
	svc := &ClientService{}
	seedGroupedClient(t, "alice", "", 0, 0)
	for filter, want := range map[string]int{"-1": 0, "x": 0, "": 1, " ": 1} {
		page, err := svc.ListPaged(&InboundService{}, &SettingService{}, ClientPageParams{Page: 1, PageSize: 10, Inbound: filter})
		if err != nil || len(page.Items) != want || page.Filtered != want {
			t.Errorf("inbound=%q lists %+v, %v; want %d clients", filter, page, err, want)
		}
	}
}

// TestGroupWritesPreferTheExactName: older versions let a rename store "vip" beside "VIP", and
// deleting the empty one took the clients of the other out of their group.
func TestGroupWritesPreferTheExactName(t *testing.T) {
	svc := &ClientService{}
	for _, tc := range []struct {
		name  string
		write func() error
		want  string
	}{
		{"delete", func() error { _, err := svc.DeleteGroup("vip"); return err }, "VIP"},
		{"rename", func() error { _, err := svc.RenameGroup("vip", "staff"); return err }, "staff VIP"},
		{"reset", func() error { return svc.ResetGroupTraffic("vip") }, "VIP vip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTrafficTestDB(t)
			for _, name := range []string{"VIP", "vip"} {
				if err := database.GetDB().Create(&model.ClientGroup{Name: name}).Error; err != nil {
					t.Fatal(err)
				}
			}
			seedGroupedClient(t, "alice", "VIP", 10, 10)

			if err := tc.write(); err != nil {
				t.Fatal(err)
			}
			if got := groupNames(t, svc); got != tc.want {
				t.Errorf("groups = %q, want %q", got, tc.want)
			}
			rows, err := svc.ListGroups()
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.Name == "VIP" && (row.ClientCount != 1 || row.TrafficUsed != 20) {
					t.Errorf("VIP = %+v, want its client and its 20 bytes untouched", row)
				}
			}
		})
	}
}
