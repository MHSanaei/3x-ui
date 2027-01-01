package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/op/go-logging"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

func TestOutboundSubscriptionCreatePropagatesAllocationDatabaseFailures(t *testing.T) {
	setupSettingTestDB(t)
	db := database.GetDB()
	const callback = "test:fail_outbound_subscription_query"
	errInjected := errors.New("injected outbound subscription query failure")
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "outbound_subscriptions" {
			tx.AddError(errInjected)
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Query().Remove(callback); err != nil {
			t.Errorf("remove query callback: %v", err)
		}
	})

	for _, tc := range []struct {
		name      string
		tagPrefix string
		operation string
	}{
		{name: "default prefix query", tagPrefix: "", operation: "prefix allocation"},
		{name: "priority count query", tagPrefix: "custom-", operation: "priority allocation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created, err := (&OutboundSubscriptionService{}).Create("test", "https://1.1.1.1/sub", tc.tagPrefix, "", true, 600, false, false, false)
			if !errors.Is(err, errInjected) {
				t.Fatalf("Create error = %v, want injected %s query failure", err, tc.operation)
			}
			if created != nil {
				t.Fatalf("Create returned row %+v after %s query failure", created, tc.operation)
			}
		})
	}
}

func TestOutboundSubscriptionUpdatePropagatesPrefixQueryFailureWithoutMutation(t *testing.T) {
	setupSettingTestDB(t)
	db := database.GetDB()
	original := &model.OutboundSubscription{
		Remark: "before", Url: "https://1.1.1.1/original", TagPrefix: "custom-",
		Enabled: true, UpdateInterval: 600,
	}
	if err := db.Create(original).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}

	errInjected := errors.New("injected update prefix query failure")
	queryCount := 0
	const callback = "test:fail_update_prefix_query"
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "outbound_subscriptions" {
			return
		}
		queryCount++
		if queryCount == 2 {
			tx.AddError(errInjected)
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Query().Remove(callback); err != nil {
			t.Errorf("remove query callback: %v", err)
		}
	})

	err := (&OutboundSubscriptionService{}).Update(
		original.Id, "after", "https://1.1.1.1/changed", "", "", false, 1200, false, false, false,
	)
	if !errors.Is(err, errInjected) {
		t.Fatalf("Update error = %v, want injected prefix query failure", err)
	}
	if queryCount != 2 {
		t.Fatalf("outbound subscription queries = %d, want Get plus prefix allocation", queryCount)
	}

	var got model.OutboundSubscription
	if err := db.First(&got, original.Id).Error; err != nil {
		t.Fatalf("reload subscription: %v", err)
	}
	if got.Remark != original.Remark || got.Url != original.Url || got.TagPrefix != original.TagPrefix ||
		got.Enabled != original.Enabled || got.UpdateInterval != original.UpdateInterval {
		t.Fatalf("subscription changed after failed allocation: got %+v, want %+v", got, *original)
	}
}

func TestOutboundSubscriptionRefreshUsesCustomUserAgent(t *testing.T) {
	setupSettingTestDB(t)
	const wantUserAgent = "ClashMetaForAndroid/2.11.13"
	var gotUserAgent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.UserAgent()
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@1.1.1.1:443?security=tls&type=tcp#node"))
	}))
	t.Cleanup(server.Close)

	sub := &model.OutboundSubscription{
		Url: server.URL, AllowPrivate: true, UserAgent: wantUserAgent, TagPrefix: "test-",
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	if _, err := (&OutboundSubscriptionService{}).Refresh(sub.Id); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if gotUserAgent != wantUserAgent {
		t.Fatalf("User-Agent = %q, want %q", gotUserAgent, wantUserAgent)
	}
}

// serveOutboundSubscription seeds a subscription whose URL returns body(n) for the n-th fetch.
func serveOutboundSubscription(t *testing.T, tagPrefix string, body func(n int) string) int {
	t.Helper()
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = w.Write([]byte(body(requests)))
	}))
	t.Cleanup(server.Close)
	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: tagPrefix}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	return sub.Id
}

func refreshOutboundTags(t *testing.T, subID int) (tags []string, byAddress map[string]string) {
	t.Helper()
	obs, err := (&OutboundSubscriptionService{}).Refresh(subID)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	byAddress = map[string]string{}
	for _, ob := range obs {
		m := ob.(map[string]any)
		tag, _ := m["tag"].(string)
		settings := m["settings"].(map[string]any)
		address, _ := settings["address"].(string)
		tags = append(tags, tag)
		byAddress[address] = tag
	}
	return tags, byAddress
}

func activeOutboundTags(svc *OutboundSubscriptionService) ([]string, error) {
	active, err := svc.AllActiveOutbounds()
	return OutboundTags(active), err
}

func TestOutboundSubscriptionRefreshKeepsTagsWhenRealityParamsRotate(t *testing.T) {
	setupSettingTestDB(t)
	pbk := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	const id = "00000000-0000-4000-8000-000000000000"
	type server struct{ remark, address string }
	// A 3x-ui upstream picks sid and sni at random per request, and older releases spx too (#6556).
	links := map[string]func(s server, n int) string{
		"vless": func(s server, n int) string {
			return fmt.Sprintf(
				"vless://%s@%s:443?type=tcp&security=reality&pbk=%s&fp=chrome&sni=sni%d.example.com&sid=%02x&spx=%%2F%d#%s",
				id, s.address, pbk, n, n, n, s.remark)
		},
		"vmess": func(s server, n int) string {
			raw := fmt.Sprintf(
				`{"v":"2","ps":%q,"add":%q,"port":443,"id":%q,"net":"tcp","tls":"reality","pbk":%q,"fp":"chrome","sni":"sni%d.example.com","sid":"%02x","spx":"/%d"}`,
				s.remark, s.address, id, pbk, n, n, n)
			return "vmess://" + base64.StdEncoding.EncodeToString([]byte(raw))
		},
	}

	steps := []struct {
		name    string
		servers []server
		want    map[string]string
	}{
		{
			"initial fetch",
			[]server{{"France", "1.1.1.1"}, {"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"1.1.1.1": "france", "8.8.8.8": "germany", "9.9.9.9": "sweden"},
		},
		{
			"France removed",
			[]server{{"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"8.8.8.8": "germany", "9.9.9.9": "sweden"},
		},
		{
			"new France added first",
			[]server{{"France", "1.0.0.1"}, {"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"1.0.0.1": "france", "8.8.8.8": "germany", "9.9.9.9": "sweden"},
		},
	}
	for scheme, link := range links {
		t.Run(scheme, func(t *testing.T) {
			var servers []server
			subID := serveOutboundSubscription(t, scheme, func(n int) string {
				lines := make([]string, 0, len(servers))
				for _, s := range servers {
					lines = append(lines, link(s, n))
				}
				return strings.Join(lines, "\n")
			})
			for _, step := range steps {
				servers = step.servers
				want := map[string]string{}
				for address, country := range step.want {
					want[address] = scheme + "-" + country
				}
				if _, got := refreshOutboundTags(t, subID); !maps.Equal(got, want) {
					t.Fatalf("%s: tags by address = %v, want %v", step.name, got, want)
				}
			}
		})
	}
}

func TestOutboundSubscriptionRefreshKeepsTagsOfRepeatedLink(t *testing.T) {
	setupSettingTestDB(t)
	const link = "vless://00000000-0000-4000-8000-000000000000@1.1.1.1:443?security=tls&type=tcp"
	subID := serveOutboundSubscription(t, "p-", func(int) string { return link + "#A\n" + link + "#B" })

	want := []string{"p-a", "p-b"}
	for refresh := 1; refresh <= 3; refresh++ {
		if got, _ := refreshOutboundTags(t, subID); !slices.Equal(got, want) {
			t.Fatalf("refresh %d: tags = %v, want %v", refresh, got, want)
		}
	}
}

// Earlier releases stored shadowsocks identities with the IPv6 brackets: a provider reordering
// the links on the first refresh after an upgrade must not swap their tags by position.
func TestOutboundSubscriptionRefreshKeepsStoredShadowsocksIPv6Tags(t *testing.T) {
	setupSettingTestDB(t)
	modern := "ss://" + base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:pw-a")) + "@[2001:db8::1]:8388#A"
	legacy := "ss://" + base64.StdEncoding.EncodeToString([]byte("aes-256-gcm:pw-b@[2001:db8::2]:8388")) + "#B"
	subID := serveOutboundSubscription(t, "p-", func(int) string { return legacy + "\n" + modern })
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Updates(map[string]any{
		"link_identities":        `{"ss:aes-256-gcm:pw-a@[2001:db8::1]:8388":"p-one","ss:aes-256-gcm:pw-b@[2001:db8::2]:8388":"p-two"}`,
		"last_fetched_outbounds": `[{"protocol":"shadowsocks","tag":"p-one"},{"protocol":"shadowsocks","tag":"p-two"}]`,
	}).Error; err != nil {
		t.Fatalf("store identities: %v", err)
	}

	want := map[string]string{"2001:db8::1": "p-one", "2001:db8::2": "p-two"}
	if _, got := refreshOutboundTags(t, subID); !maps.Equal(got, want) {
		t.Fatalf("tags by address = %v, want %v", got, want)
	}
}

// v3.13.5 and older kept sid, sni and spx in a vmess REALITY identity: a server the provider removed
// before the first refresh after an upgrade must not hand its tag to the next one.
func TestOutboundSubscriptionRefreshKeepsStoredVmessRealityTags(t *testing.T) {
	setupSettingTestDB(t)
	pbk := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	fields := func(address, sni string) string {
		return fmt.Sprintf(`"add":%q,"fp":"chrome","id":"00000000-0000-4000-8000-000000000000","net":"tcp","pbk":%q,"port":443`, address, pbk) +
			fmt.Sprintf(`,"sid":"ab","sni":%q,"spx":"/","tls":"reality","v":"2"}`, sni)
	}
	link := func(remark, address, sni string) string {
		return "vmess://" + base64.StdEncoding.EncodeToString([]byte(`{"ps":"`+remark+`",`+fields(address, sni)))
	}
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return link("Berlin", "8.8.8.8", "b.example.com") + "\n" + link("Bonn", "8.8.8.8", "a.example.com")
	})
	stored, _ := json.Marshal(map[string]string{
		"vmess:{" + fields("1.1.1.1", "f.example.com"): "p-france",
		"vmess:{" + fields("8.8.8.8", "b.example.com"): "p-berlin",
		"vmess:{" + fields("8.8.8.8", "a.example.com"): "p-bonn",
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Updates(map[string]any{
		"link_identities":        string(stored),
		"last_fetched_outbounds": `[{"protocol":"vmess","tag":"p-france"},{"protocol":"vmess","tag":"p-berlin"},{"protocol":"vmess","tag":"p-bonn"}]`,
	}).Error; err != nil {
		t.Fatalf("store identities: %v", err)
	}

	want := []string{"p-berlin", "p-bonn"}
	for refresh := 1; refresh <= 2; refresh++ {
		if got, _ := refreshOutboundTags(t, subID); !slices.Equal(got, want) {
			t.Fatalf("refresh %d: tags = %v, want %v", refresh, got, want)
		}
	}
}

// v3.13.5 and older named the cipher in a shadowsocks identity as the link did, and a 3x-ui provider
// renames it with its update: a server removed in between must not hand its tag to the next one.
func TestOutboundSubscriptionRefreshKeepsStoredShadowsocksCipherTags(t *testing.T) {
	for _, served := range []string{"chacha20-ietf-poly1305", "chacha20-poly1305", "AEAD_CHACHA20_POLY1305"} {
		t.Run("provider serves "+served, func(t *testing.T) {
			setupSettingTestDB(t)
			link := func(password, host string) string {
				return "ss://" + base64.RawURLEncoding.EncodeToString([]byte(served+":"+password)) + "@" + host + ":8388#new"
			}
			subID := serveOutboundSubscription(t, "p-", func(int) string {
				return link("p#1", "8.8.8.8") + strings.Repeat("\n"+link("pw", "[2001:db8::1]"), 3)
			})
			if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Updates(map[string]any{
				"link_identities": `{"ss:chacha20-poly1305:p#2@1.1.1.1:8388":"p-france","ss:chacha20-poly1305:p#1@8.8.8.8:8388":"p-germany",` +
					`"ss:chacha20-poly1305:pw@[2001:db8::1]:8388":"p-sweden","ss:chacha20-poly1305:pw@[2001:db8::1]:8388#1":"p-norway","ss:aead_chacha20_poly1305:pw@[2001:db8::1]:8388":"p-denmark"}`,
				"last_fetched_outbounds": `[{"protocol":"shadowsocks","tag":"p-france"},{"protocol":"shadowsocks","tag":"p-germany"},` +
					`{"protocol":"shadowsocks","tag":"p-sweden"},{"protocol":"shadowsocks","tag":"p-norway"},{"protocol":"shadowsocks","tag":"p-denmark"}]`,
			}).Error; err != nil {
				t.Fatalf("store identities: %v", err)
			}

			want := []string{"p-germany", "p-sweden", "p-norway", "p-denmark"}
			for refresh := 1; refresh <= 2; refresh++ {
				if got, _ := refreshOutboundTags(t, subID); !slices.Equal(got, want) {
					t.Fatalf("refresh %d: tags = %v, want %v", refresh, got, want)
				}
			}
			// A panel rolled back to such a release looks a server up by the name its link has.
			sub, err := (&OutboundSubscriptionService{}).Get(subID)
			if err != nil {
				t.Fatal(err)
			}
			stored := map[string]string{}
			if err := json.Unmarshal([]byte(sub.LinkIdentities), &stored); err != nil {
				t.Fatal(err)
			}
			if got := stored["ss:"+served+":p#1@8.8.8.8:8388"]; got != "p-germany" {
				t.Errorf("stored identities = %v, want p-germany under the link's own cipher name", stored)
			}
		})
	}
}

// A list can hold one server under both cipher names. Its stored identities then coincide, and the one
// that moves must not push out the tag of the one that is current already.
func TestOutboundSubscriptionRefreshKeepsTagsOfAServerUnderTwoCipherNames(t *testing.T) {
	setupSettingTestDB(t)
	link := func(method, host string) string {
		return "ss://" + base64.RawURLEncoding.EncodeToString([]byte(method+":pw")) + "@" + host + ":8388#new"
	}
	const clientName, oldName = "chacha20-ietf-poly1305", "chacha20-poly1305"
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return strings.Join([]string{link(clientName, "1.1.1.1"), link(oldName, "1.1.1.1"), link(clientName, "1.1.1.1"), link(oldName, "8.8.8.8")}, "\n")
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Updates(map[string]any{
		"link_identities": `{"ss:chacha20-poly1305:pw@9.9.9.9:8388":"p-gone","ss:chacha20-ietf-poly1305:pw@1.1.1.1:8388":"p-one","ss:chacha20-poly1305:pw@1.1.1.1:8388":"p-two",` +
			`"ss:chacha20-ietf-poly1305:pw@1.1.1.1:8388#1":"p-three","ss:chacha20-poly1305:pw@8.8.8.8:8388":"p-other"}`,
		"last_fetched_outbounds": `[{"protocol":"shadowsocks","tag":"p-gone"},{"protocol":"shadowsocks","tag":"p-one"},{"protocol":"shadowsocks","tag":"p-two"},` +
			`{"protocol":"shadowsocks","tag":"p-three"},{"protocol":"shadowsocks","tag":"p-other"}]`,
	}).Error; err != nil {
		t.Fatalf("store identities: %v", err)
	}

	want := []string{"p-one", "p-two", "p-three", "p-other"}
	for refresh := 1; refresh <= 2; refresh++ {
		if got, _ := refreshOutboundTags(t, subID); !slices.Equal(got, want) {
			t.Fatalf("refresh %d: tags = %v, want %v", refresh, got, want)
		}
	}
}

func TestOutboundSubscriptionRefreshAlignsPositionsPastCoreRejectedLink(t *testing.T) {
	setupSettingTestDB(t)
	// The unencrypted first link is dropped by the core; B and C then rotate their UUID.
	subID := serveOutboundSubscription(t, "p-", func(n int) string {
		uuid := fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
		return "vless://00000000-0000-4000-8000-000000000000@1.1.1.1:443?security=none&type=tcp#Plain\n" +
			"vless://" + uuid + "@8.8.8.8:443?security=tls&type=tcp#B\n" +
			"vless://" + uuid + "@9.9.9.9:443?security=tls&type=tcp#C"
	})

	want := map[string]string{"8.8.8.8": "p-b", "9.9.9.9": "p-c"}
	for refresh := 1; refresh <= 2; refresh++ {
		if _, got := refreshOutboundTags(t, subID); !maps.Equal(got, want) {
			t.Fatalf("refresh %d: tags by address = %v, want %v", refresh, got, want)
		}
	}
}

func TestReadBoundedOutboundSubscriptionBody(t *testing.T) {
	t.Run("accepts body at the limit", func(t *testing.T) {
		want := bytes.Repeat([]byte("a"), int(maxOutboundSubscriptionBytes))
		got, err := readBoundedOutboundSubscriptionBody(bytes.NewReader(want))
		if err != nil {
			t.Fatalf("readBoundedOutboundSubscriptionBody: %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("body mismatch: got %d bytes, want %d", len(got), len(want))
		}
	})

	t.Run("rejects body over the limit", func(t *testing.T) {
		body := bytes.Repeat([]byte("b"), int(maxOutboundSubscriptionBytes)+1)
		got, err := readBoundedOutboundSubscriptionBody(bytes.NewReader(body))
		if !errors.Is(err, errOutboundSubscriptionBodyTooLarge) {
			t.Fatalf("error = %v, want errOutboundSubscriptionBodyTooLarge", err)
		}
		if got != nil {
			t.Fatalf("oversized body returned %d bytes, want nil", len(got))
		}
	})
}

func TestDefaultPrefixNumber(t *testing.T) {
	mk := func(id int, prefix string) *model.OutboundSubscription {
		return &model.OutboundSubscription{Id: id, TagPrefix: prefix}
	}
	cases := []struct {
		name      string
		subs      []*model.OutboundSubscription
		excludeId int
		want      int
	}{
		{"no subscriptions starts at 1", nil, 0, 1},
		{"sequential prefixes give the next", []*model.OutboundSubscription{mk(1, "sub1-"), mk(2, "sub2-")}, 0, 3},
		{"reuses the lowest freed number", []*model.OutboundSubscription{mk(2, "sub2-")}, 0, 1},
		{"legacy blank prefix reserves its id", []*model.OutboundSubscription{mk(1, ""), mk(5, "sub3-")}, 0, 2},
		{"custom prefixes are ignored", []*model.OutboundSubscription{mk(1, "hk-"), mk(2, "jp-")}, 0, 1},
		{"excludes the edited subscription", []*model.OutboundSubscription{mk(5, "sub2-")}, 5, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := defaultPrefixNumber(c.subs, c.excludeId); got != c.want {
				t.Fatalf("got %d, want %d", got, c.want)
			}
		})
	}
}

func TestAssignStableTags(t *testing.T) {
	t.Run("reuses the tag mapped to a known identity", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "JP-Tokyo"}}
		prev := map[string]string{"id-abc": "sub1-keepme"}
		got := assignStableTags(parsed, []string{"id-abc"}, prev, nil, 1, "")
		if got[0] != "sub1-keepme" {
			t.Fatalf("got %q, want sub1-keepme", got[0])
		}
		if parsed[0]["tag"] != "sub1-keepme" {
			t.Fatalf("tag was not written back into the outbound: %v", parsed[0]["tag"])
		}
	})

	t.Run("falls back to the previous tag at the same position", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "JP-Tokyo"}}
		prev := map[string]string{"id-gone": "sub1-oldpos"}
		got := assignStableTags(parsed, []string{"id-new"}, prev, map[int]string{0: "sub1-oldpos"}, 1, "")
		if got[0] != "sub1-oldpos" {
			t.Fatalf("got %q, want sub1-oldpos", got[0])
		}
	})

	t.Run("does not let an inserted link steal a stable tag", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Poland"}, {"tag": "NewServer"}, {"tag": "Netherlands"}}
		prev := map[string]string{
			"id-poland":      "sub1-poland",
			"id-netherlands": "sub1-netherlands",
		}
		prevTagByIndex := map[int]string{0: "sub1-poland", 1: "sub1-netherlands"}

		got := assignStableTags(parsed, []string{"id-poland", "id-new", "id-netherlands"}, prev, prevTagByIndex, 1, "")
		want := []string{"sub1-poland", "sub1-newserver", "sub1-netherlands"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("does not let a fresh tag steal a stable tag", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Netherlands"}, {"tag": "Renamed"}}
		prev := map[string]string{"id-netherlands": "sub1-netherlands"}

		got := assignStableTags(parsed, []string{"id-new", "id-netherlands"}, prev, nil, 1, "")
		want := []string{"sub1-netherlands-1", "sub1-netherlands"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("skips reserved tags while adding a suffix", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Netherlands"}, {"tag": "First"}, {"tag": "Second"}}
		prev := map[string]string{
			"id-first":  "sub1-netherlands",
			"id-second": "sub1-netherlands-1",
		}

		got := assignStableTags(parsed, []string{"id-new", "id-first", "id-second"}, prev, nil, 1, "")
		want := []string{"sub1-netherlands-2", "sub1-netherlands", "sub1-netherlands-1"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("allocates a fresh tag with the default sub<id>- prefix", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Tokyo"}}
		got := assignStableTags(parsed, []string{"id-x"}, nil, nil, 7, "")
		want := link.SuggestTag("sub7-", "Tokyo", 0)
		if got[0] != want {
			t.Fatalf("got %q, want %q", got[0], want)
		}
	})

	t.Run("uses a custom prefix for fresh tags", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Tokyo"}}
		got := assignStableTags(parsed, []string{"id-x"}, nil, nil, 1, "hk-")
		want := link.SuggestTag("hk-", "Tokyo", 0)
		if got[0] != want {
			t.Fatalf("got %q, want %q", got[0], want)
		}
	})

	t.Run("disambiguates colliding tags with a -N suffix", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Same"}, {"tag": "Same"}}
		got := assignStableTags(parsed, []string{"id1", "id2"}, nil, nil, 1, "p-")
		base := link.SuggestTag("p-", "Same", 0)
		if got[0] != base {
			t.Fatalf("got[0] = %q, want %q", got[0], base)
		}
		if got[1] != base+"-1" {
			t.Fatalf("got[1] = %q, want %q", got[1], base+"-1")
		}
	})

	t.Run("regenerates tags with new prefix when tagPrefix changed (#7110)", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "canada-1"}}
		prev := map[string]string{"id-canada": "gh-canada-1"}
		prevPos := map[int]string{0: "gh-canada-1"}
		got := assignStableTags(parsed, []string{"id-canada"}, prev, prevPos, 1, "gh1-")
		want := "gh1-canada-1"
		if got[0] != want {
			t.Fatalf("got %q, want %q (old tag with old prefix must not be preserved)", got[0], want)
		}
	})

	t.Run("keeps an identity's tag when its remark shrinks to a suffix of the old one", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "DE"}}
		prev := map[string]string{"id-1": "gh-premium-de"}
		got := assignStableTags(parsed, []string{"id-1"}, prev, map[int]string{0: "gh-premium-de"}, 1, "gh-")
		if got[0] != "gh-premium-de" {
			t.Fatalf("got %q, want gh-premium-de: a renamed remark must not move the tag routing rules name", got[0])
		}
	})

	t.Run("a dash-only prefix adds nothing, so stored tags keep matching", func(t *testing.T) {
		parsed := []link.Outbound{{"tag": "Tokyo-2"}}
		prev := map[string]string{"id-1": "tokyo"}
		got := assignStableTags(parsed, []string{"id-1"}, prev, nil, 1, "-")
		if got[0] != "tokyo" {
			t.Fatalf("got %q, want tokyo", got[0])
		}
	})
}

// TestOutboundsContainTag covers the guard that ensures the outbound under test
// is present in the HTTP-probe config. Subscription outbounds aren't part of the
// template outbounds the frontend sends as allOutbounds, so the probe must append
// the tested outbound when its tag is missing (otherwise burstObservatory has
// nothing to probe and every subscription test times out).
func TestOutboundsContainTag(t *testing.T) {
	template := []any{
		map[string]any{"tag": "direct", "protocol": "freedom"},
		map[string]any{"tag": "blocked", "protocol": "blackhole"},
	}
	if !outboundsContainTag(template, "direct") {
		t.Fatal("expected tag 'direct' to be found")
	}
	if outboundsContainTag(template, "sub1-tokyo") {
		t.Fatal("expected subscription tag to be absent from template outbounds")
	}
	if outboundsContainTag(nil, "anything") {
		t.Fatal("expected empty slice to contain no tags")
	}
	// Tolerates non-map / untagged entries without panicking.
	mixed := []any{"not-a-map", map[string]any{"protocol": "freedom"}}
	if outboundsContainTag(mixed, "direct") {
		t.Fatal("expected no match among untagged/non-map entries")
	}
}

// TestSanitizePublicHTTPURLRejectsPrivateAndBadSchemes covers the SSRF guard used
// when fetching subscription URLs. All rejected cases use literal IPs or bad
// schemes so the test never performs real DNS resolution.
func TestSanitizePublicHTTPURLRejectsPrivateAndBadSchemes(t *testing.T) {
	rejected := []string{
		"http://127.0.0.1/sub",                    // loopback
		"http://10.0.0.1/x",                       // private
		"http://192.168.1.1",                      // private
		"http://169.254.169.254/latest/meta-data", // link-local (cloud metadata)
		"http://[::1]:8080/sub",                   // IPv6 loopback
		"http://0.0.0.0",                          // unspecified
		"ftp://example.com/x",                     // unsupported scheme
		"file:///etc/passwd",                      // unsupported scheme
	}
	for _, raw := range rejected {
		if _, err := SanitizePublicHTTPURL(raw, false); err == nil {
			t.Errorf("expected %q to be rejected, got nil error", raw)
		}
	}

	t.Run("allows a public literal IP without DNS", func(t *testing.T) {
		got, err := SanitizePublicHTTPURL("http://8.8.8.8/sub", false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "http://8.8.8.8/sub" {
			t.Fatalf("got %q, want http://8.8.8.8/sub", got)
		}
	})
}

// outboundsContainTag mirrors the small helper in the outbound subpackage so
// these subscription tests can assert on tag presence without importing it.
func outboundsContainTag(outbounds []any, tag string) bool {
	for _, ob := range outbounds {
		if m, ok := ob.(map[string]any); ok {
			if t, _ := m["tag"].(string); t == tag {
				return true
			}
		}
	}
	return false
}

// The core dials a subscription outbound's server itself, so a provider must not point
// one at Xray's credential-less API, whatever allowPrivate says, nor steer the dial past the check.
func TestOutboundSubscriptionRefreshDropsLinksIntoXrayListeners(t *testing.T) {
	setupSettingTestDB(t)
	const uuid = "00000000-0000-4000-8000-000000000000"
	srv := url.QueryEscape(`{"downloadSettings":{"address":"8.8.8.8","port":443,"network":"xhttp","sockopt":{"addressPortStrategy":"SrvPortAndAddress"}}}`)
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return "vless://" + uuid + "@127.0.0.1:62789?security=tls&type=tcp#Api\n" +
			"vless://" + uuid + "@8.8.8.8:443?security=tls&type=tcp#B\n" +
			"vless://" + uuid + "@8.8.8.8:443?security=tls&type=xhttp&extra=" + srv + "#Srv"
	})
	tags, _ := refreshOutboundTags(t, subID)
	if !slices.Equal(tags, []string{"p-b"}) {
		t.Fatalf("stored tags = %v, want only p-b", tags)
	}
	sub, err := (&OutboundSubscriptionService{}).Get(subID)
	if err != nil || !strings.Contains(sub.LastError, "dropped 2 outbound(s)") {
		t.Fatalf("lastError = %q (%v), want the two refused links reported", sub.LastError, err)
	}
}

func TestActiveOutboundsDropStoredPrivateDialTargets(t *testing.T) {
	setupSettingTestDB(t)
	stored := `[{"tag":"p-lan","protocol":"vless","settings":{"address":"10.0.0.7","port":443,"id":"00000000-0000-4000-8000-000000000000","encryption":"none"},"streamSettings":{"network":"tcp","security":"tls"}},` +
		`{"tag":"p-pub","protocol":"vless","settings":{"address":"8.8.8.8","port":443,"id":"00000000-0000-4000-8000-000000000000","encryption":"none"},"streamSettings":{"network":"tcp","security":"tls"}}]`
	sub := &model.OutboundSubscription{Url: "https://provider.example/sub", TagPrefix: "p-", Enabled: true, LastFetchedOutbounds: stored}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	obs, err := (&OutboundSubscriptionService{}).AllActiveOutbounds()
	if err != nil {
		t.Fatalf("AllActiveOutbounds: %v", err)
	}
	if outboundsContainTag(obs, "p-lan") || !outboundsContainTag(obs, "p-pub") {
		t.Fatalf("active outbounds = %v, want the stored LAN target dropped and the public one kept", obs)
	}
}

func TestNamesInternalHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1": true, " [::1]:62789 ": true, "fe80::1%eth0": true, "10.1.2.3:80": true,
		"localhost": true, "api.localhost.": true, "intranet": true, "": true, "env:HOME": true,
		"8.8.8.8": false, "cdn.example.com": false, "[2001:4860:4860::8888]:443": false,
	} {
		if got := namesInternalHost(host); got != want {
			t.Errorf("namesInternalHost(%q) = %v, want %v", host, got, want)
		}
	}
}

// The provider decides when its answer arrives, so an admin's delete or disable in the
// meantime must survive the refresh that read the row before the download.
func TestOutboundSubscriptionRefreshKeepsAdminChangesMadeDuringTheFetch(t *testing.T) {
	setupSettingTestDB(t)
	const body = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B"
	var during func(id int)
	var subID int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		during(subID)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	svc := &OutboundSubscriptionService{}
	create := func() {
		t.Helper()
		sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-", Enabled: true}
		if err := database.GetDB().Create(sub).Error; err != nil {
			t.Fatalf("seed subscription: %v", err)
		}
		subID = sub.Id
	}

	create()
	during = func(id int) { _ = svc.Delete(id) }
	if _, err := svc.Refresh(subID); err == nil {
		t.Fatalf("Refresh of a subscription deleted mid-fetch succeeded")
	}
	var count int64
	database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Count(&count)
	if count != 0 {
		t.Fatalf("subscription deleted during the fetch was re-created")
	}

	create()
	during = func(id int) {
		database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", id).Update("enabled", false)
	}
	if _, err := svc.Refresh(subID); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	got, err := svc.Get(subID)
	if err != nil || got.Enabled || !strings.Contains(got.LastFetchedOutbounds, "8.8.8.8") {
		t.Fatalf("after disable mid-fetch: enabled=%v outbounds=%q (%v), want disabled with the fetch stored", got.Enabled, got.LastFetchedOutbounds, err)
	}
}

// A subscription URL is the credential for the provider account; fetch errors are
// logged and stored, so they may name the host but never the path or query.
func TestOutboundSubscriptionFetchErrorsKeepTheURLSecret(t *testing.T) {
	setupSettingTestDB(t)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	const token = "s3cr3t-token"
	address := strings.Replace(closed.URL, "http://", "http://me:"+token+"@", 1) + "/sub/" + token + "?key=" + token
	sub := &model.OutboundSubscription{Url: address, AllowPrivate: true, TagPrefix: "p-"}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	_, err := (&OutboundSubscriptionService{}).Refresh(sub.Id)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("Refresh error = %v, want a failure that does not quote the URL", err)
	}
	stored, _ := (&OutboundSubscriptionService{}).Get(sub.Id)
	if stored.LastError == "" || strings.Contains(stored.LastError, token) {
		t.Fatalf("lastError = %q, want a failure that does not quote the URL", stored.LastError)
	}
	_, err = (&OutboundSubscriptionService{}).Create("r", "https://provider.example/sub/"+token+"%zz", "", "", true, 600, false, false, false)
	if err == nil || strings.Contains(err.Error(), token) {
		t.Fatalf("Create error = %v, want a parse failure that does not quote the URL", err)
	}
}

func TestOutboundSubscriptionPreviewStoresNothing(t *testing.T) {
	setupSettingTestDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B"))
	}))
	t.Cleanup(server.Close)
	obs, err := (&OutboundSubscriptionService{}).Preview(server.URL, "", true, false)
	if err != nil || len(obs) != 1 {
		t.Fatalf("Preview = %v, %v; want the one outbound", obs, err)
	}
	var count int64
	database.GetDB().Model(&model.OutboundSubscription{}).Count(&count)
	if count != 0 {
		t.Fatalf("Preview left %d subscription row(s) behind", count)
	}
}

// Each fetch builds its own transport; whatever it leaves parked would otherwise live
// for as long as the provider keeps the connection open.
func TestOutboundSubscriptionRefreshLeavesNoIdleConnection(t *testing.T) {
	setupSettingTestDB(t)
	var open atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#B"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	server.Start()
	t.Cleanup(server.Close)
	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-"}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	for range 3 {
		if _, err := (&OutboundSubscriptionService{}).Refresh(sub.Id); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d connection(s) to the provider still open after the refreshes", n)
	}
}

// One document must not turn into an unbounded number of outbounds: each is held,
// validated and merged into the core's config.
func TestOutboundSubscriptionRefreshCapsTheNumberOfLinks(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return strings.Repeat("ss://YWVzLTEyOC1nY206cA@8.8.8.8:8388#s\n", link.MaxSubscriptionOutbounds+5)
	})
	obs, err := (&OutboundSubscriptionService{}).Refresh(subID)
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if len(obs) != link.MaxSubscriptionOutbounds {
		t.Fatalf("stored %d outbounds, want the cap of %d", len(obs), link.MaxSubscriptionOutbounds)
	}
	sub, _ := (&OutboundSubscriptionService{}).Get(subID)
	if !strings.Contains(sub.LastError, strconv.Itoa(link.MaxSubscriptionOutbounds)) {
		t.Fatalf("lastError = %q, want the cut reported", sub.LastError)
	}
}

// A provider's wireguard fields must not configure the host: the kernel TUN path
// installs its addresses and routes, so subscription outbounds stay in userspace.
func TestOutboundSubscriptionWireguardStaysOffKernelTun(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return "wireguard://JOSLNr3Kk8BViwrrTJ2M19gRBbGttnRfApY3nQ3fdT8%3D@8.8.8.8:51820?publickey=biSnuvUOX2pmtzf249FK8UGSq2PQslGSdoj4UqH4yew%3D&address=10.0.0.2%2F32#wg"
	})
	obs, err := (&OutboundSubscriptionService{}).Refresh(subID)
	if err != nil || len(obs) != 1 {
		t.Fatalf("Refresh = %v, %v", obs, err)
	}
	stored := `[{"tag":"p-old","protocol":"wireguard","settings":{"secretKey":"JOSLNr3Kk8BViwrrTJ2M19gRBbGttnRfApY3nQ3fdT8=","address":["10.0.0.2/32"],"peers":[{"publicKey":"biSnuvUOX2pmtzf249FK8UGSq2PQslGSdoj4UqH4yew=","endpoint":"8.8.8.8:51820"}]}}]`
	old := &model.OutboundSubscription{Url: "https://provider.example/sub", TagPrefix: "q-", Enabled: true, LastFetchedOutbounds: stored}
	if err := database.GetDB().Create(old).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("enabled", true).Error; err != nil {
		t.Fatalf("enable: %v", err)
	}
	active, err := (&OutboundSubscriptionService{}).AllActiveOutbounds()
	if err != nil || len(active) != 2 {
		t.Fatalf("AllActiveOutbounds = %v, %v", active, err)
	}
	for _, ob := range append(obs, active...) {
		settings, _ := ob.(map[string]any)["settings"].(map[string]any)
		if settings["noKernelTun"] != true {
			t.Fatalf("subscription wireguard outbound without noKernelTun: %v", ob)
		}
	}
}

// Releases up to 3.13.5 stored an obfuscated Hysteria2 link with port hopping in an order the core
// refuses to dial; the row has to work without waiting for a refresh.
func TestStoredSubscriptionOutboundDialsWithItsSocketMaskLast(t *testing.T) {
	setupSettingTestDB(t)
	const (
		hop        = `{"settings":{"mode":"intervalRemote","remotePorts":"20000-30000"},"type":"udphop"}`
		salamander = `{"settings":{"password":"s3cr3t"},"type":"salamander"}`
	)
	sub := &model.OutboundSubscription{
		Url: "https://provider.example/sub", TagPrefix: "p-", Enabled: true,
		LastFetchedOutbounds: `[{"tag":"p-hy","protocol":"hysteria","settings":{"address":"8.8.8.8","port":443,"version":2},
			"streamSettings":{"network":"hysteria","security":"tls","hysteriaSettings":{"version":2,"auth":"a"},
			"finalmask":{"udp":[` + hop + `,` + salamander + `]}}}]`,
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	active, err := (&OutboundSubscriptionService{}).AllActiveOutbounds()
	if err != nil || len(active) != 1 {
		t.Fatalf("AllActiveOutbounds = %v, %v", active, err)
	}
	stream, _ := active[0].(map[string]any)["streamSettings"].(map[string]any)
	got, err := json.Marshal(stream["finalmask"])
	if want := `{"udp":[` + salamander + `,` + hop + `]}`; err != nil || string(got) != want {
		t.Fatalf("finalmask = %s (%v), want %s", got, err, want)
	}
}

func TestOutboundSubscriptionCreateKeepsItDisabled(t *testing.T) {
	setupSettingTestDB(t)
	sub, err := (&OutboundSubscriptionService{}).Create("r", "https://1.1.1.1/sub", "", "", false, 600, false, false, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	stored, err := (&OutboundSubscriptionService{}).Get(sub.Id)
	if err != nil || stored.Enabled {
		t.Fatalf("stored enabled = %v (%v), want the subscription created disabled", stored.Enabled, err)
	}
}

// The core derives an RSA key per xmc mask on every build, so the masks a document may
// spread over its links are budgeted per subscription, before anything is built.
func TestOutboundSubscriptionRefreshCapsXMCMasks(t *testing.T) {
	setupSettingTestDB(t)
	const xmc = `{"type":"xmc","settings":{"password":"p","profiles":[{"username":"abc","uuid":"00000000-0000-0000-0000-000000000000","texturesValue":"a","texturesSignature":"a"}]}}`
	server := func(address string, masks ...string) string {
		return "vless://00000000-0000-4000-8000-000000000000@" + address + ":443?security=tls&type=tcp&fm=" +
			url.QueryEscape(`{"tcp":[`+strings.Join(masks, ",")+`]}`) + "#" + address + "\n"
	}
	four := []string{xmc, xmc, xmc, xmc}
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return server("1.1.1.1", slices.Repeat([]string{xmc}, 400)...) +
			strings.Repeat(server("1.1.1.3", four...), maxSubscriptionXMCMasks/4) +
			server("1.1.1.4", xmc) +
			server("1.1.1.5", `{"type":"sudoku","settings":{"password":"p"}}`)
	})
	tags, byAddress := refreshOutboundTags(t, subID)
	if _, plain := byAddress["1.1.1.5"]; len(tags) != maxSubscriptionXMCMasks/4+1 || len(byAddress) != 2 || !plain {
		t.Fatalf("kept %d outbounds, tags by address = %v", len(tags), byAddress)
	}
}

// The core's XHTTP dialer panics on a downloadSettings block without an address or on another transport.
func TestOutboundSubscriptionRefreshDropsXhttpDownloadSettingsTheCorePanicsOn(t *testing.T) {
	setupSettingTestDB(t)
	const server = "vless://00000000-0000-4000-8000-000000000000@%s:443?security=tls&type=xhttp&extra=%s#%s\n"
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return fmt.Sprintf(server, "1.1.1.1", url.QueryEscape(`{"downloadSettings":{}}`), "Empty") +
			fmt.Sprintf(server, "8.8.8.8", url.QueryEscape(`{"downloadSettings":{"address":"8.8.4.4","port":443,"network":"tcp"}}`), "Tcp") +
			fmt.Sprintf(server, "9.9.9.9", url.QueryEscape(`{"downloadSettings":{"address":"9.9.9.10","port":443,"network":"xhttp"}}`), "Complete")
	})

	want := map[string]string{"9.9.9.9": "p-complete"}
	if _, got := refreshOutboundTags(t, subID); !maps.Equal(got, want) {
		t.Fatalf("tags by address = %v, want %v", got, want)
	}
}

func TestOutboundSubscriptionUpdateRewritesShortenedPrefixAndPreservesLegacyBlankPrefix(t *testing.T) {
	setupSettingTestDB(t)
	svc := &OutboundSubscriptionService{}

	// 1. Shortening TagPrefix ("eu-de-" -> "eu-") updates stored tags immediately
	// and keeps the shortened prefix across subsequent refreshes.
	subID := serveOutboundSubscription(t, "eu-de-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Frankfurt\n"
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("enabled", true).Error; err != nil {
		t.Fatalf("enable: %v", err)
	}
	tags, _ := refreshOutboundTags(t, subID)
	if !slices.Equal(tags, []string{"eu-de-frankfurt"}) {
		t.Fatalf("initial tags = %v, want [eu-de-frankfurt]", tags)
	}
	subBefore, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if err := svc.Update(subID, "DE", subBefore.Url, "eu-", "", true, 600, true, false, false); err != nil {
		t.Fatalf("Update shortened prefix: %v", err)
	}
	activeTags, err := activeOutboundTags(svc)
	if err != nil || !slices.Equal(activeTags, []string{"eu-frankfurt"}) {
		t.Fatalf("active tags after Update = %v (%v), want [eu-frankfurt]", activeTags, err)
	}
	tagsAfterRefresh, _ := refreshOutboundTags(t, subID)
	if !slices.Equal(tagsAfterRefresh, []string{"eu-frankfurt"}) {
		t.Fatalf("tags after Refresh with shortened prefix = %v, want [eu-frankfurt]", tagsAfterRefresh)
	}

	// 2. Editing a legacy blank-prefix subscription (where sub.Id != 1 and sub1- is free)
	// without touching the blank prefix must keep its sub<id>- tags unchanged.
	legacyID := serveOutboundSubscription(t, "", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000001@8.8.4.4:443?security=tls&type=tcp#Tokyo\n"
	})
	if legacyID == 1 {
		t.Fatalf("expected legacy subscription id > 1, got %d", legacyID)
	}
	wantLegacyTag := fmt.Sprintf("sub%d-tokyo", legacyID)
	legacyTags, _ := refreshOutboundTags(t, legacyID)
	if !slices.Equal(legacyTags, []string{wantLegacyTag}) {
		t.Fatalf("initial legacy tags = %v, want [%s]", legacyTags, wantLegacyTag)
	}
	legacySub, err := svc.Get(legacyID)
	if err != nil {
		t.Fatalf("Get legacy: %v", err)
	}
	if err := svc.Update(legacyID, "edited-remark", legacySub.Url, "", "", true, 900, true, false, false); err != nil {
		t.Fatalf("Update legacy subscription: %v", err)
	}
	legacyAfterUpdate, err := svc.Get(legacyID)
	if err != nil {
		t.Fatalf("Get legacy after Update: %v", err)
	}
	if legacyAfterUpdate.TagPrefix != "" {
		t.Fatalf("legacy TagPrefix = %q, want empty string preserved", legacyAfterUpdate.TagPrefix)
	}
	legacyTagsAfterRefresh, _ := refreshOutboundTags(t, legacyID)
	if !slices.Equal(legacyTagsAfterRefresh, []string{wantLegacyTag}) {
		t.Fatalf("legacy tags after Update+Refresh = %v, want [%s] preserved", legacyTagsAfterRefresh, wantLegacyTag)
	}
}

func TestOutboundSubscriptionCrossSubscriptionCollisionPersistsAndMatchesPanelSurfaces(t *testing.T) {
	setupSettingTestDB(t)
	svc := &OutboundSubscriptionService{}

	sub1 := serveOutboundSubscription(t, "gh-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000011@1.1.1.1:443?security=tls&type=tcp#canada-1\n"
	})
	sub2 := serveOutboundSubscription(t, "gh-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000022@8.8.8.8:443?security=tls&type=tcp#canada-1\n"
	})
	for idx, id := range []int{sub1, sub2} {
		if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", id).Updates(map[string]any{
			"enabled":  true,
			"priority": idx,
		}).Error; err != nil {
			t.Fatalf("enable sub %d: %v", id, err)
		}
	}

	tags1, _ := refreshOutboundTags(t, sub1)
	tags2, _ := refreshOutboundTags(t, sub2)
	if !slices.Equal(tags1, []string{"gh-canada-1"}) {
		t.Fatalf("sub1 persisted tags = %v, want [gh-canada-1]", tags1)
	}
	if !slices.Equal(tags2, []string{"gh-canada-1-1"}) {
		t.Fatalf("sub2 persisted tags = %v, want [gh-canada-1-1]", tags2)
	}

	// The panel must list both distinct tags.
	panelTags, err := activeOutboundTags(svc)
	if err != nil || !slices.Equal(panelTags, []string{"gh-canada-1", "gh-canada-1-1"}) {
		t.Fatalf("active tags = %v (%v), want [gh-canada-1 gh-canada-1-1]", panelTags, err)
	}

	// Reordering subscription priorities or disabling sub1 must not swap sub2's persisted tag.
	if err := svc.Move(sub2, true); err != nil {
		t.Fatalf("Move: %v", err)
	}
	panelTagsAfterMove, err := activeOutboundTags(svc)
	if err != nil || !slices.Equal(panelTagsAfterMove, []string{"gh-canada-1-1", "gh-canada-1"}) {
		t.Fatalf("active tags after Move = %v (%v), want [gh-canada-1-1 gh-canada-1]", panelTagsAfterMove, err)
	}
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub1).Update("enabled", false).Error; err != nil {
		t.Fatalf("disable sub1: %v", err)
	}
	panelTagsAfterDisable, err := activeOutboundTags(svc)
	if err != nil || !slices.Equal(panelTagsAfterDisable, []string{"gh-canada-1-1"}) {
		t.Fatalf("active tags after disabling sub1 = %v (%v), want [gh-canada-1-1]", panelTagsAfterDisable, err)
	}
}

// A vpn:// AmneziaWG link must survive refresh (the core cannot build "amneziawg") and
// reach the core only as its socks bridge, which the core would otherwise refuse.
func TestOutboundSubscriptionAmneziaWGLinkReachesConfigAsBridge(t *testing.T) {
	setupSettingTestDB(t)
	priv, pub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	conf := "[Interface]\nPrivateKey = " + priv + "\nAddress = 10.8.1.2/32\nJc = 4\nJmin = 10\nJmax = 50\nS1 = 30\nS2 = 40\n" +
		"H1 = 1\nH2 = 2\nH3 = 3\nH4 = 4\n# awg\n[Peer]\nPublicKey = " + pub + "\nAllowedIPs = 0.0.0.0/0\nEndpoint = 8.8.8.8:51820"
	subID := serveOutboundSubscription(t, "p-", func(int) string {
		return "vpn://" + base64.RawURLEncoding.EncodeToString([]byte(conf))
	})
	obs, err := (&OutboundSubscriptionService{}).Refresh(subID)
	if err != nil || len(obs) != 1 {
		sub, _ := (&OutboundSubscriptionService{}).Get(subID)
		t.Fatalf("Refresh = %v, %v (lastError %q), want the amneziawg outbound kept", obs, err, sub.LastError)
	}
	tag, _ := obs[0].(map[string]any)["tag"].(string)
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("enabled", true).Error; err != nil {
		t.Fatalf("enable: %v", err)
	}
	cfg, err := (&XrayService{}).GetXrayConfig()
	if err != nil {
		t.Fatalf("GetXrayConfig: %v", err)
	}
	var outbounds []map[string]any
	if err := json.Unmarshal(cfg.OutboundConfigs, &outbounds); err != nil {
		t.Fatal(err)
	}
	for _, ob := range outbounds {
		if ob["tag"] == tag {
			if ob["protocol"] != "socks" {
				t.Fatalf("subscribed amneziawg outbound emitted as %v, want socks", ob["protocol"])
			}
			return
		}
	}
	t.Fatalf("outbound %q missing from generated config", tag)
}

// Issue #7437: an unchanged parse must not rewrite the content columns. The
// job-level consequence (no restart/broadcast) is asserted in internal/web/job.

func TestOutboundSubscriptionFetchAndStoreSkipsUnchangedContentColumns(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "test-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#node"
	})
	svc := &OutboundSubscriptionService{}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("load subscription: %v", err)
	}

	// A blank row counts as changed: the first successful fetch fills the empty config source.
	_, changed, err := svc.fetchAndStore(sub)
	if err != nil {
		t.Fatalf("first fetchAndStore: %v", err)
	}
	if !changed {
		t.Fatal("changed = false on the first fetch of a blank row, want true")
	}
	first, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after first fetch: %v", err)
	}
	storedOutbounds, storedIdentities := first.LastFetchedOutbounds, first.LinkIdentities
	if !strings.Contains(storedOutbounds, "8.8.8.8") || !strings.Contains(storedIdentities, "test-node") {
		t.Fatalf("first fetch stored outbounds=%q identities=%q, want the parsed node in both", storedOutbounds, storedIdentities)
	}

	stale := time.Now().Add(-5 * time.Minute).Unix()
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).
		Update("last_updated", stale).Error; err != nil {
		t.Fatalf("age last_updated: %v", err)
	}
	reloaded, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload for second fetch: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(reloaded); err != nil || changed {
		t.Fatalf("unchanged fetchAndStore: changed = %v, err = %v, want false with no error", changed, err)
	}
	got, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after unchanged fetch: %v", err)
	}
	if got.LastFetchedOutbounds != storedOutbounds {
		t.Fatalf("unchanged fetch rewrote last_fetched_outbounds:\n got  %q\n want %q", got.LastFetchedOutbounds, storedOutbounds)
	}
	if got.LinkIdentities != storedIdentities {
		t.Fatalf("unchanged fetch rewrote link_identities:\n got  %q\n want %q", got.LinkIdentities, storedIdentities)
	}
	if got.LastUpdated <= stale {
		t.Fatalf("unchanged fetch left last_updated = %d, want it advanced past the stale %d", got.LastUpdated, stale)
	}
	if got.LastError != "" {
		t.Fatalf("unchanged fetch left last_error = %q, want it rewritten with the fetch state", got.LastError)
	}
}

func TestOutboundSubscriptionFetchAndStoreRewritesChangedContent(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "chg-", func(n int) string {
		host := "8.8.8.8"
		if n > 1 {
			host = "8.8.8.9"
		}
		return fmt.Sprintf("vless://00000000-0000-4000-8000-000000000000@%s:443?security=tls&type=tcp#node", host)
	})
	svc := &OutboundSubscriptionService{}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("load subscription: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(sub); err != nil || !changed {
		t.Fatalf("first fetch: changed = %v, err = %v, want true", changed, err)
	}
	rotated, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload for second fetch: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(rotated); err != nil || !changed {
		t.Fatalf("changed fetch: changed = %v, err = %v, want true", changed, err)
	}
	got, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after changed fetch: %v", err)
	}
	if !strings.Contains(got.LastFetchedOutbounds, "8.8.8.9") {
		t.Fatalf("changed fetch did not rewrite last_fetched_outbounds: %q", got.LastFetchedOutbounds)
	}
	if !strings.Contains(got.LinkIdentities, "chg-node") {
		t.Fatalf("changed fetch did not rewrite link_identities: %q", got.LinkIdentities)
	}
}

func TestOutboundSubscriptionFetchAndStoreCorruptStoredContentCountsAsChanged(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "cor-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#node"
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Updates(map[string]any{
		"last_fetched_outbounds": `[{"protocol":"vless","tag":"cor-trunc`,
		"link_identities":        `{"half`,
	}).Error; err != nil {
		t.Fatalf("corrupt stored columns: %v", err)
	}
	svc := &OutboundSubscriptionService{}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("load subscription: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(sub); err != nil || !changed {
		t.Fatalf("fetch with corrupt stored content: changed = %v, err = %v, want true (rewrite)", changed, err)
	}
	got, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	var parsed []any
	if err := json.Unmarshal([]byte(got.LastFetchedOutbounds), &parsed); err != nil || len(parsed) != 1 {
		t.Fatalf("corrupt column not rewritten to a valid array: %q (%v)", got.LastFetchedOutbounds, err)
	}
	var identities map[string]string
	if err := json.Unmarshal([]byte(got.LinkIdentities), &identities); err != nil || len(identities) != 1 {
		t.Fatalf("corrupt identities not rewritten: %q (%v)", got.LinkIdentities, err)
	}
}

// The comparison canonicalizes both sides through a JSON round-trip, so a parsed
// int matches the stored float64, and the never-fetched shapes all mean empty.
func TestStoredOutboundsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stored    string
		freshRaw  string
		fresh     []any
		unchanged bool
	}{
		{name: "nil fresh equals blank stored", stored: "", fresh: nil, unchanged: true},
		{name: "nil fresh equals stored null", stored: "null", fresh: nil, unchanged: true},
		{name: "nil fresh equals stored empty array", stored: "[]", fresh: nil, unchanged: true},
		{name: "empty fresh equals stored empty array", stored: "[]", fresh: []any{}, unchanged: true},
		{name: "empty fresh equals blank stored", stored: "   ", fresh: []any{}, unchanged: true},
		{
			name: "parsed int matches stored float", stored: `[{"protocol":"vless","tag":"a","port":8443}]`,
			fresh: []any{map[string]any{"protocol": "vless", "tag": "a", "port": 8443}}, unchanged: true,
		},
		{
			name: "identical nested payload", stored: `[{"tag":"a","streamSettings":{"network":"tcp","security":"tls"}}]`,
			fresh: []any{map[string]any{"tag": "a", "streamSettings": map[string]any{"network": "tcp", "security": "tls"}}}, unchanged: true,
		},
		{
			name: "different tag counts as changed", stored: `[{"tag":"a"}]`,
			fresh: []any{map[string]any{"tag": "b"}}, unchanged: false,
		},
		{
			name: "reordered entries count as changed", stored: `[{"tag":"a"},{"tag":"b"}]`,
			fresh: []any{map[string]any{"tag": "b"}, map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "extra stored entry counts as changed", stored: `[{"tag":"a"},{"tag":"b"}]`,
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "fresh entry after an empty store counts as changed", stored: "[]",
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "corrupt stored counts as changed", stored: `[{"tag":"a"`,
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "stored object instead of array counts as changed", stored: `{"tag":"a"}`,
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "same-value big int survives the comparison", stored: `[{"n":9007199254740992}]`,
			fresh: []any{map[string]any{"n": 9007199254740992}}, unchanged: true,
		},
		{
			name: "big int precision must not collapse through float64", stored: `[{"n":9007199254740992}]`,
			fresh: []any{map[string]any{"n": 9007199254740993}}, unchanged: false,
		},
		{
			// "1" vs "1.0": different canonical strings count as changed; self-heals on the rewrite.
			name: "differently rendered numbers count as changed", stored: `[{"n":1}]`,
			freshRaw: `[{"n":1.0}]`, unchanged: false,
		},
		{
			name: "re-marshaled same-value numbers stay equal", stored: `[{"n":1}]`,
			fresh: []any{map[string]any{"n": 1.0}}, unchanged: true,
		},
		{
			name: "trailing closing bracket in stored counts as changed", stored: `[{"tag":"a"}]]`,
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "trailing closing brace with whitespace in stored counts as changed", stored: `[{"tag":"a"}] }`,
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "whitespace-tailed stored stays equal", stored: "[{\"tag\":\"a\"}]\n  ",
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: true,
		},
		{
			// Only ASCII whitespace is ignorable: U+00A0 is a corrupt byte, not padding.
			name: "NBSP-prefixed stored counts as changed", stored: "\u00A0[{\"tag\":\"a\"}]",
			fresh: []any{map[string]any{"tag": "a"}}, unchanged: false,
		},
		{
			name: "NBSP-only stored counts as changed", stored: "\u00A0",
			fresh: nil, unchanged: false,
		},
	} {
		freshJSON := []byte(tc.freshRaw)
		if tc.freshRaw == "" {
			var err error
			if freshJSON, err = json.Marshal(tc.fresh); err != nil {
				t.Fatalf("marshal fresh payload: %v", err)
			}
		}
		t.Run(tc.name, func(t *testing.T) {
			if got := storedOutboundsUnchanged(tc.stored, freshJSON); got != tc.unchanged {
				t.Fatalf("storedOutboundsUnchanged(%q) = %v, want %v", tc.stored, got, tc.unchanged)
			}
		})
	}
}

func TestOutboundSubscriptionRefreshAllEnabledCountsChangedContent(t *testing.T) {
	setupSettingTestDB(t)
	db := database.GetDB()
	stable := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@9.9.9.9:443?security=tls&type=tcp#stable"))
	}))
	t.Cleanup(stable.Close)
	fetches := 0
	rotating := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		host := "8.8.8.8"
		if fetches >= 2 {
			host = "8.8.8.9"
		}
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@" + host + ":443?security=tls&type=tcp#rotates"))
	}))
	t.Cleanup(rotating.Close)

	svc := &OutboundSubscriptionService{}
	for _, url := range []string{stable.URL, rotating.URL} {
		if err := db.Create(&model.OutboundSubscription{Url: url, AllowPrivate: true, Enabled: true}).Error; err != nil {
			t.Fatalf("seed subscription for %s: %v", url, err)
		}
	}
	// UpdateInterval falls back to the schema default 600s on a zero insert, so
	// due-ness is forced instead: last_updated = 0 is due on every run.
	resetDue := func() {
		if err := db.Model(&model.OutboundSubscription{}).Where("enabled = ?", true).Update("last_updated", 0).Error; err != nil {
			t.Fatalf("reset due timestamps: %v", err)
		}
	}
	for _, tc := range []struct {
		name                       string
		wantRefreshed, wantChanged int
	}{
		{name: "run 1: both providers changed from a blank row", wantRefreshed: 2, wantChanged: 2},
		{name: "run 2: only the rotating provider changed", wantRefreshed: 2, wantChanged: 1},
		{name: "run 3: nothing changed", wantRefreshed: 2, wantChanged: 0},
	} {
		resetDue()
		gotRefreshed, gotChanged, err := svc.RefreshAllEnabled()
		if err != nil {
			t.Fatalf("%s: RefreshAllEnabled: %v", tc.name, err)
		}
		if gotRefreshed != tc.wantRefreshed || gotChanged != tc.wantChanged {
			t.Fatalf("%s: (refreshed, changed) = (%d, %d), want (%d, %d)", tc.name, gotRefreshed, gotChanged, tc.wantRefreshed, tc.wantChanged)
		}
	}
}

// vmessSubLink renders a vmess share link; extra fields are ignored by the
// outbound parser but still part of the identity's canonicalized URI-core.
func vmessSubLink(t *testing.T, ps, host, sni string, extra map[string]string) string {
	t.Helper()
	j := map[string]any{
		"add": host, "port": 443, "id": "00000000-0000-4000-8000-000000000001",
		"net": "tcp", "tls": "tls", "sni": sni, "ps": ps,
	}
	for k, v := range extra {
		j[k] = v
	}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatalf("marshal vmess payload: %v", err)
	}
	return "vmess://" + base64.StdEncoding.EncodeToString(raw)
}

// An identity can change while the parsed outbound stays identical; the identity map must
// still be rewritten so a later real change keeps the tag (scheduling stays outbound-predicated).
func TestOutboundSubscriptionFetchAndStoreRewritesIdentitiesWhenTheyChangeAlone(t *testing.T) {
	setupSettingTestDB(t)
	linkAlpha := vmessSubLink(t, "alpha", "8.8.8.8", "a.example.com", nil)
	linkAlphaIgnored := vmessSubLink(t, "alpha", "8.8.8.8", "a.example.com", map[string]string{"ignored": "1"})
	linkGamma := vmessSubLink(t, "gamma", "7.7.7.7", "c.example.com", nil)
	if _, ids, err := link.ParseSubscriptionBody([]byte(linkAlpha)); err != nil || len(ids) != 1 {
		t.Fatalf("parse fixture alpha: %v (%v)", ids, err)
	} else if _, idsIgnored, err := link.ParseSubscriptionBody([]byte(linkAlphaIgnored)); err != nil || idsIgnored[0] == ids[0] {
		t.Fatalf("fixture must change the identity but not the outbound: ids %q vs %q (%v)", ids, idsIgnored, err)
	}

	subID := serveOutboundSubscription(t, "idt-", func(n int) string {
		switch n {
		case 1:
			return linkAlpha
		case 2:
			return linkAlphaIgnored
		default:
			return linkGamma + "\n" + linkAlphaIgnored
		}
	})
	svc := &OutboundSubscriptionService{}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("load subscription: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(sub); err != nil || !changed {
		t.Fatalf("first fetch: changed = %v, err = %v, want true", changed, err)
	}
	stored, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after first fetch: %v", err)
	}
	storedOutbounds, storedIdentities := stored.LastFetchedOutbounds, stored.LinkIdentities
	if !strings.Contains(storedOutbounds, "a.example.com") || !strings.Contains(storedIdentities, "idt-alpha") {
		t.Fatalf("first fetch stored outbounds=%q identities=%q, want the alpha link tagged idt-alpha", storedOutbounds, storedIdentities)
	}

	// Second fetch: same outbound, different identity.
	reloaded, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload for identity-only fetch: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(reloaded); err != nil || changed {
		t.Fatalf("identity-only difference: changed = %v, err = %v, want false (scheduling stays outbound-predicated)", changed, err)
	}
	afterIdentity, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after identity-only fetch: %v", err)
	}
	if afterIdentity.LastFetchedOutbounds != storedOutbounds {
		t.Fatalf("identity-only refresh rewrote last_fetched_outbounds:\n got  %q\n want %q", afterIdentity.LastFetchedOutbounds, storedOutbounds)
	}
	if afterIdentity.LinkIdentities == storedIdentities {
		t.Fatalf("identity-only difference kept the old link_identities %q; the fresh identity map must be stored for tag stability", storedIdentities)
	}
	_, freshIdentities, err := link.ParseSubscriptionBody([]byte(linkAlphaIgnored))
	if err != nil || len(freshIdentities) != 1 {
		t.Fatalf("parse fixture identities: %v (%v)", freshIdentities, err)
	}
	var rewritten map[string]string
	if err := json.Unmarshal([]byte(afterIdentity.LinkIdentities), &rewritten); err != nil {
		t.Fatalf("rewritten link_identities is not a map: %q (%v)", afterIdentity.LinkIdentities, err)
	}
	if rewritten[freshIdentities[0]] != "idt-alpha" {
		t.Fatalf("rewritten identity map = %v, want the new identity mapped to the preserved tag idt-alpha", rewritten)
	}

	// Third fetch: a real change, with the identity-changed link moved behind a new link.
	finalCopy, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload for real change: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(finalCopy); err != nil || !changed {
		t.Fatalf("real change: changed = %v, err = %v, want true", changed, err)
	}
	final, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload after real change: %v", err)
	}
	var storedNow []any
	if err := json.Unmarshal([]byte(final.LastFetchedOutbounds), &storedNow); err != nil || len(storedNow) != 2 {
		t.Fatalf("stored outbounds after the real change = %q (%v), want two outbounds", final.LastFetchedOutbounds, err)
	}
	tags := []string{}
	for _, ob := range storedNow {
		m, _ := ob.(map[string]any)
		tag, _ := m["tag"].(string)
		tags = append(tags, tag)
	}
	if !slices.Equal(tags, []string{"idt-gamma", "idt-alpha"}) {
		t.Fatalf("tags after the real change = %v, want the identity-changed link to keep idt-alpha via identity reuse instead of a positional fallback", tags)
	}
}

func TestOutboundSubscriptionUnchangedFetchWritesOnlyBookkeeping(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "ubk-", func(int) string {
		return "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#node"
	})
	svc := &OutboundSubscriptionService{}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("load subscription: %v", err)
	}
	if _, _, err := svc.fetchAndStore(sub); err != nil {
		t.Fatalf("first fetchAndStore: %v", err)
	}

	var updates []string
	db := database.GetDB()
	const capture = "test:capture_unchanged_fetch_update"
	if err := db.Callback().Update().After("gorm:update").Register(capture, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "outbound_subscriptions" {
			return
		}
		updates = append(updates, tx.Statement.SQL.String())
	}); err != nil {
		t.Fatalf("register update capture: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Update().Remove(capture); err != nil {
			t.Errorf("remove update capture: %v", err)
		}
	})

	reloaded, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, changed, err := svc.fetchAndStore(reloaded); err != nil || changed {
		t.Fatalf("unchanged fetchAndStore: changed = %v, err = %v, want false with no error", changed, err)
	}
	if len(updates) != 1 {
		t.Fatalf("unchanged fetch issued %d outbound subscription update(s) (%q), want exactly 1", len(updates), updates)
	}
	setOffset := strings.Index(updates[0], "SET ")
	whereOffset := strings.Index(updates[0], " WHERE ")
	if setOffset < 0 || whereOffset < 0 || whereOffset < setOffset {
		t.Fatalf("captured update SQL %q is not parseable as UPDATE ... SET ... WHERE", updates[0])
	}
	columns := []string{}
	for _, part := range strings.Split(updates[0][setOffset+4:whereOffset], ",") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			t.Fatalf("captured update SQL %q has an unparseable SET entry %q", updates[0], part)
		}
		columns = append(columns, strings.Trim(strings.TrimSpace(kv[0]), "`\""))
	}
	for _, written := range []string{"url", "last_updated", "last_error"} {
		if !slices.Contains(columns, written) {
			t.Fatalf("unchanged fetch wrote columns %v, want refresh bookkeeping to include %s", columns, written)
		}
	}
	for _, forbidden := range []string{"last_fetched_outbounds", "link_identities"} {
		if slices.Contains(columns, forbidden) {
			t.Fatalf("unchanged fetch rewrote %s (columns = %v), want only refresh bookkeeping", forbidden, columns)
		}
	}
}

// Issue #7437: link_identities only guide tag stability and never reach the Xray
// config, so a format rewrite (an unread tracking param) is not a content change.
func TestRefreshAllEnabledTreatsIdentityOnlyChangesAsUnchanged(t *testing.T) {
	setupSettingTestDB(t)
	const core = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	subID := serveOutboundSubscription(t, "p-", func(n int) string {
		if n == 1 {
			return core
		}
		// The rewritten document carries the tracking parameter inside the query.
		return strings.Replace(core, "#Node", "&tracker=#Node", 1)
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("initial RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}
	first, err := svc.Get(subID)
	if err != nil || first.LastFetchedOutbounds == "" {
		t.Fatalf("row after the first refresh: %+v (%v)", first, err)
	}

	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 0 {
		t.Fatalf("identity-only RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/0", refreshed, changed, err)
	}
	second, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if second.LastFetchedOutbounds != first.LastFetchedOutbounds {
		t.Fatalf("identity-only fetch changed stored outbounds:\n%s\n%s", first.LastFetchedOutbounds, second.LastFetchedOutbounds)
	}
	idents := map[string]string{}
	if err := json.Unmarshal([]byte(second.LinkIdentities), &idents); err != nil {
		t.Fatalf("stored identities %q: %v", second.LinkIdentities, err)
	}
	want := "vless:vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&tracker=&type=tcp"
	if len(idents) != 1 || idents[want] != "p-node" {
		t.Fatalf("stored identities = %v, want only the tracker-carrying identity mapped to p-node", idents)
	}
}

// A manual refresh finishing while the auto tick still downloads must win: the
// racing tick otherwise stores identities from its fetch under the manual outbounds.
func TestRefreshAllEnabledDoesNotDesyncConcurrentManualRefresh(t *testing.T) {
	setupSettingTestDB(t)
	xuilogger.InitLogger(logging.WARNING)
	const node = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	// Unread tracking param: identical outbound bytes, a different identity —
	// the smallest change the selective write would persist alone.
	const retagged = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp&tracker=#Node"
	// What the synchronous manual refresh serves while the tick is held.
	const moved = "vless://00000000-0000-4000-8000-000000000000@9.9.9.9:443?security=tls&type=tcp#Node"

	requests := 0
	tickBlocked := make(chan struct{})
	release := make(chan struct{})
	tickDone := make(chan struct{})
	// LIFO-safe cleanup: the failure path releases the held handler and joins the
	// tick goroutine before Server.Close runs, so an assert fails instead of freezing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(node))
		case 2:
			close(tickBlocked)
			<-release
			_, _ = w.Write([]byte(retagged))
		default:
			_, _ = w.Write([]byte(moved))
		}
	}))
	t.Cleanup(server.Close)
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }

	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-", Enabled: true}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("initial RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}

	var tickedRefreshed, tickedChanged int
	var tickErr error
	go func() {
		defer close(tickDone)
		tickedRefreshed, tickedChanged, tickErr = svc.RefreshAllEnabled()
	}()
	// Registered the moment the tick starts: from here on, every failure path
	// releases the held handler and joins the tick before Server.Close runs.
	t.Cleanup(func() {
		closeRelease()
		<-tickDone
	})
	select {
	case <-tickBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the racing tick's download never started; the race cannot be reproduced")
	}

	if _, err := svc.Refresh(sub.Id); err != nil {
		t.Fatalf("manual Refresh during the tick's download: %v", err)
	}
	closeRelease()
	<-tickDone
	if tickErr != nil {
		t.Fatalf("racing RefreshAllEnabled returned an unexpected error: %v", tickErr)
	}

	after, err := svc.Get(sub.Id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !strings.Contains(after.LastFetchedOutbounds, "9.9.9.9") || strings.Contains(after.LastFetchedOutbounds, "tracker=,") {
		t.Fatalf("row outbounds = %s, want the manual refresh's moved content kept whole", after.LastFetchedOutbounds)
	}
	idents := map[string]string{}
	if err := json.Unmarshal([]byte(after.LinkIdentities), &idents); err != nil {
		t.Fatalf("row identities %q: %v", after.LinkIdentities, err)
	}
	manualIdentity := "vless:vless://00000000-0000-4000-8000-000000000000@9.9.9.9:443?security=tls&type=tcp"
	if len(idents) != 1 || idents[manualIdentity] != "p-node" {
		t.Fatalf("the row mixes two fetches: outbounds=%s identities=%v; want the manual refresh's %q -> p-node", after.LastFetchedOutbounds, idents, manualIdentity)
	}
	if tickedRefreshed != 0 || tickedChanged != 0 {
		t.Fatalf("racing tick counted %d refreshed/%d changed; its stale result must count as a failed refresh", tickedRefreshed, tickedChanged)
	}
	for _, line := range xuilogger.GetLogs(200, "warning") {
		if strings.Contains(line, "refresh failed") && strings.Contains(line, "reconfigured, or refreshed concurrently") {
			return
		}
	}
	t.Fatalf("racing tick reported nothing (refreshed=%d changed=%d); the changed-row guard must log its failure", tickedRefreshed, tickedChanged)
}

// The winning manual refresh can also fail mid-download; a failed assert before
// close(release) must not freeze the whole suite behind the held handler.
func TestRefreshAllEnabledConcurrentManualRefreshReleaseOnFailure(t *testing.T) {
	setupSettingTestDB(t)
	xuilogger.InitLogger(logging.WARNING)
	const node = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	// The held tick still downloads this (identity-only retag); the manual
	// request that follows is answered 500, so Refresh fails mid-race.
	const retagged = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp&tracker=#Node"

	requests := 0
	tickBlocked := make(chan struct{})
	release := make(chan struct{})
	tickDone := make(chan struct{})
	// LIFO-safe cleanup: the failure path releases the held handler and joins the
	// tick goroutine before Server.Close runs, so an assert fails instead of freezing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			_, _ = w.Write([]byte(node))
		case 2:
			close(tickBlocked)
			<-release
			_, _ = w.Write([]byte(retagged))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }

	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-", Enabled: true}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("initial RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}

	var tickedRefreshed, tickedChanged int
	var tickErr error
	go func() {
		defer close(tickDone)
		tickedRefreshed, tickedChanged, tickErr = svc.RefreshAllEnabled()
	}()
	// Registered the moment the tick starts: from here on, every failure path
	// releases the held handler and joins the tick before Server.Close runs.
	t.Cleanup(func() {
		closeRelease()
		<-tickDone
	})
	select {
	case <-tickBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the racing tick's download never started; the race cannot be reproduced")
	}

	// The failing manual refresh is the scenario, not an error to abort on: its
	// only write is recordError, and the tick must still be released afterwards.
	if _, manualErr := svc.Refresh(sub.Id); manualErr == nil || manualErr.Error() != "http 500" {
		t.Fatalf("manual refresh error = %v, want the fixture's http 500 failure", manualErr)
	}
	afterManual, err := svc.Get(sub.Id)
	if err != nil {
		t.Fatalf("reload after failed manual refresh: %v", err)
	}
	if !strings.Contains(afterManual.LastError, "http 500") {
		t.Fatalf("failed manual refresh left last_error = %q, want recordError's http 500", afterManual.LastError)
	}

	closeRelease()
	<-tickDone
	if tickErr != nil {
		t.Fatalf("racing RefreshAllEnabled returned an unexpected error: %v", tickErr)
	}
	// The failed manual refresh rewrote nothing the tick's guard checks, so today's
	// release path lets the tick finish with its identity-only write.
	if tickedRefreshed != 1 || tickedChanged != 0 {
		t.Fatalf("racing tick counted %d refreshed/%d changed; want (1, 0) with the failed manual refresh", tickedRefreshed, tickedChanged)
	}
	after, err := svc.Get(sub.Id)
	if err != nil {
		t.Fatalf("reload after the tick: %v", err)
	}
	if strings.Contains(after.LastFetchedOutbounds, "9.9.9.9") {
		t.Fatalf("row outbounds = %s, want the tick's content, not a manual rewrite it never made", after.LastFetchedOutbounds)
	}
	idents := map[string]string{}
	if err := json.Unmarshal([]byte(after.LinkIdentities), &idents); err != nil {
		t.Fatalf("row identities %q: %v", after.LinkIdentities, err)
	}
	_, tickIdentities, err := link.ParseSubscriptionBody([]byte(retagged))
	if err != nil || len(tickIdentities) != 1 {
		t.Fatalf("parse fixture identities: %v (%v)", tickIdentities, err)
	}
	if idents[tickIdentities[0]] != "p-node" {
		t.Fatalf("row identities = %v, want the tick's fresh identity mapped to the stable tag p-node", idents)
	}
}

// An admin reconfigure mid-fetch must void the in-flight fetch; otherwise it
// commits tags generated under the old prefix/UA/flags over the edited row.
func TestRefreshAllEnabledStaleFetchCannotCommitAcrossReconfiguration(t *testing.T) {
	setupSettingTestDB(t)
	xuilogger.InitLogger(logging.WARNING)
	const node = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"

	requests := 0
	started := make(chan struct{})
	release := make(chan struct{})
	tickDone := make(chan struct{})
	// LIFO-safe cleanup: the failure path releases the held handler and joins the
	// tick goroutine before Server.Close runs, so an assert fails instead of freezing.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			close(started)
			<-release
		}
		_, _ = w.Write([]byte(node))
	}))
	t.Cleanup(server.Close)
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }

	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-", Enabled: true}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	var tickedRefreshed, tickedChanged int
	go func() {
		defer close(tickDone)
		tickedRefreshed, tickedChanged, _ = svc.RefreshAllEnabled()
	}()
	// Registered the moment the tick starts: from here on, every failure path
	// releases the held handler and joins the tick before Server.Close runs.
	t.Cleanup(func() {
		closeRelease()
		<-tickDone
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the tick's download never started; the race cannot be reproduced")
	}

	// A real admin edit during the download: on a blank pair rewriteStoredPrefix
	// returns early, so only the fetch inputs change on the row.
	if err := svc.Update(sub.Id, "new-remark", server.URL, "changed-", "new-agent", true, 600, true, false, false); err != nil {
		t.Fatalf("admin reconfigure during the fetch: %v", err)
	}
	closeRelease()
	<-tickDone

	// The per-sub failure is warned and dropped: today's observable for a voided
	// fetch is the (0, 0) count plus the combined error stored on last_error.
	if tickedRefreshed != 0 || tickedChanged != 0 {
		t.Fatalf("racing tick counted %d refreshed/%d changed; a voided fetch must not count", tickedRefreshed, tickedChanged)
	}
	after, err := svc.Get(sub.Id)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if after.LastFetchedOutbounds != "" || after.LinkIdentities != "" {
		t.Fatalf("the stale fetch committed content pair %q / %q; want them left blank", after.LastFetchedOutbounds, after.LinkIdentities)
	}
	if after.TagPrefix != "changed-" {
		t.Fatalf("tag_prefix = %q, want the admin's changed- kept", after.TagPrefix)
	}
	voidedLogged := false
	for _, line := range xuilogger.GetLogs(200, "warning") {
		if strings.Contains(line, "refresh failed") && strings.Contains(line, "reconfigured, or refreshed concurrently") {
			voidedLogged = true
			break
		}
	}
	if !voidedLogged {
		t.Fatalf("the voided fetch reported nothing (%d/%d); the combined error must be logged", tickedRefreshed, tickedChanged)
	}

	// The next round answers immediately and converges under the new prefix.
	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("converging RefreshAllEnabled = (%d, %d, %v); want (1, 1, nil)", refreshed, changed, err)
	}
	after, err = svc.Get(sub.Id)
	if err != nil {
		t.Fatalf("reload after convergence: %v", err)
	}
	if !strings.Contains(after.LastFetchedOutbounds, "changed-node") {
		t.Fatalf("row outbounds = %s, want tags committed under the new changed- prefix", after.LastFetchedOutbounds)
	}
}

// A maintenance page or an empty body answered with 200 names no server, so it must not remove
// the working ones, nor forget which tag belongs to which server.
func TestOutboundSubscriptionRefreshKeepsServersWhenTheReplyHoldsNoLink(t *testing.T) {
	const link = "vless://00000000-0000-4000-8000-000000000000@1.1.1.1:443?security=tls&type=tcp#"
	for name, reply := range map[string]string{
		"empty body":       "",
		"maintenance page": "<html><body>maintenance</body></html>",
		"clash document":   "proxies:\n  - name: a\n    type: vless\n",
	} {
		t.Run(name, func(t *testing.T) {
			setupSettingTestDB(t)
			subID := serveOutboundSubscription(t, "p-", func(n int) string {
				switch n {
				case 1:
					return link + "Old"
				case 2:
					return reply
				default:
					return link + "Renamed"
				}
			})
			refreshOutboundTags(t, subID)
			svc := &OutboundSubscriptionService{}
			before, err := svc.Get(subID)
			if err != nil {
				t.Fatalf("load subscription: %v", err)
			}

			if _, err := svc.Refresh(subID); !errors.Is(err, errOutboundSubscriptionHoldsNoLink) {
				t.Fatalf("Refresh = %v, want %v", err, errOutboundSubscriptionHoldsNoLink)
			}
			after, err := svc.Get(subID)
			if err != nil {
				t.Fatalf("load subscription: %v", err)
			}
			if after.LastFetchedOutbounds != before.LastFetchedOutbounds || after.LinkIdentities != before.LinkIdentities {
				t.Fatalf("stored %q / %q, want the last good fetch kept", after.LastFetchedOutbounds, after.LinkIdentities)
			}
			if after.LastError != errOutboundSubscriptionHoldsNoLink.Error() {
				t.Fatalf("lastError = %q, want %q", after.LastError, errOutboundSubscriptionHoldsNoLink)
			}
			if tags, _ := refreshOutboundTags(t, subID); !slices.Equal(tags, []string{"p-old"}) {
				t.Fatalf("tags after recovery = %v, want [p-old]", tags)
			}
		})
	}
}

// A reply that names no server is an answer: the provider is asked again when the interval has passed.
// A download that failed is tried again on the next run.
func TestRefreshAllEnabledWaitsForTheIntervalAfterAReplyWithoutLinks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		wantFetches int32
	}{
		{"empty reply", http.StatusOK, 1},
		{"failed download", http.StatusServiceUnavailable, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			var fetches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fetches.Add(1)
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(server.Close)
			svc := &OutboundSubscriptionService{}
			if _, err := svc.Create("sub", server.URL, "p-", "", true, 86400, true, false, false); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, _, err := svc.RefreshAllEnabled(); err != nil {
					t.Fatal(err)
				}
			}
			if got := fetches.Load(); got != tc.wantFetches {
				t.Fatalf("two runs within the interval fetched %d times, want %d", got, tc.wantFetches)
			}
		})
	}
}

func TestOutboundSubscriptionReplyWithoutLinksDoesNotDelayAnEditedSource(t *testing.T) {
	setupSettingTestDB(t)
	svc := &OutboundSubscriptionService{}
	var subID int
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if err := svc.Update(subID, "sub", "http://"+r.Host+"/new", "p-", "", true, 86400, true, false, false); err != nil {
			t.Errorf("edit during the fetch: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	sub, err := svc.Create("sub", server.URL+"/old", "p-", "", true, 86400, true, false, false)
	if err != nil {
		t.Fatal(err)
	}
	subID = sub.Id
	if _, err := svc.Refresh(subID); err == nil {
		t.Fatal("a fetch of the old source passed for one of the new")
	}
	after, err := svc.Get(subID)
	if err != nil {
		t.Fatal(err)
	}
	if after.LastUpdated != 0 || after.LastError != "" {
		t.Fatalf("lastUpdated = %d, lastError = %q: the old source's reply was put on the new one", after.LastUpdated, after.LastError)
	}
}

func TestOutboundSubscriptionEditOfTheSourceIsFetchedOnTheNextRun(t *testing.T) {
	cases := []struct {
		name          string
		sameURL       bool
		userAgent     string
		wantRefreshed int
	}{
		{name: "another URL", wantRefreshed: 1},
		{name: "another User-Agent", sameURL: true, userAgent: "clash", wantRefreshed: 1},
		{name: "same source", sameURL: true, wantRefreshed: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSettingTestDB(t)
			serve := func(address string) *httptest.Server {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@" + address + ":443?security=tls&type=tcp#node"))
				}))
				t.Cleanup(server.Close)
				return server
			}
			first, second := serve("1.1.1.1"), serve("8.8.8.8")
			svc := &OutboundSubscriptionService{}
			sub, err := svc.Create("r", first.URL, "p-", "", true, 86400, true, false, false)
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			refreshOutboundTags(t, sub.Id)

			target := second.URL
			if tc.sameURL {
				target = first.URL
			}
			if err := svc.Update(sub.Id, "renamed", target, "p-", tc.userAgent, true, 86400, true, false, false); err != nil {
				t.Fatalf("Update: %v", err)
			}
			if refreshed, _, err := svc.RefreshAllEnabled(); err != nil || refreshed != tc.wantRefreshed {
				t.Fatalf("RefreshAllEnabled refreshed %d (%v), want %d", refreshed, err, tc.wantRefreshed)
			}
		})
	}
}

func TestOutboundSubscriptionFetchesWithTheCredentialsInItsURL(t *testing.T) {
	setupSettingTestDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "me" || password != "p@ss" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000000@1.1.1.1:443?security=tls&type=tcp#Node"))
	}))
	defer server.Close()
	svc := &OutboundSubscriptionService{}
	address := strings.Replace(server.URL, "http://", "http://me:p%40ss@", 1)
	sub, err := svc.Create("", address, "p-", "", true, 600, true, false, false)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if tags, _ := refreshOutboundTags(t, sub.Id); !slices.Equal(tags, []string{"p-node"}) {
		t.Fatalf("tags = %v, want [p-node]", tags)
	}
}

func TestOutboundSubscriptionCreateAfterDeletesGoesLast(t *testing.T) {
	setupSettingTestDB(t)
	svc := &OutboundSubscriptionService{}
	create := func(remark string) int {
		sub, err := svc.Create(remark, "https://1.1.1.1/"+remark, "", "", true, 600, false, true, false)
		if err != nil {
			t.Fatalf("Create %s: %v", remark, err)
		}
		return sub.Id
	}
	first, second := create("a"), create("b")
	create("c")
	for _, id := range []int{first, second} {
		if err := svc.Delete(id); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	}
	create("d")
	list, err := svc.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	order := make([]string, 0, len(list))
	for _, sub := range list {
		order = append(order, sub.Remark)
	}
	if !slices.Equal(order, []string{"c", "d"}) {
		t.Fatalf("order = %v, want [c d]", order)
	}
}
