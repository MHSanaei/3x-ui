package job

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func initLdapJobDB(t *testing.T) {
	t.Helper()
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
}

func TestBuildClient_ConvertsDefaultTotalGBToBytes(t *testing.T) {
	j := NewLdapSyncJob()
	c := j.buildClient("user@example.com", 10, 0, 0)
	if want := int64(10) * 1024 * 1024 * 1024; c.TotalGB != want {
		t.Errorf("TotalGB = %d, want %d", c.TotalGB, want)
	}
}

func TestLdapCreateClients_AttachesToAllConfiguredInbounds(t *testing.T) {
	initLdapJobDB(t)
	db := database.GetDB()

	tags := []string{"in-1080-tcp", "in-1081-tcp", "in-1082-tcp"}
	protocols := []model.Protocol{model.VLESS, model.Trojan, model.VLESS}
	inboundIds := make([]int, 0, len(tags))
	for i, tag := range tags {
		ib := &model.Inbound{
			UserId:         1,
			Tag:            tag,
			Enable:         true,
			Port:           42080 + i,
			Protocol:       protocols[i],
			Settings:       `{"clients": []}`,
			StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create inbound %s: %v", tag, err)
		}
		inboundIds = append(inboundIds, ib.Id)
	}

	j := NewLdapSyncJob()
	const email = "user@example.com"
	j.createClients([]model.Client{j.buildClient(email, 0, 0, 0)}, inboundIds, tags)

	rec := &model.ClientRecord{}
	if err := db.Where("email = ?", email).First(rec).Error; err != nil {
		t.Fatalf("client record for %s not created: %v", email, err)
	}
	if rec.SubID == "" {
		t.Error("created LDAP client must carry a subId")
	}

	clientSvc := &service.ClientService{}
	for i, id := range inboundIds {
		clients, err := clientSvc.ListForInbound(nil, id)
		if err != nil {
			t.Fatalf("ListForInbound(%s): %v", tags[i], err)
		}
		if len(clients) != 1 || clients[0].Email != email {
			t.Fatalf("inbound %s must carry exactly the LDAP client, got %d clients", tags[i], len(clients))
		}
		if clients[0].SubID != rec.SubID {
			t.Errorf("inbound %s client subId = %q, want the shared %q", tags[i], clients[0].SubID, rec.SubID)
		}
	}

	trojanClients, err := clientSvc.ListForInbound(nil, inboundIds[1])
	if err != nil {
		t.Fatalf("ListForInbound(trojan): %v", err)
	}
	if trojanClients[0].Password == "" {
		t.Error("trojan inbound client must get a generated password")
	}
	vlessClients, err := clientSvc.ListForInbound(nil, inboundIds[0])
	if err != nil {
		t.Fatalf("ListForInbound(vless): %v", err)
	}
	if vlessClients[0].ID == "" {
		t.Error("vless inbound client must get a generated uuid")
	}
}

// TestLdapCreateClients_FlagsRestartWhenEveryClientPartlyApplies pins that the
// restart survives created == 0, the case a partly-applied batch always hits.
func TestLdapCreateClients_FlagsRestartWhenEveryClientPartlyApplies(t *testing.T) {
	initLdapJobDB(t)
	db := database.GetDB()

	healthy := &model.Inbound{
		UserId: 1, Tag: "in-42180-tcp", Enable: true, Port: 42180,
		Protocol: model.VLESS, Settings: `{"clients": []}`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	broken := &model.Inbound{
		UserId: 1, Tag: "in-42181-tcp", Enable: true, Port: 42181,
		Protocol: model.VLESS, Settings: `{"clients":`,
		StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	for _, ib := range []*model.Inbound{healthy, broken} {
		if err := db.Create(ib).Error; err != nil {
			t.Fatalf("create inbound %s: %v", ib.Tag, err)
		}
	}

	j := NewLdapSyncJob()
	j.xrayService.IsNeedRestartAndSetFalse()
	j.createClients([]model.Client{j.buildClient("partial@example.com", 0, 0, 0)},
		[]int{healthy.Id, broken.Id}, []string{healthy.Tag, broken.Tag})

	clients, err := (&service.ClientService{}).ListForInbound(nil, healthy.Id)
	if err != nil {
		t.Fatalf("ListForInbound(%s): %v", healthy.Tag, err)
	}
	if len(clients) != 1 {
		t.Fatalf("healthy inbound holds %d clients, want the partly-applied 1", len(clients))
	}
	if !j.xrayService.IsNeedRestartAndSetFalse() {
		t.Fatal("a partly-applied LDAP batch left Xray unflagged for restart")
	}
}

// ldapDisabledClientsInbound seeds one local inbound holding the given clients
// switched off everywhere, each with its own client_traffics row.
func ldapDisabledClientsInbound(t *testing.T, rows []xray.ClientTraffic) *model.Inbound {
	t.Helper()
	initLdapJobDB(t)
	db := database.GetDB()
	clients := make([]model.Client, 0, len(rows))
	for i, row := range rows {
		clients = append(clients, model.Client{
			Email: row.Email, ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
			Enable: false, TotalGB: row.Total, ExpiryTime: row.ExpiryTime,
		})
	}
	settings, _ := json.Marshal(map[string]any{"clients": clients, "decryption": "none"})
	ib := &model.Inbound{
		UserId: 1, Enable: true, Port: 47300, Protocol: model.VLESS,
		Tag: "ldap-local-in", Settings: string(settings), StreamSettings: `{"network":"tcp"}`,
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatalf("create inbound: %v", err)
	}
	for i, c := range clients {
		rec := model.ClientRecord{Email: c.Email, UUID: c.ID, Enable: false, TotalGB: c.TotalGB, ExpiryTime: c.ExpiryTime}
		if err := db.Create(&rec).Error; err != nil {
			t.Fatalf("create client record: %v", err)
		}
		// gorm default:true drops an explicit false on Create (#6478).
		if err := db.Model(&rec).Update("enable", false).Error; err != nil {
			t.Fatalf("disable client record: %v", err)
		}
		if err := db.Create(&model.ClientInbound{ClientId: rec.Id, InboundId: ib.Id}).Error; err != nil {
			t.Fatalf("link client: %v", err)
		}
		traffic := rows[i]
		traffic.InboundId = ib.Id
		if err := db.Create(&traffic).Error; err != nil {
			t.Fatalf("create client traffic: %v", err)
		}
	}
	return ib
}

// The directory flag stays true after an account expires or spends its quota, so
// enabling on the flag alone undid the traffic job's disable on every sync.
func TestLdapEnableLeavesDepletedClientsOff(t *testing.T) {
	ib := ldapDisabledClientsInbound(t, []xray.ClientTraffic{
		{Email: "expired@ldap", ExpiryTime: time.Now().Add(-time.Minute).UnixMilli()},
		{Email: "spent@ldap", Total: 100, Up: 60, Down: 40},
		{Email: "paused@ldap", Total: 100, Up: 1, ExpiryTime: time.Now().Add(time.Hour).UnixMilli()},
		{Email: "unlimited@ldap", Up: 1 << 40},
	})

	NewLdapSyncJob().batchSetEnable([]string{"expired@ldap", "spent@ldap", "paused@ldap", "unlimited@ldap"}, true)

	want := map[string]bool{"expired@ldap": false, "spent@ldap": false, "paused@ldap": true, "unlimited@ldap": true}
	for email, enabled := range inboundClientEnables(t, ib.Id) {
		if enabled != want[email] {
			t.Errorf("client %s enabled = %v after the LDAP enable, want %v", email, enabled, want[email])
		}
	}
}

func assertLDAPDurableMembership(t *testing.T, inboundID int, want []string) {
	t.Helper()
	assertLDAPInboundEmails(t, inboundID, want)

	db := database.GetDB()
	sortedWant := slices.Clone(want)
	slices.Sort(sortedWant)

	var linked []string
	if err := db.Table("client_inbounds ci").
		Select("c.email").
		Joins("JOIN clients c ON c.id = ci.client_id").
		Where("ci.inbound_id = ?", inboundID).
		Pluck("c.email", &linked).Error; err != nil {
		t.Fatalf("load client_inbounds: %v", err)
	}
	slices.Sort(linked)
	if !slices.Equal(linked, sortedWant) {
		t.Fatalf("client_inbounds emails = %v, want %v", linked, sortedWant)
	}

	var records []string
	if err := db.Model(&model.ClientRecord{}).Pluck("email", &records).Error; err != nil {
		t.Fatalf("load clients: %v", err)
	}
	slices.Sort(records)
	if !slices.Equal(records, sortedWant) {
		t.Fatalf("client_records emails = %v, want %v", records, sortedWant)
	}

	var traffics []string
	if err := db.Model(&xray.ClientTraffic{}).Pluck("email", &traffics).Error; err != nil {
		t.Fatalf("load client_traffics: %v", err)
	}
	slices.Sort(traffics)
	if !slices.Equal(traffics, sortedWant) {
		t.Fatalf("client_traffics emails = %v, want %v", traffics, sortedWant)
	}
}

func TestLdapSyncJobRunDoesNotPanicOnMalformedSetting(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		value string
	}{
		{name: "invalid ldapPort", key: "ldapPort", value: "not-a-port"},
		{name: "invalid ldapDefaultTotalGB", key: "ldapDefaultTotalGB", value: "not-an-int"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, dir, inbound, all := ldapBaselineFixture(t)
			// Stage a pending auto-create so a malformed sync setting proves the tick
			// aborts before mutating any clients.
			ldapSetSetting(t, "ldapAutoCreate", "true")
			dir.setUsers(append(slices.Clone(all), "newuser@ldap"))
			ldapSetSetting(t, tc.key, tc.value)

			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("LdapSyncJob.Run panicked on malformed %s=%q: %v", tc.key, tc.value, r)
				}
			}()

			job.Run()

			assertLDAPDurableMembership(t, inbound.Id, all)
			for email, enabled := range inboundClientEnables(t, inbound.Id) {
				if !enabled {
					t.Errorf("client %s was disabled on aborted tick", email)
				}
			}
			if got := job.lastTrustedFlagCount.Load(); got != 0 {
				t.Fatalf("lastTrustedFlagCount = %d after aborted sync, want 0", got)
			}
		})
	}
}

func TestLdapSyncJobRunSkipsAutoDeleteOnMalformedFlagAndStillRevokes(t *testing.T) {
	t.Run("preserves established baseline and still revokes", func(t *testing.T) {
		job, dir, inbound, all := ldapBaselineFixture(t)
		job.Run()
		if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
			t.Fatalf("initial lastTrustedFlagCount = %d, want %d", got, len(all))
		}

		// Invert flags so present LDAP users are revoked, drop one user so auto-delete
		// would detach it if enabled, and corrupt ldapAutoDelete.
		ldapSetSetting(t, "ldapInvertFlag", "true")
		ldapSetSetting(t, "ldapAutoDelete", "not-a-bool")
		dir.setUsers(all[:9])

		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("LdapSyncJob.Run panicked on malformed ldapAutoDelete: %v", r)
			}
		}()

		job.Run()

		assertLDAPDurableMembership(t, inbound.Id, all)
		enables := inboundClientEnables(t, inbound.Id)
		for _, email := range all[:9] {
			if enables[email] {
				t.Errorf("revoked client %s remained enabled despite malformed ldapAutoDelete", email)
			}
		}
		if !enables[all[9]] {
			t.Errorf("absent client %s was unexpectedly disabled", all[9])
		}
		if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
			t.Fatalf("lastTrustedFlagCount = %d, want preserved baseline %d", got, len(all))
		}
	})

	t.Run("fresh job keeps zero baseline on malformed ldapAutoDelete", func(t *testing.T) {
		job, dir, inbound, all := ldapBaselineFixture(t)
		ldapSetSetting(t, "ldapAutoDelete", "not-a-bool")
		dir.setUsers(all[:9])

		job.Run()

		assertLDAPDurableMembership(t, inbound.Id, all)
		if got := job.lastTrustedFlagCount.Load(); got != 0 {
			t.Fatalf("fresh job lastTrustedFlagCount = %d, want 0", got)
		}
	})
}

func TestLdapAutoDeleteMalformedSettingPreservesBaselineAcrossRecovery(t *testing.T) {
	cases := []struct {
		name         string
		degradedSize int
		invertFlags  bool
	}{
		{name: "partial fetch while ldapAutoDelete malformed", degradedSize: 4, invertFlags: true},
		{name: "empty fetch while ldapAutoDelete malformed", degradedSize: 0, invertFlags: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, dir, inbound, all := ldapBaselineFixture(t)
			job.Run()
			if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
				t.Fatalf("initial baseline = %d, want %d", got, len(all))
			}

			ldapSetSetting(t, "ldapAutoDelete", "not-a-bool")
			if tc.invertFlags {
				ldapSetSetting(t, "ldapInvertFlag", "true")
			}
			var degraded []string
			if tc.degradedSize > 0 {
				degraded = all[:tc.degradedSize]
			}
			dir.setUsers(degraded)
			job.Run()

			assertLDAPDurableMembership(t, inbound.Id, all)
			if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
				t.Fatalf("baseline after malformed auto-delete tick = %d, want %d", got, len(all))
			}

			// Repair ldapAutoDelete to true while the directory is still incomplete:
			// the preserved baseline must continue refusing detachment on subsequent ticks.
			ldapSetSetting(t, "ldapAutoDelete", "true")
			job.Run()
			job.Run()

			assertLDAPDurableMembership(t, inbound.Id, all)
			if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
				t.Fatalf("baseline after recovery with incomplete directory = %d, want %d", got, len(all))
			}
			if tc.invertFlags {
				enables := inboundClientEnables(t, inbound.Id)
				for _, email := range degraded {
					if enables[email] {
						t.Errorf("revoked client %s remained enabled after recovery", email)
					}
				}
				for _, email := range all[tc.degradedSize:] {
					if !enables[email] {
						t.Errorf("absent client %s was unexpectedly disabled", email)
					}
				}
			}

			// Restoring the healthy directory resumes normal syncing.
			ldapSetSetting(t, "ldapInvertFlag", "false")
			dir.setUsers(all)
			job.Run()

			assertLDAPDurableMembership(t, inbound.Id, all)
			for email, enabled := range inboundClientEnables(t, inbound.Id) {
				if !enabled {
					t.Errorf("client %s was not re-enabled after healthy directory restore", email)
				}
			}
			if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
				t.Fatalf("baseline after healthy restore = %d, want %d", got, len(all))
			}
		})
	}

	t.Run("explicit false updates baseline and allows legitimate smaller population", func(t *testing.T) {
		job, dir, inbound, all := ldapBaselineFixture(t)
		job.Run()
		if got := job.lastTrustedFlagCount.Load(); got != int64(len(all)) {
			t.Fatalf("initial baseline = %d, want %d", got, len(all))
		}

		// Operator explicitly disables auto-delete to accept a smaller population (#6936).
		ldapSetSetting(t, "ldapAutoDelete", "false")
		dir.setUsers(all[:4])
		job.Run()

		assertLDAPDurableMembership(t, inbound.Id, all)
		if got := job.lastTrustedFlagCount.Load(); got != 4 {
			t.Fatalf("baseline after explicit ldapAutoDelete=false = %d, want 4", got)
		}

		ldapSetSetting(t, "ldapAutoDelete", "true")
		job.Run()

		assertLDAPInboundEmails(t, inbound.Id, all[:4])
		var linked []string
		if err := database.GetDB().Table("client_inbounds ci").
			Select("c.email").
			Joins("JOIN clients c ON c.id = ci.client_id").
			Where("ci.inbound_id = ?", inbound.Id).
			Pluck("c.email", &linked).Error; err != nil {
			t.Fatalf("load client_inbounds after detach: %v", err)
		}
		slices.Sort(linked)
		wantLinked := slices.Clone(all[:4])
		slices.Sort(wantLinked)
		if !slices.Equal(linked, wantLinked) {
			t.Fatalf("client_inbounds after legitimate detach = %v, want %v", linked, wantLinked)
		}
		if got := job.lastTrustedFlagCount.Load(); got != 4 {
			t.Fatalf("baseline after legitimate detach = %d, want 4", got)
		}
	})
}

func TestLdapSyncJobLoadSettingsFlagFieldFallback(t *testing.T) {
	t.Run("falls back to ldapVlessField when ldapFlagField is empty", func(t *testing.T) {
		initLdapJobDB(t)
		ldapSetSetting(t, "ldapFlagField", "")
		ldapSetSetting(t, "ldapVlessField", "legacy_flag")

		s, err := NewLdapSyncJob().loadSettings()
		if err != nil {
			t.Fatalf("loadSettings: %v", err)
		}
		if s.cfg.FlagField != "legacy_flag" {
			t.Fatalf("FlagField = %q, want %q", s.cfg.FlagField, "legacy_flag")
		}
	})

	t.Run("prefers ldapFlagField when set", func(t *testing.T) {
		initLdapJobDB(t)
		ldapSetSetting(t, "ldapFlagField", "vpn_enabled")
		ldapSetSetting(t, "ldapVlessField", "legacy_flag")

		s, err := NewLdapSyncJob().loadSettings()
		if err != nil {
			t.Fatalf("loadSettings: %v", err)
		}
		if s.cfg.FlagField != "vpn_enabled" {
			t.Fatalf("FlagField = %q, want %q", s.cfg.FlagField, "vpn_enabled")
		}
	})
}
