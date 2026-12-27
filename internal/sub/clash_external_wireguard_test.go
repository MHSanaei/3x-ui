package sub

import (
	"maps"
	"reflect"
	"testing"
)

func TestClashExternalWireguardOptions(t *testing.T) {
	const base = "wireguard://c2VjcmV0@engage.cloudflareclient.com:2408?publickey=cHVi&address=172.16.0.2%2F32%2C2606%3A4700%3A%3A2%2F128"
	common := map[string]any{
		"name": "external", "type": "wireguard", "udp": true,
		"server": "engage.cloudflareclient.com", "port": 2408,
		"private-key": "c2VjcmV0", "public-key": "cHVi",
		"ip": "172.16.0.2", "ipv6": "2606:4700::2",
	}
	tests := []struct {
		name  string
		query string
		want  map[string]any
	}{
		{"no options", "", nil},
		{"reserved", "&reserved=12%2C0%2C255", map[string]any{"reserved": []int{12, 0, 255}}},
		// mihomo refuses the whole config unless reserved is exactly three bytes.
		{"reserved too short", "&reserved=12%2C34", nil},
		{"reserved not a byte", "&reserved=12%2C34%2C256", nil},
		{"mtu", "&mtu=1380", map[string]any{"mtu": 1380}},
		{"mtu below the IPv6 minimum", "&mtu=1200", map[string]any{"mtu": 1280}},
		{"keepalive", "&keepalive=25", map[string]any{"persistent-keepalive": 25}},
		{"dns", "&dns=1.1.1.1%2C2606%3A4700%3A4700%3A%3A1111", map[string]any{
			"dns": []string{"1.1.1.1", "2606:4700:4700::1111"}, "remote-dns-resolve": true,
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := maps.Clone(common)
			maps.Copy(want, tc.want)
			got := (&SubClashService{}).clashProxyFromExternal(base+tc.query+"#warp", "external")
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got %#v\nwant %#v", got, want)
			}
		})
	}
}

func TestClashExternalWireguardKeepsSmallMTUWithoutIPv6(t *testing.T) {
	const link = "wireguard://c2VjcmV0@192.0.2.1:51820?publickey=cHVi&address=10.0.0.2%2F32&mtu=1200#wg"
	if got := (&SubClashService{}).clashProxyFromExternal(link, "external")["mtu"]; got != 1200 {
		t.Fatalf("mtu = %v, want 1200", got)
	}
}
