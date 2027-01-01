package sub

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// seedActiveClient seeds the inbound, client record and traffic rows behind
// one active subscription, mirroring the fixture in service_info_node_test.go.
func seedActiveClient(t *testing.T, subId string) {
	t.Helper()
	db := database.GetDB()
	// A future expiry keeps {{DAYS_LEFT}} away from the unlimited mark so the
	// days line survives the segment drop rule in expandSegment.
	expiry := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	ib := &model.Inbound{
		Id:             1,
		UserId:         1,
		Remark:         "Germany-VLESS",
		Enable:         true,
		Port:           443,
		Protocol:       model.VLESS,
		Settings:       fmt.Sprintf(`{"clients":[{"id":"c1-uuid","email":"user1@test.com","subId":"%s","enable":true,"totalGB":10737418240,"expiryTime":%d}]}`, subId, expiry),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	rec := &model.ClientRecord{
		Id:         1,
		Email:      "user1@test.com",
		SubID:      subId,
		UUID:       "c1-uuid",
		Enable:     true,
		TotalGB:    10737418240, // 10 GB
		ExpiryTime: expiry,
	}
	if err := db.Create(rec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: 1, ClientId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{
		InboundId:  1,
		Email:      "user1@test.com",
		Up:         1073741824, // 1 GB
		Down:       1073741824, // 1 GB
		Total:      10737418240,
		Enable:     true,
		ExpiryTime: expiry,
	}).Error; err != nil {
		t.Fatal(err)
	}
}

// dummyRemarks decodes the remark of every dummy socks info node in the
// subscription and asserts their count.
func dummyRemarks(t *testing.T, links []string, want int) []string {
	t.Helper()
	var remarks []string
	for _, link := range links {
		if !strings.HasPrefix(link, "socks://127.0.0.1:1080#") {
			continue
		}
		raw, err := url.QueryUnescape(strings.TrimPrefix(link, "socks://127.0.0.1:1080#"))
		if err != nil {
			t.Fatalf("unescape %q: %v", link, err)
		}
		remarks = append(remarks, raw)
	}
	if len(remarks) != want {
		t.Fatalf("expected %d dummy socks info nodes, got %d in %v", want, len(remarks), links)
	}
	return remarks
}

func TestSubService_InfoNode_MultiLineTemplate(t *testing.T) {
	setupInfoNodeTestDB(t)
	seedActiveClient(t, "sub-multi")

	svc := NewSubService("📊 {{TRAFFIC_LEFT}}\n⏳ {{DAYS_LEFT}}")
	svc.subInfoNodeEnable = true
	svc.subscriptionBody = true

	links, _, _, _, err := svc.GetSubs("sub-multi", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs error: %v", err)
	}

	// One dummy info node per non-empty template line, in order, ahead of the real node.
	remarks := dummyRemarks(t, links, 2)
	if !strings.Contains(remarks[0], "📊 8.00GB") {
		t.Fatalf("first info node must carry the traffic line, got: %q", remarks[0])
	}
	if !strings.Contains(remarks[1], "⏳") {
		t.Fatalf("second info node must carry the days line, got: %q", remarks[1])
	}

	// The real proxy node stays clean and comes last.
	last := links[len(links)-1]
	if !strings.HasPrefix(last, "vless://") {
		t.Fatalf("last link must be the vless node, got: %q", last)
	}
	if strings.Contains(last, "8.00GB") {
		t.Fatalf("real node remark must not carry usage stats, got: %q", last)
	}
}

func TestSubService_InfoNode_LiteralNewlineEscape(t *testing.T) {
	setupInfoNodeTestDB(t)
	seedActiveClient(t, "sub-literal")

	// Templates stored through the API can carry literal \n sequences.
	svc := NewSubService(`📊 {{TRAFFIC_LEFT}}\n⏳ {{DAYS_LEFT}}`)
	svc.subInfoNodeEnable = true
	svc.subscriptionBody = true

	links, _, _, _, err := svc.GetSubs("sub-literal", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs error: %v", err)
	}

	remarks := dummyRemarks(t, links, 2)
	if !strings.Contains(remarks[0], "📊 8.00GB") || !strings.Contains(remarks[1], "⏳") {
		t.Fatalf("literal \\n must split into two info nodes, got: %v", remarks)
	}
}

func TestSubService_InfoNode_MultiLineSkipsEmptyLines(t *testing.T) {
	setupInfoNodeTestDB(t)
	seedActiveClient(t, "sub-blank")

	svc := NewSubService("📊 {{TRAFFIC_LEFT}}\n\n   \n⏳ {{DAYS_LEFT}}\n")
	svc.subInfoNodeEnable = true
	svc.subscriptionBody = true

	links, _, _, _, err := svc.GetSubs("sub-blank", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs error: %v", err)
	}

	// Blank, whitespace-only and trailing lines never become empty nodes.
	remarks := dummyRemarks(t, links, 2)
	if len(remarks) != 2 {
		t.Fatalf("expected exactly 2 info nodes, got: %v", remarks)
	}
}

func TestSubService_InfoNode_ExpiredKeepsSingleNode(t *testing.T) {
	setupInfoNodeTestDB(t)

	expiredTime := time.Now().Add(-24 * time.Hour).UnixMilli()
	db := database.GetDB()
	ib := &model.Inbound{
		Id:             1,
		UserId:         1,
		Remark:         "Germany-VLESS",
		Enable:         true,
		Port:           443,
		Protocol:       model.VLESS,
		Settings:       fmt.Sprintf(`{"clients":[{"id":"c1-uuid","email":"exp@test.com","subId":"sub-multi-exp","enable":true,"expiryTime":%d}]}`, expiredTime),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientRecord{
		Id:         1,
		Email:      "exp@test.com",
		SubID:      "sub-multi-exp",
		UUID:       "c1-uuid",
		Enable:     true,
		ExpiryTime: expiredTime,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{InboundId: 1, ClientId: 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&xray.ClientTraffic{
		InboundId:  1,
		Email:      "exp@test.com",
		Up:         1,
		Down:       1,
		Total:      10737418240,
		Enable:     true,
		ExpiryTime: expiredTime,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// A multi-line remark template must not multiply the expired node.
	svc := NewSubService("📊 {{TRAFFIC_LEFT}}\n⏳ {{DAYS_LEFT}}")
	svc.subInfoNodeEnable = true
	svc.subscriptionBody = true

	links, _, _, _, err := svc.GetSubs("sub-multi-exp", "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs error: %v", err)
	}

	remarks := dummyRemarks(t, links, 1)
	if !strings.Contains(remarks[0], "Expired") {
		t.Fatalf("expired node must use the expired template, got: %q", remarks[0])
	}
}

func TestSubClash_InfoNode_MultiLineTemplate(t *testing.T) {
	setupInfoNodeTestDB(t)
	seedActiveClient(t, "sub-multi-clash")

	sub := NewSubService("📊 {{TRAFFIC_LEFT}}\n⏳ {{DAYS_LEFT}}")
	sub.subInfoNodeEnable = true
	clash := NewSubClashService(false, "", false, sub)

	out, _, err := clash.GetClash("sub-multi-clash", "sub.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}

	if got := strings.Count(out, "server: 127.0.0.1"); got != 2 {
		t.Fatalf("expected 2 dummy socks5 proxies, got %d in:\n%s", got, out)
	}
	if !strings.Contains(out, "📊 8.00GB") || !strings.Contains(out, "⏳") {
		t.Fatalf("expected both expanded info lines on dummy proxies, got:\n%s", out)
	}
}

func TestSubJson_InfoNode_MultiLineTemplate(t *testing.T) {
	setupInfoNodeTestDB(t)
	seedActiveClient(t, "sub-multi-json")

	sub := NewSubService("📊 {{TRAFFIC_LEFT}}\n⏳ {{DAYS_LEFT}}")
	sub.subInfoNodeEnable = true
	out, _, err := NewSubJsonService("", "", "", "", sub).GetJson("sub-multi-json", "sub.example.com", false)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}

	// Each dummy config carries its line as the config's remarks field; the
	// copied template config shares internals, so count remarks, not ports.
	if got := strings.Count(out, `"remarks": "📊 8.00GB"`); got != 1 {
		t.Fatalf("expected exactly 1 traffic info config, got %d in:\n%s", got, out)
	}
	if got := strings.Count(out, `"remarks": "⏳`); got != 1 {
		t.Fatalf("expected exactly 1 days info config, got %d in:\n%s", got, out)
	}
}
