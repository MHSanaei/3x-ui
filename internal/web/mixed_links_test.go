package web

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

func mixedLinksPath(id int) string {
	return "/inbounds/" + strconv.Itoa(id) + "/mixedLinks"
}

func (p *linkPanel) mixedLinks(id int) service.MixedProxyLinks {
	p.t.Helper()
	res := p.request(http.MethodGet, mixedLinksPath(id), p.token, nil, directHost)
	var links service.MixedProxyLinks
	if err := json.Unmarshal(res.Obj, &links); res.status != http.StatusOK || !res.Success || err != nil {
		p.t.Fatalf("GET mixedLinks/%d = %d %+v (%v)", id, res.status, res, err)
	}
	if cache := res.header.Get("Cache-Control"); cache != "no-store" {
		p.t.Errorf("Cache-Control = %q, want no-store for proxy passwords", cache)
	}
	return links
}

// The info window copies these: the inbound's Hosts replace the request host, as in its share links.
func TestMixedProxyLinksRoute(t *testing.T) {
	p := newLinkPanel(t)
	id := p.addInbound(map[string]any{
		"remark": "proxy", "protocol": "mixed", "port": 39601, "enable": true,
		"settings": map[string]any{"auth": "password", "udp": true, "accounts": []any{map[string]any{"user": "alice", "pass": "example@pass"}}},
	})
	if got := p.mixedLinks(id).Endpoints; len(got) != 1 || got[0].Address != "panel.example.com:39601" {
		t.Errorf("endpoints without Hosts = %+v, want the request host", got)
	}

	dbCreate(t, &model.Host{InboundId: id, Remark: "cdn", Address: "cdn.example.com", Port: 8443})
	service.InvalidateAllInboundMeta()
	const authority = "alice:example%40pass@cdn.example.com:8443"
	want := service.MixedProxyLinks{
		Accounts: []service.MixedProxyAccount{{Number: 1, User: "alice", Pass: "example@pass"}},
		Endpoints: []service.MixedProxyEndpoint{{Address: "cdn.example.com:8443", Links: []service.MixedProxyLink{{
			Account: 1, Socks5: "socks5://" + authority, Socks5h: "socks5h://" + authority, HTTP: "http://" + authority,
			Telegram: "https://t.me/socks?server=cdn.example.com&port=8443&user=alice&pass=example%40pass",
			Plain:    "cdn.example.com:8443:alice:example@pass",
		}}}},
	}
	if got := p.mixedLinks(id); !reflect.DeepEqual(got, want) {
		t.Errorf("links =\n%+v\nwant\n%+v", got, want)
	}
}

func TestMixedProxyLinksRouteRefusals(t *testing.T) {
	p := newLinkPanel(t)
	vless := p.addInbound(vlessInbound("edge", 39602))
	for _, tc := range []struct {
		path, msg string
	}{
		{mixedLinksPath(vless), "is not a Mixed proxy"},
		{mixedLinksPath(vless + 100), "record not found"},
		{"/inbounds/x/mixedLinks", "invalid inbound id"},
	} {
		res := p.request(http.MethodGet, tc.path, p.token, nil, directHost)
		if res.Success || !strings.Contains(res.Msg, tc.msg) {
			t.Errorf("%s = %+v, want a refusal with %q", tc.path, res, tc.msg)
		}
		if cache := res.header.Get("Cache-Control"); cache != "no-store" {
			t.Errorf("%s refusal Cache-Control = %q, want no-store", tc.path, cache)
		}
	}
}
