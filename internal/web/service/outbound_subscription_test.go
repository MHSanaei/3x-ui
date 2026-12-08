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
		address, _ := m["settings"].(map[string]any)["address"].(string)
		tags = append(tags, tag)
		byAddress[address] = tag
	}
	return tags, byAddress
}

func TestOutboundSubscriptionRefreshKeepsTagsWhenRealityParamsRotate(t *testing.T) {
	setupSettingTestDB(t)
	pbk := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	type server struct{ remark, address string }
	var servers []server
	// A 3x-ui upstream picks sid and sni at random per request, and older releases spx too (#6556).
	subID := serveOutboundSubscription(t, "sub", func(n int) string {
		lines := make([]string, 0, len(servers))
		for _, s := range servers {
			lines = append(lines, fmt.Sprintf(
				"vless://00000000-0000-4000-8000-000000000000@%s:443?type=tcp&security=reality&pbk=%s&fp=chrome&sni=sni%d.example.com&sid=%02x&spx=%%2F%d#%s",
				s.address, pbk, n, n, n, s.remark))
		}
		return strings.Join(lines, "\n")
	})

	steps := []struct {
		name    string
		servers []server
		want    map[string]string
	}{
		{
			"initial fetch",
			[]server{{"France", "1.1.1.1"}, {"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"1.1.1.1": "sub-france", "8.8.8.8": "sub-germany", "9.9.9.9": "sub-sweden"},
		},
		{
			"France removed",
			[]server{{"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"8.8.8.8": "sub-germany", "9.9.9.9": "sub-sweden"},
		},
		{
			"new France added first",
			[]server{{"France", "1.0.0.1"}, {"Germany", "8.8.8.8"}, {"Sweden", "9.9.9.9"}},
			map[string]string{"1.0.0.1": "sub-france", "8.8.8.8": "sub-germany", "9.9.9.9": "sub-sweden"},
		},
	}
	for _, step := range steps {
		servers = step.servers
		if _, got := refreshOutboundTags(t, subID); !maps.Equal(got, step.want) {
			t.Fatalf("%s: tags by address = %v, want %v", step.name, got, step.want)
		}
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
	sub := &model.OutboundSubscription{Url: closed.URL + "/sub/" + token + "?key=" + token, AllowPrivate: true, TagPrefix: "p-"}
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
	activeTags, err := svc.AllActiveOutboundTags()
	if err != nil || !slices.Equal(activeTags, []string{"eu-frankfurt"}) {
		t.Fatalf("AllActiveOutboundTags after Update = %v (%v), want [eu-frankfurt]", activeTags, err)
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

	// Panel surfaces (AllActiveOutboundTags) must list both distinct tags.
	panelTags, err := svc.AllActiveOutboundTags()
	if err != nil || !slices.Equal(panelTags, []string{"gh-canada-1", "gh-canada-1-1"}) {
		t.Fatalf("AllActiveOutboundTags = %v (%v), want [gh-canada-1 gh-canada-1-1]", panelTags, err)
	}

	// Reordering subscription priorities or disabling sub1 must not swap sub2's persisted tag.
	if err := svc.Move(sub2, true); err != nil {
		t.Fatalf("Move: %v", err)
	}
	panelTagsAfterMove, err := svc.AllActiveOutboundTags()
	if err != nil || !slices.Equal(panelTagsAfterMove, []string{"gh-canada-1-1", "gh-canada-1"}) {
		t.Fatalf("AllActiveOutboundTags after Move = %v (%v), want [gh-canada-1-1 gh-canada-1]", panelTagsAfterMove, err)
	}
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub1).Update("enabled", false).Error; err != nil {
		t.Fatalf("disable sub1: %v", err)
	}
	panelTagsAfterDisable, err := svc.AllActiveOutboundTags()
	if err != nil || !slices.Equal(panelTagsAfterDisable, []string{"gh-canada-1-1"}) {
		t.Fatalf("AllActiveOutboundTags after disabling sub1 = %v (%v), want [gh-canada-1-1]", panelTagsAfterDisable, err)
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

// Issue #7437: a provider serving identical content must not re-arm Xray
// reconciliation, and unchanged config data must not be rewritten.
func TestRefreshAllEnabledSkipsUnchangedContent(t *testing.T) {
	setupSettingTestDB(t)
	const link = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	subID := serveOutboundSubscription(t, "p-", func(int) string { return link })
	// A zero interval is stored as the 600 column default on Create; set it
	// explicitly so every tick is due (due = lastUpdated + interval <= now).
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	refreshed, changed, err := svc.RefreshAllEnabled()
	if err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("first RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}
	first, err := svc.Get(subID)
	if err != nil || first.LastUpdated == 0 || first.LastFetchedOutbounds == "" {
		t.Fatalf("row after the first refresh: %+v (%v)", first, err)
	}
	// Unwind the timestamp so the next tick is due even within its very second,
	// and an unchanged fetch has to stamp it again to pass the check below.
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("last_updated", 1).Error; err != nil {
		t.Fatalf("rewind last_updated: %v", err)
	}

	refreshed, changed, err = svc.RefreshAllEnabled()
	if err != nil || refreshed != 1 || changed != 0 {
		t.Fatalf("unchanged RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/0", refreshed, changed, err)
	}
	second, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if second.LastFetchedOutbounds != first.LastFetchedOutbounds || second.LinkIdentities != first.LinkIdentities {
		t.Fatalf("unchanged fetch rewrote stored data: outbounds %q -> %q, identities %q -> %q",
			first.LastFetchedOutbounds, second.LastFetchedOutbounds, first.LinkIdentities, second.LinkIdentities)
	}
	if second.LastUpdated <= 1 {
		t.Fatalf("last_updated = %d after the unchanged refresh; want it advanced past the rewound 1", second.LastUpdated)
	}
}

// Issue #7437: real content changes must keep flowing through the existing
// path — the changed count rises and the stable tag survives the move.
func TestRefreshAllEnabledReportsChangedContentAndKeepsStableTags(t *testing.T) {
	setupSettingTestDB(t)
	subID := serveOutboundSubscription(t, "p-", func(n int) string {
		address := "8.8.8.8"
		if n == 2 {
			address = "9.9.9.9"
		}
		return "vless://00000000-0000-4000-8000-000000000000@" + address + ":443?security=tls&type=tcp#Node"
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}
	svc := &OutboundSubscriptionService{}

	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("initial RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}
	if refreshed, changed, err := svc.RefreshAllEnabled(); err != nil || refreshed != 1 || changed != 1 {
		t.Fatalf("changed-content RefreshAllEnabled = %d refreshed/%d changed, %v; want 1/1", refreshed, changed, err)
	}
	sub, err := svc.Get(subID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !strings.Contains(sub.LastFetchedOutbounds, "9.9.9.9") || strings.Contains(sub.LastFetchedOutbounds, "8.8.8.8") {
		t.Fatalf("stored outbounds = %s, want the moved address and not the old one", sub.LastFetchedOutbounds)
	}
	if !strings.Contains(sub.LastFetchedOutbounds, `"tag":"p-node"`) {
		t.Fatalf("stored outbounds = %s, want tag p-node preserved across the address change", sub.LastFetchedOutbounds)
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
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		tickedRefreshed, tickedChanged, tickErr = svc.RefreshAllEnabled()
	}()
	select {
	case <-tickBlocked:
	case <-time.After(5 * time.Second):
		t.Fatal("the racing tick's download never started; the race cannot be reproduced")
	}

	if _, err := svc.Refresh(sub.Id); err != nil {
		t.Fatalf("manual Refresh during the tick's download: %v", err)
	}
	close(release)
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
		if strings.Contains(line, "refresh failed") && strings.Contains(line, "refreshed concurrently during the fetch") {
			return
		}
	}
	t.Fatalf("racing tick reported nothing (refreshed=%d changed=%d); the changed-row guard must log its failure", tickedRefreshed, tickedChanged)
}

// sqlSetColumns names the columns a rendered GORM UPDATE assigns. Every value is
// a ? placeholder, so splitting the SET segment on ',' is safe.
func sqlSetColumns(sql string) []string {
	upper := strings.ToUpper(sql)
	setStart := strings.Index(upper, " SET ")
	if setStart < 0 {
		return nil
	}
	start := setStart + len(" SET ")
	end := len(sql)
	if whereAt := strings.Index(upper[start:], " WHERE "); whereAt >= 0 {
		end = start + whereAt
	}
	var columns []string
	for _, assignment := range strings.Split(sql[start:end], ",") {
		name, _, _ := strings.Cut(strings.TrimSpace(assignment), "=")
		if name = strings.Trim(strings.TrimSpace(name), "\"`"); name != "" {
			columns = append(columns, name)
		}
	}
	return columns
}

// Proof of the #7437 selective write: an unchanged fetch must not merely leave
// equal values — the executed UPDATE must not list the stored blob columns at all.
func TestRefreshAllEnabledDoesNotRewriteStoredColumnsOnUnchangedFetch(t *testing.T) {
	setupSettingTestDB(t)
	const node = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	const moved = "vless://00000000-0000-4000-8000-000000000000@9.9.9.9:443?security=tls&type=tcp#Node"
	subID := serveOutboundSubscription(t, "p-", func(n int) string {
		if n == 3 {
			return moved
		}
		return node
	})
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", subID).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}

	// After("gorm:update") runs after the UPDATE statement is built and executed,
	// so Statement.SQL holds the statement that really hit the database.
	var captured [][]string
	db := database.GetDB()
	const callback = "test:capture_outbound_subscription_updates"
	if err := db.Callback().Update().After("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement == nil || tx.Statement.Table != "outbound_subscriptions" {
			return
		}
		if sql := tx.Statement.SQL.String(); sql == "" {
			t.Errorf("captured a statement with empty rendered SQL; the instrument cannot prove anything")
			return
		} else if cols := sqlSetColumns(sql); len(cols) > 0 {
			captured = append(captured, cols)
		}
	}); err != nil {
		t.Fatalf("register update callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Update().Remove(callback); err != nil {
			t.Errorf("remove update callback: %v", err)
		}
	})

	svc := &OutboundSubscriptionService{}
	tickColumns := func(tick string) []string {
		t.Helper()
		before := len(captured)
		if _, _, err := svc.RefreshAllEnabled(); err != nil {
			t.Fatalf("%s RefreshAllEnabled: %v", tick, err)
		}
		if got := len(captured) - before; got != 1 {
			t.Fatalf("%s tick executed %d UPDATEs on outbound_subscriptions, want exactly one", tick, got)
		}
		return captured[len(captured)-1]
	}
	containsAll := func(cols []string, names ...string) bool {
		t.Helper()
		for _, name := range names {
			if !slices.Contains(cols, name) {
				return false
			}
		}
		return true
	}

	initialCols := tickColumns("initial")
	if !containsAll(initialCols, "last_fetched_outbounds", "link_identities") {
		t.Fatalf("initial fetch's UPDATE did not store the fresh content: SET %v", initialCols)
	}

	unchangedCols := tickColumns("unchanged")
	if slices.Contains(unchangedCols, "last_fetched_outbounds") || slices.Contains(unchangedCols, "link_identities") {
		t.Fatalf("unchanged fetch rewrote stored columns in its UPDATE: SET %v", unchangedCols)
	}
	if !containsAll(unchangedCols, "last_updated", "url") {
		t.Fatalf("unchanged tick's UPDATE is missing the always-updated columns: SET %v", unchangedCols)
	}

	changedCols := tickColumns("changed")
	if !containsAll(changedCols, "last_fetched_outbounds", "link_identities") {
		t.Fatalf("changed fetch's UPDATE did not rewrite the stored content: SET %v", changedCols)
	}
}
