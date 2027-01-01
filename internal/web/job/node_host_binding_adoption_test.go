package job

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/entity"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// A client bound to host rules on the node is bound to the rows they become here, not to whatever has those ids.
func TestAdoptedClientsKeepTheirHostRules(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(nil) })
	db := database.GetDB()
	mine := &model.Inbound{Tag: "mine", Port: 28443, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(mine).Error; err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"a.example.com", "b.example.com", "c.example.com"} {
		if err := db.Create(&model.Host{InboundId: mine.Id, GroupId: address, Address: address}).Error; err != nil {
			t.Fatal(err)
		}
	}

	listed := []*model.Inbound{
		{Id: 1, Tag: "one", Port: 29443, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[
			{"email":"both","id":"c8d1c6a6-9a0f-4a59-8b4c-0f0d3e2b7a01","enable":true,"clientHostRuleIds":[2,3]},
			{"email":"free","id":"c8d1c6a6-9a0f-4a59-8b4c-0f0d3e2b7a02","enable":true}]}`},
		{Id: 2, Tag: "two", Port: 29444, Protocol: model.VLESS, Enable: true, Settings: `{"clients":[
			{"email":"both","id":"c8d1c6a6-9a0f-4a59-8b4c-0f0d3e2b7a01","enable":true,"clientHostRuleIds":[2,3]}]}`},
	}
	// How a node up to v3.13.5 names an IPv6 range saved as [2001:db8::]/64:443.
	const olderRange = "[[2001:db8::]/64]:443"
	groups := []*entity.HostGroup{
		{GroupId: "g1", InboundIds: []int{1}, Hosts: []string{"h1.example.com:443", olderRange}, Rows: []entity.HostRowRef{
			{Id: 1, InboundId: 1, Host: "h1.example.com:443"}, {Id: 2, InboundId: 1, Host: olderRange},
		}},
		{GroupId: "g2", InboundIds: []int{1, 2}, Hosts: []string{"h3.example.com"}, Rows: []entity.HostRowRef{
			{Id: 3, InboundId: 2, Host: "h3.example.com"}, {Id: 5, InboundId: 1, Host: "h3.example.com"},
		}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload any = []any{}
		switch {
		case strings.HasSuffix(r.URL.Path, "/inbounds/trafficSnapshot"), strings.HasSuffix(r.URL.Path, "/inbounds/catalog"):
			w.WriteHeader(http.StatusNotFound)
			return
		case strings.HasSuffix(r.URL.Path, "/inbounds/list"):
			payload = listed
		case strings.HasSuffix(r.URL.Path, "/hosts/list"):
			payload = groups
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": payload})
	}))
	t.Cleanup(server.Close)
	addr, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(addr.Port())
	node := model.Node{Name: "n", Scheme: "http", Address: addr.Hostname(), Port: port, BasePath: "/", ApiToken: "fixture", Enable: true, Status: "online", AllowPrivateAddress: true}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		job := NewNodeTrafficSyncJob()
		job.Run()
		job.workers.Wait()
		job.Close()
	}
	bound := func(email string) []string {
		t.Helper()
		var record model.ClientRecord
		if err := db.Where("email = ?", email).Take(&record).Error; err != nil {
			t.Fatal(err)
		}
		places := []string{}
		if err := db.Table("hosts").Joins("JOIN inbounds ON inbounds.id = hosts.inbound_id").Where("hosts.id IN ?", append([]int{0}, record.ClientHostRuleIds...)).
			Order("address, inbounds.port").Pluck("inbounds.port || ' ' || address", &places).Error; err != nil {
			t.Fatal(err)
		}
		return places
	}

	poll()
	if got := bound("both"); !slices.Equal(got, []string{"29443 2001:db8::/64", "29444 h3.example.com"}) {
		t.Errorf("both is bound to %q, want the two hosts it is bound to on the node", got)
	}
	if got := bound("free"); len(got) != 0 {
		t.Errorf("free is bound to %q", got)
	}
	// Later reports still carry the node's ids; the binding here is this panel's own by then.
	listed[0].Remark = "edited"
	listed = append(listed, &model.Inbound{Id: 3, Tag: "three", Port: 29445, Protocol: model.VLESS, Enable: true, Settings: strings.ReplaceAll(listed[1].Settings, "[2,3]", "[2,3,4]")})
	groups = append(groups, &entity.HostGroup{GroupId: "g3", InboundIds: []int{3}, Hosts: []string{"h4.example.com"}, Rows: []entity.HostRowRef{{Id: 4, InboundId: 3, Host: "h4.example.com"}}})
	poll()
	if got := bound("both"); !slices.Equal(got, []string{"29443 2001:db8::/64", "29444 h3.example.com", "29445 h4.example.com"}) {
		t.Errorf("after an edit and a new inbound on the node both is bound to %q", got)
	}
}
