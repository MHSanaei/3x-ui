package database

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const nestedServerOutbounds = `[{"protocol":"vmess","tag":"vm","settings":{"vnext":[{"address":"a.example.com","port":443,"users":[{"id":"7c1c1d1e-0d0a-4b6e-9d5c-2b6f1d0c9a11","security":"auto"}]}]}},` +
	`{"protocol":"shadowsocks","tag":"ss","settings":{"servers":[{"address":"b.example.com","port":8388,"method":"aes-256-gcm","password":"pw"}]}}]`

func rerunSeeder(t *testing.T, name string) {
	t.Helper()
	if err := GetDB().Where("seeder_name = ?", name).Delete(&model.HistoryOfSeeders{}).Error; err != nil {
		t.Fatalf("clear seeder history: %v", err)
	}
	if err := runSeeders(false); err != nil {
		t.Fatalf("runSeeders: %v", err)
	}
	var count int64
	if err := GetDB().Model(&model.HistoryOfSeeders{}).Where("seeder_name = ?", name).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("%s recorded %d times (%v), want 1", name, count, err)
	}
}

func seedOutboundSub(t *testing.T, outbounds string) *model.OutboundSubscription {
	t.Helper()
	sub := &model.OutboundSubscription{Remark: "donor", Url: "https://donor.example.com/sub", LastFetchedOutbounds: outbounds}
	if err := GetDB().Create(sub).Error; err != nil {
		t.Fatalf("create outbound subscription: %v", err)
	}
	return sub
}

func cachedOutbounds(t *testing.T, sub *model.OutboundSubscription) string {
	t.Helper()
	var stored model.OutboundSubscription
	if err := GetDB().First(&stored, sub.Id).Error; err != nil {
		t.Fatalf("reload outbound subscription: %v", err)
	}
	return stored.LastFetchedOutbounds
}

func TestOutboundFlatServerSeederUpgradesStoredOutbounds(t *testing.T) {
	initMigrateDB(t)
	seedTemplate(t, `{"outbounds":`+nestedServerOutbounds+`}`)
	sub := seedOutboundSub(t, nestedServerOutbounds)

	rerunSeeder(t, "OutboundFlatServerFix")

	var template struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(storedTemplate(t)), &template); err != nil {
		t.Fatal(err)
	}
	var cached []json.RawMessage
	if err := json.Unmarshal([]byte(cachedOutbounds(t, sub)), &cached); err != nil {
		t.Fatal(err)
	}
	for where, outbounds := range map[string][]json.RawMessage{"template": template.Outbounds, "subscription cache": cached} {
		if len(outbounds) != 2 {
			t.Fatalf("%s holds %d outbounds, want 2", where, len(outbounds))
		}
		for _, outbound := range outbounds {
			if err := xray.ValidateOutboundConfig(outbound); err != nil {
				t.Errorf("%s outbound still refused by xray-core: %v", where, err)
			}
		}
	}
}

// xray-core 26.12.22 (#7364) ignores the outbound-level mux, so a stored one silently stops working.
func TestOutboundMultiplexSeederMovesStoredMux(t *testing.T) {
	const legacy = `[{"mux":{"enabled":true,"concurrency":16},"protocol":"vless","settings":{"address":"10.0.0.1"}}]`
	const lifted = `[{"protocol":"vless","settings":{"address":"10.0.0.1","multiplex":{"maxInnerConns":16}}}]`
	initMigrateDB(t)
	seedTemplate(t, `{"outbounds":`+legacy+`}`)
	sub := seedOutboundSub(t, legacy)

	rerunSeeder(t, "OutboundMultiplexFix")

	var template struct {
		Outbounds json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(storedTemplate(t)), &template); err != nil {
		t.Fatal(err)
	}
	var compacted bytes.Buffer
	if err := json.Compact(&compacted, template.Outbounds); err != nil {
		t.Fatal(err)
	}
	if compacted.String() != lifted {
		t.Errorf("template outbounds = %s, want %s", compacted.String(), lifted)
	}
	if got := cachedOutbounds(t, sub); got != lifted {
		t.Errorf("cached outbounds = %s, want %s", got, lifted)
	}
}

// The panel looks for direct and blocking outbounds by their long names only, so one stored under
// the core's alias is misread by the outbound test and skipped by every freedom migration.
func TestOutboundProtocolAliasSeederSpellsOutStoredAliases(t *testing.T) {
	const aliased = `[{"protocol":"direct","settings":{"domainStrategy":"UseIPv4"},"tag":"d"},{"protocol":"block","tag":"b"}]`
	const spelled = `[{"protocol":"freedom","settings":{"domainStrategy":"UseIPv4"},"tag":"d"},{"protocol":"blackhole","tag":"b"}]`
	const migrated = `[{"protocol":"freedom","settings":{},"streamSettings":{"sockopt":{"domainStrategy":"UseIPv4"}},"tag":"d"},` +
		`{"protocol":"blackhole","tag":"b"}]`
	initMigrateDB(t)
	seedTemplate(t, `{"outbounds":`+aliased+`}`)
	sub := seedOutboundSub(t, aliased)

	if err := GetDB().Where("seeder_name = ?", "FreedomDomainStrategyFix").Delete(&model.HistoryOfSeeders{}).Error; err != nil {
		t.Fatal(err)
	}
	rerunSeeder(t, "OutboundProtocolAliasFix")

	var template bytes.Buffer
	if err := json.Compact(&template, []byte(storedTemplate(t))); err != nil {
		t.Fatal(err)
	}
	if want := `{"outbounds":` + migrated + `}`; template.String() != want {
		t.Errorf("template = %s, want %s", template.String(), want)
	}
	if got := cachedOutbounds(t, sub); got != spelled {
		t.Errorf("cached outbounds = %s, want %s", got, spelled)
	}
}

// xray-core 26.12.22 (#7564) refuses "brutal" on XHTTP and a post range from 0, and one such
// stream in any inbound or outbound keeps the whole core from starting.
func TestRefusedStreamValuesSeederUpgradesStoredStreams(t *testing.T) {
	const legacy = `{"finalmask":{"quicParams":{"congestion":"brutal"}},"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":"0-1000000"}}`
	const healed = `{"finalmask":{"quicParams":{"congestion":"bbr"}},"network":"xhttp","xhttpSettings":{"scMaxEachPostBytes":"1-1000000"}}`
	outbounds := func(stream string) string {
		return `[{"protocol":"vless","settings":{"address":"10.0.0.1"},"streamSettings":` + stream + `}]`
	}
	template := func(stream string) string {
		return `{"inbounds":[{"protocol":"vless","streamSettings":` + stream + `}],"outbounds":` + outbounds(stream) + `}`
	}
	initMigrateDB(t)
	seedTemplate(t, template(legacy))
	sub := seedOutboundSub(t, outbounds(legacy))
	inbound := &model.Inbound{Port: 443, Protocol: model.VLESS, Tag: "in-443", Settings: `{"clients":[]}`, StreamSettings: legacy}
	if err := GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}

	rerunSeeder(t, "RefusedStreamValuesFix")

	if err := GetDB().First(inbound, inbound.Id).Error; err != nil {
		t.Fatalf("reload inbound: %v", err)
	}
	for where, pair := range map[string][2]string{
		"template":           {storedTemplate(t), template(healed)},
		"subscription cache": {cachedOutbounds(t, sub), outbounds(healed)},
		"inbound row":        {inbound.StreamSettings, healed},
	} {
		var got bytes.Buffer
		if err := json.Compact(&got, []byte(pair[0])); err != nil {
			t.Fatalf("%s is not JSON: %v", where, err)
		}
		if got.String() != pair[1] {
			t.Errorf("%s\n got: %s\nwant: %s", where, got.String(), pair[1])
		}
	}
}
