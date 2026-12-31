package sub

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const limitedNode = 7

// limitOnNode moves an inbound to the node and gives the client of tag a limit there with used of 100 bytes spent.
func limitOnNode(t *testing.T, ib *model.Inbound, tag string, used int64) {
	t.Helper()
	db := database.GetDB()
	var client model.ClientRecord
	if err := db.Where("email = ?", tag+"@e").Take(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Save(&model.Node{Id: limitedNode, Name: "cdn", Address: "cdn.example.com", Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(ib).Update("node_id", limitedNode).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientNodeLimit{ClientId: client.Id, NodeId: limitedNode, Total: 100, Down: used}).Error; err != nil {
		t.Fatal(err)
	}
}

// Two clients of one subscription are on the node and one of them used up its limit there.
func TestSubscriptionLeavesOutServersOfAUsedUpNodeLimit(t *testing.T) {
	const mainID, cdnID = "11111111-2222-4333-8444-000000024401", "11111111-2222-4333-8444-000000024402"
	render := map[string]func() (string, error){
		"raw": func() (string, error) {
			links, _, _, _, err := NewSubService("").GetSubs("s1", "req.example.com")
			return strings.Join(links, "\n"), err
		},
		"json": func() (string, error) {
			out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", true)
			return out, err
		},
		"clash": func() (string, error) {
			out, _, err := NewSubClashService(false, "", false, NewSubService("")).GetClash("s1", "req.example.com")
			return out, err
		},
	}
	for _, mode := range []string{"legacy", "hosts-first"} {
		for _, tc := range []struct {
			name           string
			used           int64
			mainOn, cdnOwn int
		}{{"within the limit", 99, 2, 1}, {"used up", 100, 1, 1}} {
			t.Run(mode+", "+tc.name, func(t *testing.T) {
				seedSubDB(t)
				setHostSortMode(t, mode)
				elsewhere := seedSubInbound(t, "s1", "main", 24401, 1, tcpTLSStream)
				if err := database.GetDB().Model(elsewhere).Update("node_id", limitedNode+1).Error; err != nil {
					t.Fatal(err)
				}
				cdn := seedSubInbound(t, "s1", "cdn", 24402, 2, tcpTLSStream)
				limitOnNode(t, cdn, "main", tc.used)
				var main model.ClientRecord
				if err := database.GetDB().Where("email = ?", "main@e").Take(&main).Error; err != nil {
					t.Fatal(err)
				}
				if err := database.GetDB().Create(&model.ClientInbound{ClientId: main.Id, InboundId: cdn.Id}).Error; err != nil {
					t.Fatal(err)
				}
				for format, get := range render {
					out, err := get()
					if err != nil {
						t.Fatalf("%s: %v", format, err)
					}
					if got, own := strings.Count(out, mainID), strings.Count(out, cdnID); got != tc.mainOn || own != tc.cdnOwn {
						t.Errorf("%s has %d servers of the limited client and %d of the other, want %d and %d:\n%s", format, got, own, tc.mainOn, tc.cdnOwn, out)
					}
				}
			})
		}
	}
}

func TestSubBalancerLeavesOutServersOfAUsedUpNodeLimit(t *testing.T) {
	seedSubDB(t)
	main := seedSubInbound(t, "s1", "main", 24401, 1, tcpTLSStream)
	cdn := seedSubInbound(t, "s1", "cdn", 24402, 2, tcpTLSStream)
	hideInbound(t, cdn)
	limitOnNode(t, cdn, "cdn", 100)
	seedSubBalancer(t, &model.SubBalancer{Remark: "auto", Strategy: "random", InboundIds: []int{main.Id, cdn.Id}, SortOrder: 1, Enabled: true})
	out, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "req.example.com", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "24402") || !strings.Contains(out, "24401") {
		t.Fatalf("want the balancer without the server that refuses the client:\n%s", out)
	}
}

// An app keeps its old servers when the subscription is not found, and the usage has to stay in view.
func TestSubscriptionWithEveryServerOverItsNodeLimitIsEmpty(t *testing.T) {
	oldFS, oldMode := distFS, gin.Mode()
	SetDistFS(testDistFS)
	t.Cleanup(func() {
		SetDistFS(oldFS)
		gin.SetMode(oldMode)
	})
	seedSubDB(t)
	cdn := seedSubInbound(t, "s1", "cdn", 24402, 1, tcpTLSStream)
	limitOnNode(t, cdn, "cdn", 100)
	db := database.GetDB()
	if err := db.Create(&xray.ClientTraffic{InboundId: cdn.Id, Email: "cdn@e", Up: 10, Down: 90, Enable: true}).Error; err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"subPath": "/sub/", "subJsonPath": "/json/", "subClashPath": "/clash/", "subJsonEnable": "true", "subClashEnable": "true",
	} {
		if err := db.Where(model.Setting{Key: key}).Assign(model.Setting{Value: value}).FirstOrCreate(&model.Setting{}).Error; err != nil {
			t.Fatal(err)
		}
	}
	router, err := (&Server{}).initRouter()
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "https://sub.example.com"+path, nil))
		return resp
	}
	for _, path := range []string{"/sub/s1", "/json/s1", "/clash/s1"} {
		resp := get(path)
		header := resp.Header().Get("Subscription-Userinfo")
		if resp.Code != http.StatusOK || strings.TrimSpace(resp.Body.String()) != "" || !strings.HasPrefix(header, "upload=10; download=90; ") {
			t.Errorf("%s: status %d, usage %q, body %q, want 200 with the usage and no servers", path, resp.Code, header, resp.Body.String())
		}
	}
	var info struct {
		Emails  []string
		Enabled bool
	}
	if err := json.Unmarshal(get("/sub/s1?format=info").Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if !info.Enabled || !slices.Equal(info.Emails, []string{"cdn@e"}) {
		t.Fatalf("the page shows clients %v, enabled %t, want cdn@e enabled", info.Emails, info.Enabled)
	}
}
