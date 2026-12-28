package service

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/tsubasa"
)

const tsubasaTestSettings = `{"tunnelAddress":"10.42.0.1/24","clients":[{"email":"alice@test","password":"not-a-real-password-for-test","allowedIPs":["10.42.0.2/32"],"enable":true}]}`

func enableTsubasaTest(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("Tsubasa is Linux only")
	}
	exe := "/usr/bin/true"
	if _, err := tsubasa.ResolveTrustedBinary(exe); err != nil {
		t.Skip("no administrator-controlled fixture executable")
	}
	// No command is executed: only validate the path.
	t.Setenv("XUI_TSUBASA_BINARY", exe)
}

func TestTsubasaInboundValidation(t *testing.T) {
	enableTsubasaTest(t)
	ib := model.Inbound{Protocol: model.Tsubasa, Port: 15300, Listen: "0.0.0.0", Enable: true, Settings: tsubasaTestSettings}
	if err := validateTsubasaInbound(&ib, nil); err != nil {
		t.Fatal(err)
	}
	nodeID := 1
	for name, mutate := range map[string]func(*model.Inbound){
		"remote":       func(i *model.Inbound) { i.NodeID = &nodeID },
		"quota":        func(i *model.Inbound) { i.Total = 1 },
		"recurring":    func(i *model.Inbound) { i.TrafficReset = "monthly" },
		"first-use":    func(i *model.Inbound) { i.ExpiryTime = -1 },
		"wrong subnet": func(i *model.Inbound) { i.Settings = strings.ReplaceAll(i.Settings, "10.42.0.2", "192.0.2.2") },
		"bad port":     func(i *model.Inbound) { i.Port = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := ib
			mutate(&bad)
			if err := validateTsubasaInbound(&bad, nil); err == nil {
				t.Fatal("invalid configuration accepted")
			}
		})
	}
	t.Setenv("XUI_TSUBASA_BINARY", "")
	if err := validateTsubasaInbound(&ib, nil); err == nil {
		t.Fatal("missing administrator opt-in accepted")
	}
	if inboundTransports(model.Tsubasa, "", "") != transportUDP {
		t.Fatal("incorrect transport classification")
	}
	if !servedOutsideXray(model.Tsubasa) {
		t.Fatal("Tsubasa must not be sent to Xray")
	}
}

func TestTsubasaNormalizedRoster(t *testing.T) {
	enableTsubasaTest(t)
	setupConflictDB(t)
	ib := mkInbound(t, 15300, model.Tsubasa, tsubasaTestSettings)
	var parsed struct {
		Clients []model.Client `json:"clients"`
	}
	if err := json.Unmarshal([]byte(tsubasaTestSettings), &parsed); err != nil {
		t.Fatal(err)
	}
	svc := &ClientService{}
	db := database.GetDB()
	if err := svc.SyncInbound(db, ib.Id, parsed.Clients); err != nil {
		t.Fatal(err)
	}
	changed := parsed.Clients[0]
	changed.AllowedIPs = []string{"10.42.0.3/32"}
	changed.Password = "not-a-real-other-password"
	if err := svc.SyncInbound(db, ib.Id, []model.Client{changed}); err != nil {
		t.Fatal(err)
	}
	loaded, err := TsubasaNormalizedInbound(db, ib)
	if err != nil {
		t.Fatal(err)
	}
	loaded.Enable = true
	config, on, err := tsubasa.ConfigForInbound(tsubasaDraft(loaded), time.Now())
	if err != nil || !on || len(config.Clients) != 1 {
		t.Fatalf("invalid normalized roster: %v", err)
	}
	if config.Clients[0].IP != "10.42.0.3" || config.Clients[0].Password != changed.Password {
		t.Fatal("updated credentials not persisted")
	}
	other := mkInbound(t, 15301, model.VLESS, `{"clients":[]}`)
	if err := svc.SyncInbound(db, other.Id, []model.Client{changed}); err == nil {
		t.Fatal("Tsubasa shared identity accepted")
	}
	second := *ib
	second.Id = 0
	if err := checkTsubasaSingleton(db, &second); err == nil {
		t.Fatal("second Tsubasa inbound accepted")
	}
}
