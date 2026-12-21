package sub

import (
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
)

const (
	testWgServerSecret = "iJ2cBkrSGqRwIfYIDIxk7hr5RXfdR93MfJUL7yqkkH8="
	testWgSplitTunnel  = "0.0.0.0/5, 8.0.0.0/7, 172.32.0.0/11, ::/0"
)

func TestWireguardConfigTextFields(t *testing.T) {
	derived, err := wgutil.PublicKeyFromPrivate(testWgServerSecret)
	if err != nil {
		t.Fatal(err)
	}
	base := model.Client{PrivateKey: "client-key", AllowedIPs: []string{"10.0.0.2/32"}}
	withPSK := base
	withPSK.PreSharedKey = "psk"
	rangeKeepAlive := base
	rangeKeepAlive.KeepAlive = new(model.KeepAliveValue("15-25"))
	byPassword := model.Client{Password: "legacy-key"}

	cases := []struct {
		name      string
		settings  map[string]any
		client    model.Client
		want, not []string
	}{
		{"canonical preshared key", nil, withPSK, []string{"PresharedKey = psk"}, []string{"PreSharedKey"}},
		{"no preshared key", nil, base, nil, []string{"PresharedKey"}},
		{"server public key wins", map[string]any{"publicKey": "server-pub", "secretKey": testWgServerSecret}, base, []string{"PublicKey = server-pub"}, nil},
		{"public key from secret", map[string]any{"secretKey": testWgServerSecret}, base, []string{"PublicKey = " + derived}, nil},
		{"split tunnel trimmed", map[string]any{"clientAllowedIPs": " " + testWgSplitTunnel + " "}, base, []string{"AllowedIPs = " + testWgSplitTunnel + "\n", "Address = 10.0.0.2/32\n"}, []string{"0.0.0.0/0"}},
		{"blank split tunnel keeps full tunnel", map[string]any{"clientAllowedIPs": "   "}, base, []string{"AllowedIPs = 0.0.0.0/0, ::/0\n"}, nil},
		{"range keepalive stays out", nil, rangeKeepAlive, nil, []string{"PersistentKeepalive"}},
		{"password as private key", nil, byPassword, []string{"PrivateKey = legacy-key", "Address = 10.0.0.2/32"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := wireguardConfigText(tc.settings, tc.client, "vpn.example.test", 51820, "")
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("missing %q in\n%s", want, text)
				}
			}
			for _, not := range tc.not {
				if strings.Contains(text, not) {
					t.Errorf("unexpected %q in\n%s", not, text)
				}
			}
		})
	}
	for _, host := range []string{"2001:db8::1", "[2001:db8::1]"} {
		if text := wireguardConfigText(nil, base, host, 51820, ""); !strings.Contains(text, "Endpoint = [2001:db8::1]:51820") {
			t.Errorf("IPv6 host %q left unbracketed:\n%s", host, text)
		}
	}
	if text := wireguardConfigText(nil, model.Client{}, "vpn.example.test", 51820, ""); text != "" {
		t.Fatalf("a client without a key got a config:\n%s", text)
	}
}

func settingsClient(t *testing.T, inbound *model.Inbound, email string) model.Client {
	t.Helper()
	clients, err := service.ParseInboundSettingsClients(inbound.Settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, client := range clients {
		if client.Email == email {
			return client
		}
	}
	t.Fatalf("no client %q in the inbound settings", email)
	return model.Client{}
}

func TestTunnelConfigsListEveryDevice(t *testing.T) {
	inbound := &model.Inbound{
		Protocol: model.WireGuard,
		Port:     51820,
		Settings: `{"secretKey":"` + testWgServerSecret + `","clients":[{"email":"alice","enable":false,
			"privateKey":"primary-key","allowedIPs":["10.0.0.2/32"],
			"wireguardDevices":[
				{"id":"phone","name":"Phone","enable":true,"privateKey":"phone-key","publicKey":"phone-pub","preSharedKey":"phone-psk","allowedIPs":["10.0.0.3/32"]},
				{"id":"tablet","name":"Tablet","enable":false,"privateKey":"tablet-key","publicKey":"tablet-pub","allowedIPs":["10.0.0.4/32"]}]}]}`,
	}
	s := &SubService{address: "vpn.example.test", hostsLoaded: map[int]bool{0: true}}
	configs := s.tunnelConfigs(inbound, settingsClient(t, inbound, "alice"))
	want := []struct {
		id, name, key, address string
		enabled                bool
	}{
		{"primary", "", "primary-key", "10.0.0.2/32", false},
		{"phone", "Phone", "phone-key", "10.0.0.3/32", true},
		{"tablet", "Tablet", "tablet-key", "10.0.0.4/32", false},
	}
	if len(configs) != len(want) {
		t.Fatalf("got %d configs, want %d: %+v", len(configs), len(want), configs)
	}
	for i, w := range want {
		c := configs[i]
		if c.DeviceId != w.id || c.DeviceName != w.name || c.Enabled != w.enabled || c.Endpoint != "" {
			t.Errorf("config %d = %+v, want %+v", i, c, w)
		}
		for _, line := range []string{"PrivateKey = " + w.key, "Address = " + w.address, "Endpoint = vpn.example.test:51820"} {
			if !strings.Contains(c.Text, line) {
				t.Errorf("config %d misses %q:\n%s", i, line, c.Text)
			}
		}
	}
	if !strings.Contains(configs[1].Text, "PresharedKey = phone-psk") || strings.Contains(configs[2].Text, "PresharedKey") {
		t.Error("a device config carries another identity's preshared key")
	}
}
