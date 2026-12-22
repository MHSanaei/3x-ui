package permission

import "testing"

func TestParseEncodeDropsUnknownKeys(t *testing.T) {
	set := Parse(`["inbounds.view","made.up","dashboard.view"]`)
	if !set.Has("inbounds.view") || set.Has("made.up") {
		t.Fatalf("parsed set = %v", set)
	}
	if got := Encode(set); got != `["dashboard.view","inbounds.view"]` {
		t.Fatalf("Encode = %s", got)
	}
}

func TestRequiredForMapsResourcesAndMethods(t *testing.T) {
	cases := []struct {
		path, method, want string
		mapped              bool
	}{
		{"/inbounds/list", "GET", InboundsView, true},
		{"/inbounds/add", "POST", InboundsEdit, true},
		{"/clients/del/email", "POST", ClientsEdit, true},
		{"/clients/onlines", "POST", ClientsView, true},
		{"/clients/onlinesByGuid", "POST", ClientsView, true},
		{"/clients/clientIpsByGuid", "POST", ClientsView, true},
		{"/clients/activeInbounds", "POST", ClientsView, true},
		{"/clients/lastOnline", "POST", ClientsView, true},
		{"/clients/ips/:email", "POST", ClientsView, true},
		{"/clients/hwids/:email", "POST", ClientsView, true},
		{"/clients/subLinks/lookup", "POST", ClientsView, true},
		{"/clients/renewalPreview", "POST", ClientsView, true},
		{"/server/status", "GET", DashboardView, true},
		{"/server/restartXrayService", "POST", SettingsEdit, true},
		{"/server/getDb", "GET", SettingsEdit, true},
		{"/setting/all", "GET", SettingsView, true},
		{"/openapi.json", "GET", APIDocsView, true},
		{"/admins/add", "POST", AdminsEdit, true},
		{"/unknown", "GET", "", false},
	}
	for _, tc := range cases {
		got, mapped := RequiredFor(tc.path, tc.method)
		if got != tc.want || mapped != tc.mapped {
			t.Errorf("RequiredFor(%q, %s) = %q, %v; want %q, %v", tc.path, tc.method, got, mapped, tc.want, tc.mapped)
		}
	}
}

func TestAllowsHonoursRole(t *testing.T) {
	set := Parse(`["inbounds.view"]`)
	if !Allows(RoleAdmin, set, InboundsEdit) {
		t.Fatal("admin was restricted")
	}
	if Allows(RoleOperator, set, InboundsEdit) {
		t.Fatal("operator edited without the key")
	}
	if !Allows(RoleOperator, set, InboundsView) {
		t.Fatal("operator lost a granted key")
	}
}
