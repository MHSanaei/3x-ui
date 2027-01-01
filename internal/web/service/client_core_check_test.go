package service

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const (
	coreCheckUUID  = "11111111-1111-1111-1111-111111111111"
	coreCheckShort = "11111111-1111-1111-1111-11111111111"
	coreCheckKey   = "aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ="
	coreCheckTLS   = `{"network":"tcp","security":"reality","realitySettings":{"target":"a.test:443","serverNames":["a.test"],"privateKey":"aMqLGdQxLgd9xaH8XmNt4T9LkCbDtXNqE0Vf1nUu8kQ","shortIds":[""]}}`
)

// storeInboundWithClients writes the row as an older version left it, past every check of a save.
func storeInboundWithClients(t *testing.T, protocol model.Protocol, settings, stream string) *model.Inbound {
	t.Helper()
	setupConflictDB(t)
	row := &model.Inbound{UserId: 1, Tag: "stored", Enable: true, Port: 46150, Protocol: protocol, Settings: settings, StreamSettings: stream}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatal(err)
	}
	clients, err := (&InboundService{}).GetClients(row)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(database.GetDB(), row.Id, clients); err != nil {
		t.Fatal(err)
	}
	return row
}

func emittedUsers(t *testing.T, config *xray.InboundConfig) map[string]map[string]any {
	t.Helper()
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := xray.ValidateInboundConfig(raw, true); err != nil {
		t.Errorf("the core's loader refuses the config: %v", err)
	}
	var settings struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal(config.Settings, &settings); err != nil {
		t.Fatal(err)
	}
	users := map[string]map[string]any{}
	for _, client := range settings.Clients {
		users[client["email"].(string)] = client
	}
	return users
}

// One user the core cannot build and it refuses its whole config, so no inbound of the panel comes up.
func TestACoreConfigLeavesOutAClientXrayCannotRead(t *testing.T) {
	client := func(email, fields string) string {
		return fmt.Sprintf(`{"email":"%s","enable":true,"subId":"%s",%s}`, email, email, fields)
	}
	for name, tc := range map[string]struct {
		protocol         model.Protocol
		settings, stream string
		clients          []string
	}{
		"vless": {model.VLESS, `"decryption":"none"`, coreCheckTLS, []string{
			client("good", `"id":"`+coreCheckUUID+`"`), client("named", `"id":"laptop"`),
			client("bad-short", `"id":"`+coreCheckShort+`"`), client("bad-braces", `"id":"{`+coreCheckUUID+`}"`), client("bad-blank", `"id":""`),
			client("old-flow", `"id":"`+coreCheckUUID+`","flow":"xtls-rprx-direct"`), client("no-tag", `"id":"`+coreCheckUUID+`","reverse":{"tag":""}`),
		}},
		"vmess": {model.VMESS, `"x":1`, `{"network":"tcp"}`, []string{client("good", `"id":"`+coreCheckUUID+`"`), client("bad", `"id":"`+coreCheckShort+`"`)}},
		"shadowsocks 2022": {model.Shadowsocks, `"method":"2022-blake3-aes-256-gcm","password":"` + coreCheckKey + `","network":"tcp"`, `{"network":"tcp"}`, []string{
			client("good", `"password":"`+coreCheckKey+`"`), client("bad", `"password":"p"`),
		}},
		"shadowsocks": {model.Shadowsocks, `"method":"aes-256-gcm","password":"x","network":"tcp"`, `{"network":"tcp"}`, []string{
			client("good", `"password":"p"`), client("bad", `"password":""`),
		}},
	} {
		t.Run(name, func(t *testing.T) {
			row := storeInboundWithClients(t, tc.protocol, `{`+tc.settings+`,"clients":[`+strings.Join(tc.clients, ",")+`]}`, tc.stream)
			config, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			hot, err := (&InboundService{}).buildInboundForLocalRuntime(database.GetDB(), row)
			if err != nil {
				t.Fatal(err)
			}
			built := map[string]*xray.InboundConfig{"hot add": hot.GenXrayInboundConfig()}
			for i := range config.InboundConfigs {
				if config.InboundConfigs[i].Tag == "stored" {
					built["next start"] = &config.InboundConfigs[i]
				}
			}
			for when, inbound := range built {
				users := emittedUsers(t, inbound)
				for _, raw := range tc.clients {
					var client model.Client
					if err := json.Unmarshal([]byte(raw), &client); err != nil {
						t.Fatal(err)
					}
					if _, there := users[client.Email]; there == strings.HasPrefix(client.Email, "bad") {
						t.Errorf("%s: client %q in the config: %v", when, client.Email, there)
					}
				}
				if flow, ok := users["old-flow"]["flow"]; ok {
					t.Errorf("%s: flow %q is one the core no longer knows", when, flow)
				}
			}
			if len(built) != 2 {
				t.Fatal("the inbound is not in the config")
			}
		})
	}
}

func TestAddInboundRefusesAnIDXrayCannotRead(t *testing.T) {
	add := func(enable bool, id string, push bool) error {
		setupConflictDB(t)
		_, _, err := (&InboundService{FromNodeSync: push}).AddInbound(&model.Inbound{
			UserId: 1, Port: 46150, Protocol: model.VLESS, StreamSettings: `{"network":"tcp"}`,
			Settings: fmt.Sprintf(`{"decryption":"none","clients":[{"email":"a","enable":%t,"id":"%s"}]}`, enable, id),
		})
		return err
	}
	if err := add(true, coreCheckShort, false); err == nil || !strings.Contains(err.Error(), "invalid UUID") {
		t.Errorf("a UUID one character short: got %v", err)
	}
	for name, err := range map[string]error{
		"a custom ID":                       add(true, "laptop", false),
		"a disabled client":                 add(false, coreCheckShort, false),
		"a push, which has to go in anyway": add(true, coreCheckShort, true),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAddedShadowsocks2022ClientKeepsOneKey(t *testing.T) {
	setupConflictDB(t)
	row, _, err := (&InboundService{}).AddInbound(&model.Inbound{
		UserId: 1, Port: 46150, Protocol: model.Shadowsocks, StreamSettings: `{"network":"tcp"}`,
		Settings: `{"method":"2022-blake3-aes-256-gcm","password":"` + coreCheckKey + `","network":"tcp","clients":[{"email":"a","enable":true,"password":"p"}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	clients, err := (&InboundService{}).GetClients(row)
	if err != nil {
		t.Fatal(err)
	}
	record, err := (&ClientService{}).GetRecordByEmail(nil, "a")
	if err != nil {
		t.Fatal(err)
	}
	if clients[0].Password == "p" || record.Password != clients[0].Password {
		t.Fatalf("the inbound has key %q and the client record %q", clients[0].Password, record.Password)
	}
}

func TestAWireguardClientThatIsOffIsNotJudged(t *testing.T) {
	setupConflictDB(t)
	row, _, err := (&InboundService{}).AddInbound(&model.Inbound{
		UserId: 1, Port: 46150, Protocol: model.WireGuard,
		Settings: `{"secretKey":"` + coreCheckKey + `","clients":[{"email":"on","enable":true,"publicKey":"` + coreCheckKey + `","allowedIPs":["10.0.0.2/32"]},{"email":"off","enable":false,"publicKey":"short","allowedIPs":["10.0.0.3/32"]}]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if clients, err := (&InboundService{}).GetClients(row); err != nil || len(clients) != 2 {
		t.Fatalf("stored clients %v, %v", clients, err)
	}
}

func TestSwitchingOnAnInboundXrayRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		protocol               model.Protocol
		settings, stream, want string
	}{
		"xDNS without a domain":          {model.VLESS, `{"decryption":"none","clients":[]}`, `{"network":"kcp","kcpSettings":{},"finalmask":{"udp":[{"type":"xdns","settings":{"domains":[]}}]}}`, "empty domains"},
		"TUN gateway without its prefix": {"tun", `{"name":"xray9","gateway":["10.0.0.1"]}`, ``, `TUN gateway: "10.0.0.1"`},
		"TUN route without its prefix":   {"tun", `{"name":"xray9","autoSystemRoutingTable":["1.2.3.4"]}`, ``, `TUN autoSystemRoutingTable: "1.2.3.4"`},
	} {
		t.Run(name, func(t *testing.T) {
			row := storeInboundWithClients(t, tc.protocol, tc.settings, tc.stream)
			if err := database.GetDB().Model(row).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			service := &InboundService{}
			if _, err := service.SetInboundEnable(row.Id, true); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got error %v, want the core's reason", err)
			}
			if stored, err := service.GetInbound(row.Id); err != nil || stored.Enable {
				t.Fatalf("stored enable = %v, %v", stored.Enable, err)
			}
		})
	}
}

// The config build repairs these rows, so they run until something switches them off: an admin, or a
// traffic limit whose reset then uses the same switch.
func TestSwitchingOnAnInboundTheConfigBuildRepairs(t *testing.T) {
	plain := `{"decryption":"none","clients":[]}`
	for name, row := range map[string][2]string{
		"XMC mask without profiles":        {plain, `{"network":"tcp","finalmask":{"tcp":[{"type":"xmc","settings":{"password":"pw","usernames":["Dream"]}}]}}`},
		"xDNS domains as strings":          {plain, `{"network":"kcp","kcpSettings":{},"finalmask":{"udp":[{"type":"xdns","settings":{"domains":["t.example.com:txt"]}}]}}`},
		"brutal under XHTTP":               {plain, `{"network":"xhttp","xhttpSettings":{"path":"/"},"finalmask":{"quicParams":{"congestion":"brutal","brutalUp":"10 mbps"}}}`},
		"XHTTP posts from size 0":          {plain, `{"network":"xhttp","xhttpSettings":{"path":"/","scMaxEachPostBytes":"0-100"}}`},
		"no fallbacks beside a decryption": {`{"decryption":"mlkem768x25519plus.native.600s.` + strings.TrimSuffix(coreCheckKey, "=") + `","fallbacks":[],"clients":[]}`, `{"network":"tcp"}`},
	} {
		t.Run(name, func(t *testing.T) {
			row := storeInboundWithClients(t, model.VLESS, row[0], row[1])
			config, err := (&XrayService{}).GetXrayConfig()
			if err != nil {
				t.Fatal(err)
			}
			at := slices.IndexFunc(config.InboundConfigs, func(ib xray.InboundConfig) bool { return ib.Tag == "stored" })
			if at < 0 {
				t.Fatal("the inbound is not in the config")
			}
			emittedUsers(t, &config.InboundConfigs[at])
			service := &InboundService{}
			for _, enable := range []bool{false, true} {
				if _, err := service.SetInboundEnable(row.Id, enable); err != nil {
					t.Fatalf("switch to %v: %v", enable, err)
				}
			}
		})
	}
}

// The stored clients stay across a change of protocol, without the credential the new one needs.
func TestAProtocolChangeNeedsClientsOfTheNewOne(t *testing.T) {
	settings := map[model.Protocol][2]string{
		model.VLESS:     {`{"decryption":"none","clients":[{"email":"a","enable":true,"id":"` + coreCheckUUID + `"}]}`, `{"network":"tcp"}`},
		model.Trojan:    {`{"clients":[{"email":"a","enable":true,"password":"pw"}]}`, `{"network":"tcp"}`},
		model.WireGuard: {`{"secretKey":"` + coreCheckKey + `","clients":[{"email":"a","enable":true,"publicKey":"` + coreCheckKey + `","allowedIPs":["10.0.0.2/32"]}]}`, ``},
	}
	for from, stored := range settings {
		for to, posted := range settings {
			t.Run(string(from)+" to "+string(to), func(t *testing.T) {
				setupConflictDB(t)
				service := &InboundService{}
				row, _, err := service.AddInbound(&model.Inbound{UserId: 1, Port: 46150, Protocol: from, Settings: stored[0], StreamSettings: stored[1]})
				if err != nil {
					t.Fatal(err)
				}
				_, _, err = service.UpdateInbound(&model.Inbound{Id: row.Id, UserId: 1, Port: 46150, Protocol: to, Settings: posted[0], StreamSettings: posted[1]})
				if refused := err != nil; refused != (from != to) {
					t.Fatalf("got error %v", err)
				}
			})
		}
	}
}

// A save makes the keys of a 2022 cipher itself. With an older one a blank password is a client the config
// leaves out, so the panel would show it as working.
func TestAnOlderShadowsocksCipherNeedsClientPasswords(t *testing.T) {
	const (
		older = `{"method":"aes-256-gcm","password":"x","network":"tcp","clients":[%s]}`
		newer = `{"method":"2022-blake3-aes-256-gcm","password":"` + coreCheckKey + `","network":"tcp","clients":[%s]}`
		vless = `{"decryption":"none","clients":[{"email":"a","enable":true,"id":"` + coreCheckUUID + `"}]}`
		blank = `{"email":"a","enable":true,"password":""}`
	)
	add := func(t *testing.T, protocol model.Protocol, settings string, push bool) (*model.Inbound, error) {
		setupConflictDB(t)
		row, _, err := (&InboundService{FromNodeSync: push}).AddInbound(&model.Inbound{UserId: 1, Port: 46150, Protocol: protocol, Settings: settings, StreamSettings: `{"network":"tcp"}`})
		return row, err
	}
	change := func(t *testing.T, from model.Protocol, settings, cipher string) error {
		row, err := add(t, from, settings, false)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = (&InboundService{}).UpdateInbound(&model.Inbound{Id: row.Id, UserId: 1, Port: 46150, Protocol: model.Shadowsocks, Settings: fmt.Sprintf(cipher, ""), StreamSettings: `{"network":"tcp"}`})
		return err
	}
	for name, tc := range map[string]struct {
		save    func(t *testing.T) error
		refused bool
	}{
		"added": {func(t *testing.T) error {
			_, err := add(t, model.Shadowsocks, fmt.Sprintf(older, blank), false)
			return err
		}, true},
		"added, 2022": {func(t *testing.T) error {
			_, err := add(t, model.Shadowsocks, fmt.Sprintf(newer, blank), false)
			return err
		}, false},
		"added, but off": {func(t *testing.T) error {
			_, err := add(t, model.Shadowsocks, fmt.Sprintf(older, strings.Replace(blank, "true", "false", 1)), false)
			return err
		}, false},
		"pushed by a master": {func(t *testing.T) error {
			_, err := add(t, model.Shadowsocks, fmt.Sprintf(older, blank), true)
			return err
		}, false},
		"changed from VLESS":       {func(t *testing.T) error { return change(t, model.VLESS, vless, older) }, true},
		"changed from VLESS, 2022": {func(t *testing.T) error { return change(t, model.VLESS, vless, newer) }, false},
		"changed from Trojan": {func(t *testing.T) error {
			return change(t, model.Trojan, `{"clients":[{"email":"a","enable":true,"password":"pw"}]}`, older)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.save(t)
			if refused := err != nil && strings.Contains(err.Error(), `client "a": the password is empty`); refused != tc.refused || (err != nil && !refused) {
				t.Fatalf("got error %v", err)
			}
		})
	}
}

func TestTheClientAPIJudgesANewID(t *testing.T) {
	inbound := func(t *testing.T, id string) *model.Inbound {
		return storeInboundWithClients(t, model.VLESS, `{"decryption":"none","clients":[{"email":"a","enable":true,"subId":"s","id":"`+id+`"}]}`, `{"network":"tcp"}`)
	}
	update := func(id string, enable bool) error {
		_, err := (&ClientService{}).UpdateByEmail(&InboundService{}, "a", model.Client{Email: "a", SubID: "s", ID: id, Enable: enable}, 0)
		return err
	}
	row := inbound(t, coreCheckUUID)
	_, created := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: model.Client{Email: "b", SubID: "t", Enable: true, ID: coreCheckShort}, InboundIds: []int{row.Id}})
	for what, err := range map[string]error{"create": created, "update": update(coreCheckShort, true)} {
		if err == nil || !strings.Contains(err.Error(), "invalid UUID") {
			t.Errorf("%s: got error %v", what, err)
		}
	}
	// One stored before this check can be disabled, and repaired.
	inbound(t, coreCheckShort)
	if err := update(coreCheckShort, false); err != nil {
		t.Errorf("disable: %v", err)
	}
	if err := update(coreCheckUUID, true); err != nil {
		t.Errorf("repair: %v", err)
	}
	if record, err := (&ClientService{}).GetRecordByEmail(nil, "a"); err != nil || !reflect.DeepEqual([]any{record.UUID, record.Enable}, []any{coreCheckUUID, true}) {
		t.Errorf("record after the repair: %+v, %v", record, err)
	}
}

// The core runs without a flow it does not know, so the panel would show a client as Vision that is not.
func TestAFlowXrayDoesNotKnow(t *testing.T) {
	const typo = "xtls-rprx-visoin"
	unknown := `unknown flow "` + typo + `"`
	clients := func(flow string) string {
		return `{"decryption":"none","clients":[{"email":"a","enable":true,"subId":"s","id":"` + coreCheckUUID + `","flow":"` + flow + `"}]}`
	}
	add := func(stream string, push bool) error {
		setupConflictDB(t)
		_, _, err := (&InboundService{FromNodeSync: push}).AddInbound(&model.Inbound{UserId: 1, Port: 46150, Protocol: model.VLESS, Settings: clients(typo), StreamSettings: stream})
		return err
	}
	if err := add(coreCheckTLS, false); err == nil || !strings.Contains(err.Error(), unknown) {
		t.Errorf("an added inbound: got %v", err)
	}
	if err := add(`{"network":"ws"}`, false); err != nil {
		t.Errorf("an inbound that uses no flow: %v", err)
	}
	if err := add(coreCheckTLS, true); err != nil {
		t.Errorf("a push, which has to go in anyway: %v", err)
	}

	update := func(flow string, enable bool) error {
		_, err := (&ClientService{}).UpdateByEmail(&InboundService{}, "a", model.Client{Email: "a", SubID: "s", ID: coreCheckUUID, Enable: enable, Flow: flow}, 0)
		return err
	}
	row := storeInboundWithClients(t, model.VLESS, clients(visionFlow), coreCheckTLS)
	create := func(push bool) error {
		_, err := (&ClientService{FromNodeSync: push}).Create(&InboundService{}, &ClientCreatePayload{Client: model.Client{Email: "b", SubID: "t", Enable: true, ID: coreCheckUUID, Flow: typo}, InboundIds: []int{row.Id}})
		return err
	}
	for what, err := range map[string]error{"create": create(false), "update": update(typo, true)} {
		if err == nil || !strings.Contains(err.Error(), unknown) {
			t.Errorf("%s: got %v", what, err)
		}
	}
	if err := create(true); err != nil {
		t.Errorf("create by a master: %v", err)
	}
	storeInboundWithClients(t, model.VLESS, clients(typo), coreCheckTLS)
	if err := update(typo, false); err != nil {
		t.Errorf("disable one stored with it: %v", err)
	}
	if err := update(visionFlow, true); err != nil {
		t.Errorf("repair one stored with it: %v", err)
	}
}

func TestADroppedFlowIsLogged(t *testing.T) {
	logger.InitLogger(logging.WARNING)
	row := storeInboundWithClients(t, model.VLESS, `{"decryption":"none","clients":[{"email":"dropped-flow","enable":true,"id":"`+coreCheckUUID+`","flow":"xtls-rprx-direct"}]}`, coreCheckTLS)
	for when, build := range map[string]func() error{
		"next start": func() error { _, err := (&XrayService{}).GetXrayConfig(); return err },
		"hot add": func() error {
			_, err := (&InboundService{}).buildInboundForLocalRuntime(database.GetDB(), row)
			return err
		},
	} {
		logged := func() int {
			return strings.Count(strings.Join(logger.GetLogs(10000, "warning"), "\n"), `client "dropped-flow" runs without its flow "xtls-rprx-direct"`)
		}
		before := logged()
		if err := build(); err != nil {
			t.Fatal(err)
		}
		if got := logged() - before; got != 1 {
			t.Errorf("%s: %d warnings, want 1", when, got)
		}
	}
}

// An imported inbound stored limits the client API refuses: a negative quota reads as unlimited, and no
// job ever renews or resets a client with the other two.
func TestAddInboundRefusesTheLimitsTheClientAPIRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		spoil func(*model.Client)
		want  string
	}{
		"negative quota":       {func(c *model.Client) { c.TotalGB = -1 }, `client "bad@x": totalGB must be >= 0`},
		"negative renewal cap": {func(c *model.Client) { c.ResetMax = -1 }, `client "bad@x": client resetMax must not be negative, got: -1`},
		"unknown reset cycle":  {func(c *model.Client) { c.TrafficReset = "yearly" }, `client "bad@x": client trafficReset must be never, hourly, daily, weekly or monthly, got: yearly`},
	} {
		for _, fromNodeSync := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fromNodeSync=%v", name, fromNodeSync), func(t *testing.T) {
				setupConflictDB(t)
				client := model.Client{ID: coreCheckUUID, Email: "bad@x", SubID: "s-bad", Enable: true}
				tc.spoil(&client)
				inbound := &model.Inbound{
					Tag: "import", Enable: true, Port: 51890, Protocol: model.VLESS,
					Settings:       strings.Replace(clientsSettings(t, []model.Client{client}), "{", `{"decryption":"none",`, 1),
					StreamSettings: `{"network":"tcp"}`,
				}
				_, _, err := (&InboundService{FromNodeSync: fromNodeSync}).AddInbound(inbound)
				if fromNodeSync {
					if err != nil {
						t.Fatalf("a master's push of a stored client was refused: %v", err)
					}
					return
				}
				if err == nil || strings.TrimSpace(err.Error()) != tc.want {
					t.Fatalf("AddInbound error = %v, want %s", err, tc.want)
				}
			})
		}
	}
}
