package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-yaml"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	poolTemplate = "{{INBOUND}}|{{INBOUND_TRAFFIC_LEFT}}|📊{{TRAFFIC_LEFT}}"
	poolEmail    = "shared@e"
	poolSubID    = "pool-sub"
	poolUUID     = "11111111-2222-4333-8444-555555555555"
)

func poolClientSettings(email, subID, uuid string) string {
	return fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"subId":%q,"enable":true}],"decryption":"none"}`, uuid, email, subID)
}

func createPoolInbound(t *testing.T, ib *model.Inbound) *model.Inbound {
	t.Helper()
	if err := database.GetDB().Create(ib).Error; err != nil {
		t.Fatalf("seed inbound %s: %v", ib.Tag, err)
	}
	return ib
}

func attachPoolClient(t *testing.T, email, subID, uuid string, inbounds ...*model.Inbound) *model.ClientRecord {
	t.Helper()
	db := database.GetDB()
	rec := &model.ClientRecord{Email: email, SubID: subID, UUID: uuid, Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client %s: %v", email, err)
	}
	for _, ib := range inbounds {
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatalf("link client %s to inbound %s: %v", email, ib.Tag, err)
		}
	}
	return rec
}

func seedTwoPoolInbounds(t *testing.T) (*model.Inbound, *model.Inbound) {
	t.Helper()
	seedSubDB(t)
	a := createPoolInbound(t, &model.Inbound{
		UserId: 1, Tag: "pool-a", Enable: true, Listen: "203.0.113.5", Port: 4431,
		Protocol: model.VLESS, Remark: "A", Total: 500 * gb, Up: 50 * gb, Down: 100 * gb,
		SubSortIndex: 1, Settings: poolClientSettings(poolEmail, poolSubID, poolUUID),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	})
	b := createPoolInbound(t, &model.Inbound{
		UserId: 1, Tag: "pool-b", Enable: true, Listen: "203.0.113.5", Port: 4432,
		Protocol: model.VLESS, Remark: "B", Total: 200 * gb, Up: 20 * gb, Down: 50 * gb,
		SubSortIndex: 2, Settings: poolClientSettings(poolEmail, poolSubID, poolUUID),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	})
	attachPoolClient(t, poolEmail, poolSubID, poolUUID, a, b)
	if err := database.GetDB().Create(&xray.ClientTraffic{
		InboundId: a.Id, Email: poolEmail, Total: 100 * gb, Up: 10 * gb, Enable: true,
	}).Error; err != nil {
		t.Fatalf("seed traffic: %v", err)
	}
	return a, b
}

func subLinkLines(t *testing.T, tmpl, subID string, body bool) []string {
	t.Helper()
	svc := NewSubService(tmpl)
	svc.subscriptionBody = body
	links, _, _, _, err := svc.GetSubs(subID, "sub.example.com")
	if err != nil {
		t.Fatalf("GetSubs: %v", err)
	}
	var lines []string
	for _, link := range links {
		for _, line := range strings.Split(link, "\n") {
			if strings.TrimSpace(line) != "" {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

func linkFragmentRemark(t *testing.T, link string) string {
	t.Helper()
	_, frag, ok := strings.Cut(link, "#")
	if !ok {
		t.Fatalf("link has no remark fragment: %q", link)
	}
	remark, err := url.QueryUnescape(frag)
	if err != nil {
		t.Fatalf("unescape fragment %q: %v", frag, err)
	}
	return remark
}

func subLinkRemarks(t *testing.T, tmpl, subID string, body bool) []string {
	t.Helper()
	lines := subLinkLines(t, tmpl, subID, body)
	remarks := make([]string, 0, len(lines))
	for _, line := range lines {
		remarks = append(remarks, linkFragmentRemark(t, line))
	}
	return remarks
}

func TestInboundTrafficTwoInboundsAllFormats(t *testing.T) {
	seedTwoPoolInbounds(t)
	want := []string{"A|350.00GB|📊90.00GB", "B|130.00GB"}

	raw := subLinkRemarks(t, poolTemplate, poolSubID, true)
	if !slices.Equal(raw, want) {
		t.Fatalf("raw remarks = %q, want %q", raw, want)
	}

	clashOut, _, err := NewSubClashService(false, "", false, NewSubService(poolTemplate)).GetClash(poolSubID, "sub.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	var clashDoc struct {
		Proxies []struct {
			Name string `yaml:"name"`
		} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(clashOut), &clashDoc); err != nil {
		t.Fatalf("decode Clash YAML: %v\n%s", err, clashOut)
	}
	var clashNames []string
	for _, proxy := range clashDoc.Proxies {
		clashNames = append(clashNames, proxy.Name)
	}
	if !slices.Equal(clashNames, want) {
		t.Fatalf("Clash proxy names = %q, want %q", clashNames, want)
	}

	jsonOut, _, err := NewSubJsonService("", "", "", "", NewSubService(poolTemplate)).GetJson(poolSubID, "sub.example.com", true)
	if err != nil {
		t.Fatalf("GetJson: %v", err)
	}
	var jsonRemarks []string
	for _, doc := range parseSubJsonDocs(t, jsonOut) {
		jsonRemarks = append(jsonRemarks, fmt.Sprint(doc["remarks"]))
	}
	if !slices.Equal(jsonRemarks, want) {
		t.Fatalf("JSON remarks = %q, want %q", jsonRemarks, want)
	}
}

func TestInboundTrafficInfoNodeAndMultiInbound(t *testing.T) {
	t.Run("info node off keeps pool on both body links", func(t *testing.T) {
		seedTwoPoolInbounds(t)
		got := subLinkRemarks(t, poolTemplate, poolSubID, true)
		want := []string{"A|350.00GB|📊90.00GB", "B|130.00GB"}
		if !slices.Equal(got, want) {
			t.Fatalf("remarks = %q, want %q", got, want)
		}
	})

	t.Run("info node on keeps both pools off the dummy node", func(t *testing.T) {
		seedTwoPoolInbounds(t)
		svc := NewSubService(poolTemplate)
		svc.subscriptionBody = true
		svc.subInfoNodeEnable = true
		links, _, _, _, err := svc.GetSubs(poolSubID, "sub.example.com")
		if err != nil {
			t.Fatalf("GetSubs: %v", err)
		}
		if len(links) != 3 {
			t.Fatalf("links = %d, want 3: %v", len(links), links)
		}
		if !strings.HasPrefix(links[0], "socks://127.0.0.1:1080#") {
			t.Fatalf("first link must be the info node, got %q", links[0])
		}
		infoRemark := linkFragmentRemark(t, links[0])
		for _, leak := range []string{"350.00GB", "500.00GB", "130.00GB", "200.00GB"} {
			if strings.Contains(infoRemark, leak) {
				t.Fatalf("info node remark leaked inbound pool %q: %q", leak, infoRemark)
			}
		}
		if !strings.Contains(infoRemark, "90.00GB") {
			t.Fatalf("info node remark = %q, want client traffic 90.00GB", infoRemark)
		}
		var bodyRemarks []string
		for _, link := range links[1:] {
			bodyRemarks = append(bodyRemarks, linkFragmentRemark(t, link))
		}
		wantBody := []string{"A|350.00GB", "B|130.00GB"}
		if !slices.Equal(bodyRemarks, wantBody) {
			t.Fatalf("body remarks = %q, want %q", bodyRemarks, wantBody)
		}
	})
}

func TestInboundTrafficHostVariants(t *testing.T) {
	a, _ := seedTwoPoolInbounds(t)
	seedHost(t, &model.Host{InboundId: a.Id, SortOrder: 1, Remark: "HA", Address: "a1.cdn.com", Port: 8443, Security: "tls", Sni: "a1.sni"})
	seedHost(t, &model.Host{InboundId: a.Id, SortOrder: 2, Remark: "HB", Address: "a2.cdn.com", Port: 8443, Security: "tls", Sni: "a2.sni"})

	const tmpl = "{{INBOUND_TRAFFIC_TOTAL}}|{{HOST}}|{{INBOUND_TRAFFIC_USED}}"
	var host1, host2, plain string
	for _, line := range subLinkLines(t, tmpl, poolSubID, true) {
		switch {
		case strings.Contains(line, "a1.cdn.com:8443"):
			host1 = line
		case strings.Contains(line, "a2.cdn.com:8443"):
			host2 = line
		case strings.Contains(line, "203.0.113.5:4432"):
			plain = line
		}
	}
	if host1 == "" || host2 == "" || plain == "" {
		t.Fatalf("missing links: host1=%q host2=%q plain=%q", host1, host2, plain)
	}
	if !strings.Contains(host1, "sni=a1.sni") || !strings.Contains(host2, "sni=a2.sni") {
		t.Fatalf("host SNI mismatch: %q / %q", host1, host2)
	}
	if got, want := linkFragmentRemark(t, host1), "500.00GB|HA|150.00GB"; got != want {
		t.Fatalf("host1 remark = %q, want %q", got, want)
	}
	if got, want := linkFragmentRemark(t, host2), "500.00GB|HB|150.00GB"; got != want {
		t.Fatalf("host2 remark = %q, want %q", got, want)
	}
	if got, want := linkFragmentRemark(t, plain), "200.00GB|70.00GB"; got != want {
		t.Fatalf("plain remark = %q, want %q", got, want)
	}
	for _, line := range []string{host1, host2} {
		remark := linkFragmentRemark(t, line)
		if strings.Contains(remark, "200.00GB") || strings.Contains(remark, "70.00GB") {
			t.Fatalf("host link used another inbound's pool: %q", remark)
		}
	}
}

func TestInboundTrafficFallbackProjection(t *testing.T) {
	seedSubDB(t)
	db := database.GetDB()
	master := &model.Inbound{
		UserId: 1, Tag: "fb-master", Enable: true, Listen: "203.0.113.5", Port: 443,
		Protocol: model.VLESS, Remark: "M", Total: 999 * gb,
		Settings:       `{"clients":[],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"master.sni"}}`,
	}
	if err := db.Create(master).Error; err != nil {
		t.Fatalf("seed master: %v", err)
	}
	const childUUID = "33333333-4444-4555-8666-777777777777"
	child := &model.Inbound{
		UserId: 1, Tag: "fb-child", Enable: true, Listen: "127.0.0.1", Port: 4444,
		Protocol: model.VLESS, Remark: "C", Total: 500 * gb, Up: 50 * gb, Down: 100 * gb,
		Settings:       poolClientSettings("child@e", "fb-sub", childUUID),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := db.Create(child).Error; err != nil {
		t.Fatalf("seed child: %v", err)
	}
	attachPoolClient(t, "child@e", "fb-sub", childUUID, child)
	if err := db.Create(&model.InboundFallback{
		MasterId: master.Id, ChildId: child.Id, Name: "fb", Path: "/x",
		Dest: fmt.Sprintf("127.0.0.1:%d", child.Port),
	}).Error; err != nil {
		t.Fatalf("seed fallback: %v", err)
	}

	const tmpl = "{{INBOUND}}|{{INBOUND_TRAFFIC_LEFT}}|{{INBOUND_TRAFFIC_TOTAL}}"
	lines := subLinkLines(t, tmpl, "fb-sub", true)
	if len(lines) != 1 {
		t.Fatalf("links = %d, want 1: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "@203.0.113.5:443?") || !strings.Contains(lines[0], "security=tls") {
		t.Fatalf("fallback link must use the master endpoint/TLS: %s", lines[0])
	}
	if strings.Contains(lines[0], "127.0.0.1") {
		t.Fatalf("fallback link leaked loopback endpoint: %s", lines[0])
	}
	remark := linkFragmentRemark(t, lines[0])
	if remark != "C|350.00GB|500.00GB" {
		t.Fatalf("fallback remark = %q, want %q", remark, "C|350.00GB|500.00GB")
	}
	if strings.Contains(remark, "999.00GB") {
		t.Fatalf("fallback remark used the master pool: %q", remark)
	}
}

func TestInboundTrafficNodeBackedCounters(t *testing.T) {
	seedSubDB(t)
	db := database.GetDB()
	node := &model.Node{Name: "node-traffic", Address: "node.example.com", Port: 2053, ApiToken: "tok", Enable: true}
	if err := db.Create(node).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}
	const nodeUUID = "44444444-5555-4666-8777-888888888888"
	ib := createPoolInbound(t, &model.Inbound{
		UserId: 1, Tag: "node-pool", Enable: true, Listen: "203.0.113.9", Port: 4443,
		Protocol: model.VLESS, Remark: "N", Total: 200 * gb, Up: 20 * gb, Down: 30 * gb,
		NodeID: &node.Id, ShareAddrStrategy: "node",
		Settings:       poolClientSettings("node@e", "node-sub", nodeUUID),
		StreamSettings: `{"network":"tcp","security":"none"}`,
	})
	attachPoolClient(t, "node@e", "node-sub", nodeUUID, ib)

	const tmpl = "{{INBOUND}}|{{INBOUND_TRAFFIC_LEFT}}|{{INBOUND_TRAFFIC_TOTAL}}"
	lines := subLinkLines(t, tmpl, "node-sub", true)
	if len(lines) != 1 {
		t.Fatalf("links = %d, want 1: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "node.example.com:4443") {
		t.Fatalf("node-backed link must use the node address: %s", lines[0])
	}
	if strings.Contains(lines[0], "203.0.113.9") {
		t.Fatalf("node-backed link leaked the listen address: %s", lines[0])
	}
	if got, want := linkFragmentRemark(t, lines[0]), "N|150.00GB|200.00GB"; got != want {
		t.Fatalf("node remark = %q, want %q", got, want)
	}
}

func TestInboundTrafficDisplayVsBodyEntryPoints(t *testing.T) {
	seedTwoPoolInbounds(t)
	const tmpl = "{{INBOUND}}|🔋{{INBOUND_TRAFFIC_USED}}|⚡{{INBOUND_TRAFFIC_LEFT}}|📊{{TRAFFIC_LEFT}}"

	display := subLinkRemarks(t, tmpl, poolSubID, false)
	if !slices.Equal(display, []string{"A", "B"}) {
		t.Fatalf("display remarks = %q, want [A B]", display)
	}
	for _, remark := range display {
		if strings.ContainsAny(remark, "🔋⚡📊") || strings.Contains(remark, "INBOUND_TRAFFIC") {
			t.Fatalf("display remark leaked inbound token decoration: %q", remark)
		}
	}

	body := subLinkRemarks(t, tmpl, poolSubID, true)
	wantBody := []string{
		"A|🔋150.00GB|⚡350.00GB|📊90.00GB",
		"B|🔋70.00GB|⚡130.00GB",
	}
	if !slices.Equal(body, wantBody) {
		t.Fatalf("body remarks = %q, want %q", body, wantBody)
	}
}

func TestInboundTrafficEdgeCases(t *testing.T) {
	t.Run("unlimited inbound", func(t *testing.T) {
		seedSubDB(t)
		ib := createPoolInbound(t, &model.Inbound{
			UserId: 1, Tag: "edge-unlimited", Enable: true, Listen: "203.0.113.5", Port: 4451,
			Protocol: model.VLESS, Remark: "U", Total: 0, Up: 10 * gb, Down: 5 * gb,
			Settings:       poolClientSettings(poolEmail, poolSubID, poolUUID),
			StreamSettings: `{"network":"tcp","security":"none"}`,
		})
		attachPoolClient(t, poolEmail, poolSubID, poolUUID, ib)

		const tmpl = "{{INBOUND_TRAFFIC_USED}}|{{INBOUND_TRAFFIC_LEFT}}|{{INBOUND_TRAFFIC_TOTAL}}|{{INBOUND_TRAFFIC_LEFT_BYTES}}|{{INBOUND_TRAFFIC_TOTAL_BYTES}}|{{INBOUND_TRAFFIC_USED}} {{INBOUND_TRAFFIC_LEFT}} {{INBOUND_TRAFFIC_TOTAL}}"
		lines := subLinkLines(t, tmpl, poolSubID, true)
		if len(lines) != 1 {
			t.Fatalf("links = %d, want 1: %v", len(lines), lines)
		}
		if got, want := linkFragmentRemark(t, lines[0]), "15.00GB|0|0|15.00GB ∞ ∞"; got != want {
			t.Fatalf("unlimited remark = %q, want %q", got, want)
		}
	})

	t.Run("over quota clamps remaining to zero", func(t *testing.T) {
		seedSubDB(t)
		ib := createPoolInbound(t, &model.Inbound{
			UserId: 1, Tag: "edge-over", Enable: true, Listen: "203.0.113.5", Port: 4452,
			Protocol: model.VLESS, Remark: "O", Total: 10 * gb, Up: 8 * gb, Down: 5 * gb,
			Settings:       poolClientSettings(poolEmail, poolSubID, poolUUID),
			StreamSettings: `{"network":"tcp","security":"none"}`,
		})
		attachPoolClient(t, poolEmail, poolSubID, poolUUID, ib)

		const tmpl = "{{INBOUND_TRAFFIC_LEFT}}|{{INBOUND_TRAFFIC_LEFT_BYTES}}|{{INBOUND_TRAFFIC_USED}}"
		lines := subLinkLines(t, tmpl, poolSubID, true)
		if len(lines) != 1 {
			t.Fatalf("links = %d, want 1: %v", len(lines), lines)
		}
		if got, want := linkFragmentRemark(t, lines[0]), "0.00B|0|13.00GB"; got != want {
			t.Fatalf("over-quota remark = %q, want %q", got, want)
		}
	})

	t.Run("nil inbound yields empty values", func(t *testing.T) {
		ctx := expandCtx(model.Client{Email: poolEmail}, xray.ClientTraffic{Enable: true}, nil)
		for _, tok := range []string{
			"INBOUND_TRAFFIC_USED", "INBOUND_TRAFFIC_LEFT", "INBOUND_TRAFFIC_TOTAL",
			"INBOUND_TRAFFIC_USED_BYTES", "INBOUND_TRAFFIC_LEFT_BYTES", "INBOUND_TRAFFIC_TOTAL_BYTES",
			"INBOUND_UP", "INBOUND_DOWN",
		} {
			if got := remarkVarValue(tok, ctx); got != "" {
				t.Errorf("nil inbound %s = %q, want empty", tok, got)
			}
		}
	})

	t.Run("single-brace inbound token expands", func(t *testing.T) {
		seedTwoPoolInbounds(t)
		const tmpl = "{{INBOUND_TRAFFIC_LEFT}}|{INBOUND_TRAFFIC_LEFT}"
		got := subLinkRemarks(t, tmpl, poolSubID, true)
		want := []string{"350.00GB|350.00GB", "130.00GB|130.00GB"}
		if !slices.Equal(got, want) {
			t.Fatalf("single-brace remarks = %q, want %q", got, want)
		}
	})
}

func TestInboundTrafficDefaultTemplateUnchanged(t *testing.T) {
	seedTwoPoolInbounds(t)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewSUBController(router.Group("/"), WithSUBEncryption(false))
	req := httptest.NewRequest(http.MethodGet, "/sub/"+poolSubID, nil)
	req.Host = "sub.example.com"
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /sub/%s: status %d, body %s", poolSubID, w.Code, w.Body.String())
	}

	var remarks []string
	for _, line := range strings.Split(strings.TrimSpace(w.Body.String()), "\n") {
		if line != "" {
			remarks = append(remarks, linkFragmentRemark(t, line))
		}
	}
	wantRemarks := []string{"A-shared@e|📊90.00GB", "B"}
	if !slices.Equal(remarks, wantRemarks) {
		t.Fatalf("default-template remarks = %q, want %q", remarks, wantRemarks)
	}
	wantHeader := fmt.Sprintf("upload=%d; download=0; total=%d; expire=0", 10*gb, 100*gb)
	if got := w.Header().Get("Subscription-Userinfo"); got != wantHeader {
		t.Fatalf("Subscription-Userinfo = %q, want %q", got, wantHeader)
	}
	for _, leak := range []string{"INBOUND_TRAFFIC", "350.00GB", "130.00GB"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("default template leaked %q: %s", leak, w.Body.String())
		}
	}
}
