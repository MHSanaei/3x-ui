package sub

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	yaml "github.com/goccy/go-yaml"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

const describedVlessBase = "vless://11111111-1111-1111-1111-111111111111@example.com:443?security=tls&sni=example.com&type=tcp"

func descriptionTail(description string) string {
	return "?serverDescription=" + base64.StdEncoding.EncodeToString([]byte(description))
}

func vmessLinkFrom(t *testing.T, fields map[string]any) string {
	t.Helper()
	obj := map[string]any{"v": "2", "add": "example.com", "port": 443, "id": "11111111-1111-1111-1111-111111111111", "net": "tcp", "tls": "tls"}
	for key, value := range fields {
		obj[key] = value
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		t.Fatalf("marshal vmess: %v", err)
	}
	return "vmess://" + base64.StdEncoding.EncodeToString(raw)
}

func seedExternalLinks(t *testing.T, rows ...model.ClientExternalLink) {
	t.Helper()
	initSubDB(t)
	db := database.GetDB()
	rec := &model.ClientRecord{Email: "ext@x", SubID: "s1", UUID: "ext-uuid", Enable: true}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	for i := range rows {
		rows[i].ClientId, rows[i].SortIndex = rec.Id, i
		if rows[i].Kind == "" {
			rows[i].Kind = model.ExternalLinkKindLink
		}
		if err := db.Create(&rows[i]).Error; err != nil {
			t.Fatalf("seed external link: %v", err)
		}
	}
}

func TestExternalLinkServerDescriptionJSON(t *testing.T) {
	const providerURL = "https://provider.example/described"
	subscriptionCache.Lock()
	subscriptionCache.m[providerURL] = subscriptionCacheEntry{
		links:     []string{describedVlessBase + "#HK-01" + descriptionTail("Hong Kong"), describedVlessBase + "#" + descriptionTail("Unnamed")},
		fetchedAt: time.Now(),
	}
	subscriptionCache.Unlock()
	t.Cleanup(func() {
		subscriptionCache.Lock()
		delete(subscriptionCache.m, providerURL)
		subscriptionCache.Unlock()
	})

	type rendered struct{ remarks, description string }
	malformed := "LTE?serverDescription=not-base64!!!"
	notText := "LTE?serverDescription=" + base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe})
	cases := []struct {
		name string
		row  model.ClientExternalLink
		want []rendered
	}{
		{"remark tail", model.ClientExternalLink{Value: describedVlessBase + "#orig", Remark: "🇷🇺 ЛТЕ" + descriptionTail("Обход ⚡")}, []rendered{{"🇷🇺 ЛТЕ", "Обход ⚡"}}},
		{"no description", model.ClientExternalLink{Value: describedVlessBase + "#orig", Remark: "LTE"}, []rendered{{"LTE", ""}}},
		{"tail in the link itself", model.ClientExternalLink{Value: describedVlessBase + "#own" + descriptionTail("Berlin")}, []rendered{{"own", "Berlin"}}},
		{"remark is only a tail", model.ClientExternalLink{Value: describedVlessBase + "#own", Remark: descriptionTail("Berlin")}, []rendered{{"own", "Berlin"}}},
		{"no name anywhere", model.ClientExternalLink{Value: describedVlessBase, Remark: descriptionTail("Berlin")}, []rendered{{"ext@x", "Berlin"}}},
		{"malformed base64", model.ClientExternalLink{Value: describedVlessBase, Remark: malformed}, []rendered{{malformed, ""}}},
		{"base64 of non-text", model.ClientExternalLink{Value: describedVlessBase, Remark: notText}, []rendered{{notText, ""}}},
		{"vmess key", model.ClientExternalLink{Value: vmessLinkFrom(t, map[string]any{"ps": "orig", "serverDescription": "Berlin"}), Remark: "VM"}, []rendered{{"VM", "Berlin"}}},
		{"remark tail beats vmess key", model.ClientExternalLink{Value: vmessLinkFrom(t, map[string]any{"ps": "orig", "serverDescription": "Berlin"}), Remark: "VM" + descriptionTail("Paris")}, []rendered{{"VM", "Paris"}}},
		{"provider subscription", model.ClientExternalLink{Kind: model.ExternalLinkKindSubscription, Value: providerURL, NamePrefix: "[p] "}, []rendered{{"[p] HK-01", "Hong Kong"}, {"[p] ext@x", "Unnamed"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedExternalLinks(t, tc.row)
			body, _, err := NewSubJsonService("", "", "", "", NewSubService("")).GetJson("s1", "sub.example.com", true)
			if err != nil {
				t.Fatalf("GetJson: %v", err)
			}
			docs := parseSubJsonDocs(t, body)
			if len(docs) != len(tc.want) {
				t.Fatalf("got %d configs, want %d:\n%s", len(docs), len(tc.want), body)
			}
			for i, want := range tc.want {
				if got := docs[i]["remarks"]; got != want.remarks {
					t.Errorf("config %d remarks = %q, want %q", i, got, want.remarks)
				}
				meta, present := docs[i]["meta"]
				if want.description == "" {
					if present {
						t.Errorf("config %d meta = %#v, want no key", i, meta)
					}
					continue
				}
				if wantMeta := map[string]any{"serverDescription": want.description}; !reflect.DeepEqual(meta, wantMeta) {
					t.Errorf("config %d meta = %#v, want %#v", i, meta, wantMeta)
				}
			}
		})
	}
}

func TestExternalLinkServerDescriptionRawByClient(t *testing.T) {
	seedExternalLinks(t,
		model.ClientExternalLink{Value: describedVlessBase + "#orig", Remark: "LTE" + descriptionTail("Обход")},
		model.ClientExternalLink{Value: vmessLinkFrom(t, map[string]any{"ps": "orig"}), Remark: "VM" + descriptionTail("Berlin")},
		model.ClientExternalLink{Value: describedVlessBase, Remark: descriptionTail("Unnamed")},
	)
	gin.SetMode(gin.TestMode)

	cases := []struct {
		userAgent, wantVless, wantUnnamed string
		wantVmessDescription              any
	}{
		{"Happ/3.1", describedVlessBase + "#LTE" + descriptionTail("Обход"), describedVlessBase + "#ext@x" + descriptionTail("Unnamed"), "Berlin"},
		{"INCY/1.0.0/ios", describedVlessBase + "#LTE" + descriptionTail("Обход"), describedVlessBase + "#ext@x" + descriptionTail("Unnamed"), "Berlin"},
		{"v2rayN/7.10", describedVlessBase + "#LTE", describedVlessBase + "#ext@x", nil},
	}
	for _, tc := range cases {
		t.Run(tc.userAgent, func(t *testing.T) {
			router := gin.New()
			NewSUBController(router.Group("/"), WithSUBEncryption(false))
			req := httptest.NewRequest(http.MethodGet, "http://sub.example.com/sub/s1", nil)
			req.Header.Set("User-Agent", tc.userAgent)
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			links := strings.Fields(resp.Body.String())
			if resp.Code != http.StatusOK || len(links) != 3 {
				t.Fatalf("status=%d, body=%s", resp.Code, resp.Body.String())
			}
			if links[0] != tc.wantVless {
				t.Errorf("vless link = %s\nwant %s", links[0], tc.wantVless)
			}
			if links[2] != tc.wantUnnamed {
				t.Errorf("unnamed link = %s\nwant %s", links[2], tc.wantUnnamed)
			}
			raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(links[1], "vmess://"))
			if err != nil {
				t.Fatalf("decode vmess: %v", err)
			}
			var vmess map[string]any
			if err := json.Unmarshal(raw, &vmess); err != nil {
				t.Fatalf("parse vmess: %v", err)
			}
			if vmess["ps"] != "VM" || vmess["serverDescription"] != tc.wantVmessDescription {
				t.Errorf("vmess ps = %q, serverDescription = %v, want VM and %v", vmess["ps"], vmess["serverDescription"], tc.wantVmessDescription)
			}
		})
	}
}

func TestExternalLinkServerDescriptionClash(t *testing.T) {
	seedExternalLinks(t, model.ClientExternalLink{Value: describedVlessBase + "#orig", Remark: "LTE" + descriptionTail("Обход")})
	body, _, err := NewSubClashService(false, "", false, NewSubService("")).GetClash("s1", "sub.example.com")
	if err != nil {
		t.Fatalf("GetClash: %v", err)
	}
	var config struct {
		Proxies []struct {
			Name string `yaml:"name"`
		} `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(body), &config); err != nil {
		t.Fatalf("parse clash: %v\n%s", err, body)
	}
	names := make([]string, 0, len(config.Proxies))
	for _, proxy := range config.Proxies {
		names = append(names, proxy.Name)
	}
	if !slices.Equal(names, []string{"LTE"}) {
		t.Fatalf("proxy names = %q, want [LTE]", names)
	}
}

// A malformed tail stays in the name; it must not swallow the description the VMess key holds.
func TestExternalVmessMalformedTailKeepsOwnDescription(t *testing.T) {
	malformed := "VM?serverDescription=QmVybGl"
	seedExternalLinks(t, model.ClientExternalLink{Value: vmessLinkFrom(t, map[string]any{"ps": "orig", "serverDescription": "Berlin"}), Remark: malformed})
	links, _, _, _, err := NewSubService("").GetSubs("s1", "sub.example.com")
	if err != nil || len(links) != 1 {
		t.Fatalf("GetSubs = %q, %v, want one link", links, err)
	}
	vmess := decodeVmessLink(links[0])
	if vmess["ps"] != malformed || vmess["serverDescription"] != "Berlin" {
		t.Fatalf("ps = %q, serverDescription = %v, want %q and Berlin", vmess["ps"], vmess["serverDescription"], malformed)
	}
}
