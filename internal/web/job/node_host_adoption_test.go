package job

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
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

// The host settings of a node's inbound are taken over with the inbound and never again.
func TestInboundWaitsForItsHostSettings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		// waits is whether the inbound is left for a later poll.
		waits bool
	}{
		{"the node fails to answer", http.StatusBadGateway, true},
		{"the node is too old to have them", http.StatusNotFound, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "master.db"))
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
			t.Cleanup(func() { runtime.SetManager(nil) })
			db := database.GetDB()

			hostsStatus, listed := http.StatusOK, []*model.Inbound{
				{Id: 1, Tag: "known", Port: 29443, Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true, Up: 10, CounterEpoch: 1},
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
					if hostsStatus != http.StatusOK {
						w.WriteHeader(hostsStatus)
						return
					}
					payload = []*entity.HostGroup{{GroupId: "g", InboundIds: []int{2}, Hosts: []string{"cdn.example.com:8443"}, Security: "tls", Sni: "sni.example.com"}}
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
			poll := func() (inbounds []model.Inbound, adoptedAt int64) {
				t.Helper()
				job := NewNodeTrafficSyncJob()
				job.Run()
				job.workers.Wait()
				job.Close()
				if err := db.Order("id").Find(&inbounds).Error; err != nil {
					t.Fatal(err)
				}
				var row model.Node
				if err := db.Take(&row, node.Id).Error; err != nil {
					t.Fatal(err)
				}
				return inbounds, row.InboundsAdoptedAt
			}

			hostsStatus = tc.status
			got, adoptedAt := poll()
			if tc.waits == (len(got) == 1) || tc.waits == (adoptedAt != 0) {
				t.Fatalf("first poll: %d inbounds, first import noted = %v, want waiting = %v", len(got), adoptedAt != 0, tc.waits)
			}
			if !tc.waits {
				return
			}
			hostsStatus = http.StatusOK
			if got, adoptedAt = poll(); len(got) != 1 || adoptedAt == 0 {
				t.Fatalf("once the node answers: %d inbounds, first import noted = %v", len(got), adoptedAt != 0)
			}

			hostsStatus = tc.status
			listed[0].Up = 25
			listed = append(listed, &model.Inbound{Id: 2, Tag: "new", Port: 29444, Protocol: model.VLESS, Settings: `{"clients":[]}`, Enable: true})
			if got, _ = poll(); len(got) != 1 || got[0].Up != 25 {
				t.Fatalf("while the new inbound waits: %d inbounds, the known one used %d, want 1 and 25", len(got), got[0].Up)
			}
			hostsStatus = http.StatusOK
			if got, _ = poll(); len(got) != 2 {
				t.Fatalf("%d inbounds, want 2", len(got))
			}
			var hosts []model.Host
			if err := db.Where("inbound_id = ?", got[1].Id).Find(&hosts).Error; err != nil {
				t.Fatal(err)
			}
			if len(hosts) != 1 || hosts[0].Address != "cdn.example.com" || hosts[0].Sni != "sni.example.com" {
				t.Fatalf("host settings of the new inbound = %+v, want those of the node", hosts)
			}
		})
	}
}
