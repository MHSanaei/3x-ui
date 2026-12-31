package outboundcompat_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const compatUUID = "7c1c1d1e-0d0a-4b6e-9d5c-2b6f1d0c9a11"

func upgradeOne(t *testing.T, raw string, upgrade func(map[string]any) bool) (string, bool) {
	t.Helper()
	var outbound map[string]any
	if err := json.Unmarshal([]byte(raw), &outbound); err != nil {
		t.Fatal(err)
	}
	changed := upgrade(outbound)
	out, err := json.Marshal(outbound)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), changed
}

// Every nested shape the core refuses must come out as one it loads, with nothing lost.
func TestFlattenServerSatisfiesTheCore(t *testing.T) {
	tests := []struct{ name, raw, want string }{
		{
			"vmess vnext",
			`{"protocol":"vmess","settings":{"vnext":[{"address":"a.example.com","port":443,"users":[{"id":"` + compatUUID + `","security":"aes-128-gcm","level":3}]}]}}`,
			`{"protocol":"vmess","settings":{"address":"a.example.com","id":"` + compatUUID + `","level":3,"port":443,"security":"aes-128-gcm"}}`,
		},
		{
			"vless vnext on a mixed-case protocol and key",
			`{"protocol":"VLESS","settings":{"Vnext":[{"address":"10.0.0.1","port":443,"users":[{"id":"` + compatUUID + `","encryption":"none","reverse":{"tag":"r"}}]}]}}`,
			`{"protocol":"VLESS","settings":{"address":"10.0.0.1","encryption":"none","id":"` + compatUUID + `","port":443,"reverse":{"tag":"r"}}}`,
		},
		{
			"trojan servers",
			`{"protocol":"trojan","settings":{"servers":[{"address":"10.0.0.2","port":443,"password":"pw","email":"e"}]}}`,
			`{"protocol":"trojan","settings":{"address":"10.0.0.2","email":"e","password":"pw","port":443}}`,
		},
		{
			"shadowsocks servers",
			`{"protocol":"shadowsocks","settings":{"servers":[{"address":"b.example.com","port":8388,"method":"aes-256-gcm","password":"pw"}]}}`,
			`{"protocol":"shadowsocks","settings":{"address":"b.example.com","method":"aes-256-gcm","password":"pw","port":8388}}`,
		},
		{
			"socks servers without users",
			`{"protocol":"socks","settings":{"servers":[{"address":"127.0.0.1","port":1080,"users":[]}]}}`,
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":1080}}`,
		},
		{
			"http servers keep the headers beside them",
			`{"protocol":"http","settings":{"headers":{"X-A":"1"},"servers":[{"address":"127.0.0.1","port":8080,"users":[{"user":"u","pass":"p"}]}]}}`,
			`{"protocol":"http","settings":{"address":"127.0.0.1","headers":{"X-A":"1"},"pass":"p","port":8080,"user":"u"}}`,
		},
		{
			"a flat address wins, as it did in the older core",
			`{"protocol":"trojan","settings":{"address":"10.0.0.3","port":443,"password":"flat","servers":[{"address":"10.0.0.4","port":1,"password":"nested"}]}}`,
			`{"protocol":"trojan","settings":{"address":"10.0.0.3","password":"flat","port":443}}`,
		},
		{
			"a null list is refused too",
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":1080,"servers":null}}`,
			`{"protocol":"socks","settings":{"address":"127.0.0.1","port":1080}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := xray.ValidateOutboundConfig([]byte(tc.raw))
			if err == nil || !strings.Contains(err.Error(), "has been removed and migrated to flat") {
				t.Fatalf("the vendored core must refuse the nested shape, got %v", err)
			}
			got, changed := upgradeOne(t, tc.raw, outboundcompat.FlattenServer)
			if !changed || got != tc.want {
				t.Fatalf("changed=%v\n got: %s\nwant: %s", changed, got, tc.want)
			}
			if err := xray.ValidateOutboundConfig([]byte(got)); err != nil {
				t.Fatalf("flattened outbound still refused: %v", err)
			}
		})
	}
}

func TestUpgradeTemplateKeepsAnUntouchedTemplateByteForByte(t *testing.T) {
	raw := `{ "outbounds":[ {"protocol":"dns","settings":{"servers":["1.1.1.1"]}}, {"protocol":"vmess","settings":{"address":"a","port":1}} ] }`
	if got, changed := outboundcompat.UpgradeTemplate(raw, outboundcompat.Upgrade); changed || got != raw {
		t.Fatalf("changed=%v, got %s", changed, got)
	}
}
