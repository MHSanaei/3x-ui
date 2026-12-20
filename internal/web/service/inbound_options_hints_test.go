package service

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
)

// The picker list is asked for on several pages; it must not pull every inbound's
// client array again while no inbound changed.
func TestInboundOptionsReadSettingsOnlyForAChangedRevision(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("inbound_option_hints")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	db := database.GetDB()
	shadowsocks := &model.Inbound{
		UserId: 1, Port: 31001, Tag: "opt-ss", Protocol: model.Shadowsocks, Enable: true,
		Settings: `{"method":"aes-256-gcm","network":"tcp,udp","clients":[{"email":"a@test","password":"p"}]}`,
	}
	vless := &model.Inbound{
		UserId: 1, Port: 31002, Tag: "opt-vless", Protocol: model.VLESS, Enable: true,
		StreamSettings: `{"network":"tcp","security":"reality"}`,
		Settings:       `{"clients":[{"email":"b@test","id":"0b6d5c2e-7c1a-4f4e-9d3b-000000000001"}],"decryption":"none"}`,
	}
	for _, inbound := range []*model.Inbound{shadowsocks, vless} {
		if err := db.Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}
	var queries []string
	record := func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			queries = append(queries, tx.Statement.SQL.String())
		}
	}
	if err := db.Callback().Query().After("gorm:query").Register("test:inbound_option_hints", record); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().After("gorm:row").Register("test:inbound_option_hints", record); err != nil {
		t.Fatal(err)
	}
	svc := new(InboundService)
	load := func() map[string]InboundOption {
		t.Helper()
		options, err := svc.GetInboundOptions(1)
		if err != nil {
			t.Fatal(err)
		}
		byTag := make(map[string]InboundOption, len(options))
		for _, option := range options {
			byTag[option.Tag] = option
		}
		return byTag
	}

	cold := load()
	if got := cold["opt-ss"]; got.SsMethod != "aes-256-gcm" || got.Network != "tcp,udp" {
		t.Fatalf("shadowsocks option = %+v, want method aes-256-gcm over tcp,udp", got)
	}
	if got := cold["opt-vless"]; got.Network != "tcp" || got.Security != "reality" || !got.TlsFlowCapable {
		t.Fatalf("vless option = %+v, want flow-capable tcp/reality", got)
	}

	queries = nil
	if warm := load(); !reflect.DeepEqual(warm, cold) {
		t.Fatalf("warm options = %+v, want the cold ones %+v", warm, cold)
	}
	if len(queries) != 1 || strings.Contains(queries[0], "settings") {
		t.Fatalf("unchanged inbounds still had their settings read: %v", queries)
	}

	if err := db.Exec("UPDATE inbounds SET settings = ? WHERE id = ?",
		`{"method":"chacha20-ietf-poly1305","clients":[]}`, shadowsocks.Id).Error; err != nil {
		t.Fatal(err)
	}
	queries = nil
	if got := load()["opt-ss"]; got.SsMethod != "chacha20-ietf-poly1305" || got.Network != "tcp" {
		t.Fatalf("edited shadowsocks option = %+v, want method chacha20-ietf-poly1305 over tcp", got)
	}
	if len(queries) != 2 || !strings.Contains(queries[1], "settings") {
		t.Fatalf("one edited inbound should add one settings read, got %v", queries)
	}
}

// Share links carry a TLS inbound's serverName as their SNI unless a host replaces it, so the
// Hosts form probes a pin with it; REALITY's serverNames are not that SNI.
func TestInboundOptionsCarryTheTLSServerName(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("inbound_option_server_name")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	setupBulkDB(t)
	settings := `{"clients":[{"email":"%s@test","id":"0b6d5c2e-7c1a-4f4e-9d3b-00000000000%d"}],"decryption":"none"}`
	inbounds := []*model.Inbound{
		{
			UserId: 1, Port: 31011, Tag: "opt-tls", Protocol: model.VLESS, Enable: true,
			StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":" real.example "}}`,
			Settings:       fmt.Sprintf(settings, "tls", 1),
		},
		{
			UserId: 1, Port: 31012, Tag: "opt-reality", Protocol: model.VLESS, Enable: true,
			StreamSettings: `{"network":"tcp","security":"reality","tlsSettings":{"serverName":"stale.example"},` +
				`"realitySettings":{"serverNames":["cover.example"]}}`,
			Settings: fmt.Sprintf(settings, "reality", 2),
		},
	}
	for _, inbound := range inbounds {
		if err := database.GetDB().Create(inbound).Error; err != nil {
			t.Fatal(err)
		}
	}

	options, err := new(InboundService).GetInboundOptions(1)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string, len(options))
	for _, option := range options {
		got[option.Tag] = option.TlsServerName
	}
	want := map[string]string{"opt-tls": "real.example", "opt-reality": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tlsServerName by tag = %v, want %v", got, want)
	}
}
