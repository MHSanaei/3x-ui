package job

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

// A subscribed amneziawg outbound is bridged to the egress listener by tag, so it needs its
// device; one config generation drops (a private endpoint) must not get a device dialing it.
func TestDesiredOutboundInstancesForSubscribedAmneziaWG(t *testing.T) {
	cases := []struct {
		name, endpoint string
		want           []string
	}{
		{"public endpoint gets a device", "8.8.8.8:51820", []string{"p-awg"}},
		{"private endpoint without allowPrivate gets none", "10.0.0.7:51820", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			priv, pub, err := wgutil.GenerateWireguardKeypair()
			if err != nil {
				t.Fatal(err)
			}
			stored, _ := json.Marshal([]any{map[string]any{
				"tag": "p-awg", "protocol": "amneziawg",
				"settings": map[string]any{
					"secretKey": priv, "address": []string{"10.8.1.2/32"},
					"jc": 4, "jmin": 10, "jmax": 50, "s1": 30, "s2": 40, "h1": "1", "h2": "2", "h3": "3", "h4": "4",
					"peers": []any{map[string]any{"publicKey": pub, "allowedIPs": []string{"0.0.0.0/0"}, "endpoint": c.endpoint}},
				},
			}})
			sub := &model.OutboundSubscription{Url: "https://provider.example/sub", TagPrefix: "p-", Enabled: true, LastFetchedOutbounds: string(stored)}
			if err := database.GetDB().Create(sub).Error; err != nil {
				t.Fatalf("seed subscription: %v", err)
			}
			got, err := NewAmneziaWGJob().desiredOutboundInstances()
			if err != nil {
				t.Fatalf("desiredOutboundInstances: %v", err)
			}
			var tags []string
			for _, d := range got {
				tags = append(tags, d.Instance.Tag)
			}
			if len(tags) != len(c.want) || (len(tags) == 1 && tags[0] != c.want[0]) {
				t.Fatalf("desired outbound tags = %v, want %v", tags, c.want)
			}
		})
	}
}

// Config generation drops a disabled outbound, so a device for it would keep a tunnel up that nothing dials.
func TestDesiredOutboundInstancesSkipsDisabledTemplateOutbound(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	priv, pub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	outbound := func(tag string, enabled bool) map[string]any {
		return map[string]any{
			"tag": tag, "protocol": "amneziawg", "enabled": enabled,
			"settings": map[string]any{
				"secretKey": priv, "address": []string{"10.8.1.2/32"},
				"jc": 4, "jmin": 10, "jmax": 50, "s1": 30, "s2": 40, "h1": "1", "h2": "2", "h3": "3", "h4": "4",
				"peers": []any{map[string]any{"publicKey": pub, "allowedIPs": []string{"0.0.0.0/0"}, "endpoint": "8.8.8.8:51820"}},
			},
		}
	}
	template, _ := json.Marshal(map[string]any{"outbounds": []any{outbound("on", true), outbound("off", false)}})
	db := database.GetDB()
	if err := db.Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
		t.Fatalf("reset template: %v", err)
	}
	if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: string(template)}).Error; err != nil {
		t.Fatalf("seed template: %v", err)
	}
	service.InvalidateSettingsCache()
	t.Cleanup(service.InvalidateSettingsCache)
	got, err := NewAmneziaWGJob().desiredOutboundInstances()
	if err != nil {
		t.Fatalf("desiredOutboundInstances: %v", err)
	}
	if len(got) != 1 || got[0].Instance.Tag != "on" {
		t.Fatalf("desired outbound instances = %+v, want only \"on\"", got)
	}
}

// The device list must follow the outbounds the core config bridges, under the tags it bridges them by.
func TestDesiredOutboundInstancesFollowTheGeneratedConfig(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	priv, pub, err := wgutil.GenerateWireguardKeypair()
	if err != nil {
		t.Fatal(err)
	}
	outbound := func(tag, through string) map[string]any {
		out := map[string]any{
			"tag": tag, "protocol": "amneziawg",
			"settings": map[string]any{
				"secretKey": priv, "address": []string{"10.8.1.2/32"},
				"jc": 4, "jmin": 10, "jmax": 50, "s1": 30, "s2": 40, "h1": "1", "h2": "2", "h3": "3", "h4": "4",
				"peers": []any{map[string]any{"publicKey": pub, "allowedIPs": []string{"0.0.0.0/0"}, "endpoint": "8.8.8.8:51820"}},
			},
		}
		if through != "" {
			out["streamSettings"] = map[string]any{"sockopt": map[string]any{"dialerProxy": through}}
		}
		return out
	}
	stored, _ := json.Marshal([]any{outbound("own", ""), outbound("p-chained", "hop")})
	sub := &model.OutboundSubscription{Url: "https://provider.example/sub", TagPrefix: "p-", Enabled: true, LastFetchedOutbounds: string(stored)}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	t.Cleanup(service.InvalidateSettingsCache)
	for _, step := range []struct {
		name string
		hop  bool
		want []string
	}{
		{"hop enabled", true, []string{"own", "chained", "own-1", "p-chained"}},
		{"hop disabled", false, []string{"own", "own-1"}},
		{"hop enabled again", true, []string{"own", "chained", "own-1", "p-chained"}},
	} {
		template, _ := json.Marshal(map[string]any{"outbounds": []any{
			outbound("own", ""),
			outbound("chained", "hop"),
			map[string]any{"tag": "hop", "protocol": "freedom", "enabled": step.hop},
		}})
		db := database.GetDB()
		if err := db.Where("key = ?", "xrayTemplateConfig").Delete(&model.Setting{}).Error; err != nil {
			t.Fatalf("reset template: %v", err)
		}
		if err := db.Create(&model.Setting{Key: "xrayTemplateConfig", Value: string(template)}).Error; err != nil {
			t.Fatalf("seed template: %v", err)
		}
		service.InvalidateSettingsCache()
		got, err := NewAmneziaWGJob().desiredOutboundInstances()
		if err != nil {
			t.Fatalf("%s: desiredOutboundInstances: %v", step.name, err)
		}
		var tags []string
		for _, d := range got {
			tags = append(tags, d.Instance.Tag)
		}
		if !slices.Equal(tags, step.want) {
			t.Errorf("%s: device tags = %v, want %v", step.name, tags, step.want)
		}
	}
}
