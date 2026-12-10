package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func isolateCheckpointDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("checkpoint_auth")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
}

func TestXrayCheckpointRoundTripAndIntegrity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	setupConflictDB(t)
	t.Setenv("XUI_BIN_FOLDER", t.TempDir())
	if err := os.WriteFile(xray.GetBinaryPath(), []byte(fakeXrayCore("26.10.21", true)), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	cfg := &xray.Config{
		DNSConfig: []byte(`{"servers":["1.1.1.1"]}`),
		InboundConfigs: []xray.InboundConfig{{
			Tag: "checkpoint", Port: 12345, Protocol: "vless",
			Settings: []byte(`{"clients":[{"email":"cp@x","id":"11111111-1111-4111-8111-111111111111"}],"decryption":"none"}`),
		}},
	}
	svc.saveXrayCheckpoint(cfg)
	loaded, err := svc.loadXrayCheckpoint()
	if err != nil || !sameCheckpointConfig(loaded, cfg) {
		t.Fatalf("checkpoint round trip = %v, %v", loaded, err)
	}
	path := xrayCheckpointPath()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.loadXrayCheckpoint(); !errors.Is(err, errXrayCheckpointCorrupt) {
		t.Fatalf("corrupt checkpoint error = %v", err)
	}

	svc.saveXrayCheckpoint(cfg)
	var file xrayCheckpointFile
	raw, _ = os.ReadFile(path)
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	file.PanelGuid = "another-panel"
	encoded, _ := json.Marshal(&file)
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.loadXrayCheckpoint(); !errors.Is(err, errXrayCheckpointForeign) {
		t.Fatalf("foreign checkpoint error = %v", err)
	}

	svc.saveXrayCheckpoint(cfg)
	changed := time.Now().Add(time.Minute)
	if err := os.Chtimes(xray.GetBinaryPath(), changed, changed); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.loadXrayCheckpoint(); !errors.Is(err, errXrayCheckpointForeign) {
		t.Fatalf("dependency change error = %v", err)
	}
}

func TestCheckpointDoesNotRestoreAcrossARequiredCutoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "cutoff@fixture")
	svc := &XrayService{}
	svc.saveXrayCheckpoint(first.GetConfig())
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}

	lock.Lock()
	err := svc.restartXrayFromLocked(false, XrayOriginDatabaseRestore, "", true, 0, nil)
	lock.Unlock()
	if err == nil {
		t.Fatal("an invalid desired config did not report a build failure")
	}
	if currentXrayProcess() != nil && currentXrayProcess().IsRunning() {
		t.Fatal("a required session cutoff was bypassed by a checkpoint restore")
	}
}

func TestCheckpointRestoresPriorCoreWhenTheDesiredConfigCannotBuild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	_, first := setupDepletionCoreFixture(t, "checkpoint-restore@fixture")
	firstCfg := first.GetConfig()
	svc := &XrayService{}
	svc.saveXrayCheckpoint(firstCfg)
	if _, err := svc.loadXrayCheckpoint(); err != nil {
		t.Fatalf("checkpoint load before restore: %v", err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("an invalid desired config did not report a build failure")
	}
	restored := currentXrayProcess()
	if restored == first || restored == nil || !restored.IsRunning() || !sameCheckpointConfig(restored.GetConfig(), firstCfg) {
		t.Fatal("the checkpoint did not restore the last confirmed core")
	}

	// A second crash while the desired config is still invalid uses the same checkpoint.
	if err := restored.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("the second invalid build did not report a failure")
	}
	second := currentXrayProcess()
	if second == restored || second == nil || !second.IsRunning() || !sameCheckpointConfig(second.GetConfig(), firstCfg) {
		t.Fatal("the checkpoint was not reused after a second crash")
	}
}

func TestCheckpointRefusesCanonicalCredentialRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	const email = "checkpoint-rotate@fixture"
	inbound, first := setupDepletionCoreFixture(t, email)
	svc := &XrayService{}
	svc.saveXrayCheckpoint(first.GetConfig())
	// The canonical roster rotates while the inbound settings blob stays stale.
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
		Update("uuid", "99999999-9999-4999-8999-999999999999").Error; err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("an invalid desired config did not report a build failure")
	}
	if svc.IsXrayRunning() {
		t.Fatal("a checkpoint with a rotated canonical credential was restored")
	}
	if inbound.Tag == "" {
		t.Fatal("fixture inbound lost its tag")
	}
}

func TestCheckpointRefusesMovedNodeInbound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	inbound, first := setupDepletionCoreFixture(t, "checkpoint-moved@fixture")
	svc := &XrayService{}
	svc.saveXrayCheckpoint(first.GetConfig())
	nodeID := 1
	if err := database.GetDB().Model(&model.Inbound{}).Where("id = ?", inbound.Id).
		Update("node_id", nodeID).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("an invalid desired config did not report a build failure")
	}
	if svc.IsXrayRunning() {
		t.Fatal("a checkpoint revived an inbound now owned by a node")
	}
}

func TestCheckpointRefusesDisabledCanonicalMembership(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake core is a POSIX shell script")
	}
	const email = "checkpoint-disabled@fixture"
	_, first := setupDepletionCoreFixture(t, email)
	svc := &XrayService{}
	svc.saveXrayCheckpoint(first.GetConfig())
	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
		Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&SettingService{}).saveSetting("xrayTemplateConfig", `{"log":`); err != nil {
		t.Fatal(err)
	}
	if err := first.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartXray(false); err == nil {
		t.Fatal("an invalid desired config did not report a build failure")
	}
	if svc.IsXrayRunning() {
		t.Fatal("a checkpoint revived a disabled canonical membership")
	}
}

func TestCheckpointSidecarMetadataUsesCurrentRelayCredentials(t *testing.T) {
	stored := &xray.InboundConfig{
		Listen: []byte(`"127.0.0.1"`), Port: 31001, Protocol: "socks", Tag: "tuic-relay",
		Settings: []byte(`{"auth":"password","udp":true,"userLevel":0,"accounts":[{"user":"a@x","pass":"old"}]}`),
	}
	expected := &xray.InboundConfig{
		Listen: []byte(`"127.0.0.1"`), Port: 31001, Protocol: "socks", Tag: "tuic-relay",
		Settings:  []byte(`{"auth":"password","udp":true,"userLevel":0,"accounts":[{"user":"a@x","pass":"new"}]}`),
		TuicRelay: true, TuicInboundID: 7,
	}
	if err := mergeCheckpointSidecarHandler(stored, expected); err != nil {
		t.Fatalf("merge sidecar handler: %v", err)
	}
	if !stored.TuicRelay || stored.TuicInboundID != 7 || !bytes.Equal(stored.Settings, expected.Settings) {
		t.Fatal("checkpoint lost the TUIC relay metadata or kept a process-scoped password")
	}
	extra := *expected
	extra.Settings = []byte(`{"auth":"password","udp":true,"userLevel":0,"accounts":[{"user":"a@x","pass":"new"},{"user":"revoked@x","pass":"new"}]}`)
	if err := mergeCheckpointSidecarHandler(stored, &extra); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("stale relay roster error = %v", err)
	}
}

func newCheckpointAuthorizationFixture(t *testing.T, client model.Client) (*XrayService, *model.Inbound, *xray.Config) {
	t.Helper()
	isolateCheckpointDB(t)
	setupConflictDB(t)
	inbound := &model.Inbound{
		UserId: 1, Tag: "checkpoint-auth", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.VLESS, Settings: clientsSettings(t, []model.Client{client}),
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"checkpoint.test"}}`,
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); err != nil {
		t.Fatalf("baseline checkpoint authorization: %v", err)
	}
	return svc, inbound, cfg
}

func TestCheckpointAuthorizationRejectsMembershipAndTransportChanges(t *testing.T) {
	client := model.Client{Email: "checkpoint-change@fixture", Enable: true, ID: "11111111-1111-4111-8111-111111111111"}
	cases := []struct {
		name   string
		mutate func(*testing.T, *model.Inbound)
	}{
		{"detached canonical membership", func(t *testing.T, inbound *model.Inbound) {
			if err := database.GetDB().Where("inbound_id = ?", inbound.Id).Delete(&model.ClientInbound{}).Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"rotated canonical credential", func(t *testing.T, _ *model.Inbound) {
			if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", client.Email).
				Update("uuid", "99999999-9999-4999-8999-999999999999").Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"changed transport", func(t *testing.T, inbound *model.Inbound) {
			if err := database.GetDB().Model(inbound).Update("stream_settings", `{"network":"ws"}`).Error; err != nil {
				t.Fatal(err)
			}
		}},
		{"removed authenticated handler", func(t *testing.T, inbound *model.Inbound) {
			if err := database.GetDB().Delete(inbound).Error; err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, inbound, cfg := newCheckpointAuthorizationFixture(t, client)
			tc.mutate(t, inbound)
			if err := svc.checkpointAuthorized(database.GetDB(), cfg); !errors.Is(err, errXrayRecoveryStale) {
				t.Fatalf("checkpoint authorization error = %v, want stale", err)
			}
		})
	}
}

func TestCheckpointAuthorizationRejectsAChangedFallback(t *testing.T) {
	client := model.Client{Email: "checkpoint-fallback@fixture", Enable: true, ID: "11111111-1111-4111-8111-111111111111"}
	svc, inbound, cfg := newCheckpointAuthorizationFixture(t, client)
	if err := database.GetDB().Create(&model.InboundFallback{MasterId: inbound.Id, Dest: "8081"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("checkpoint authorization error = %v, want stale after a fallback change", err)
	}
}

func TestCheckpointPanelEgressMatchesTheStoredRoutingAuthority(t *testing.T) {
	isolateCheckpointDB(t)
	setupConflictDB(t)
	db := database.GetDB()
	if err := (&SettingService{}).saveSetting("panelOutbound", "direct"); err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{
		RouterConfig:    []byte(`{"rules":[]}`),
		OutboundConfigs: []byte(`[{"protocol":"freedom","tag":"direct"}]`),
		InboundConfigs:  []xray.InboundConfig{{Tag: "ordinary", Port: 12345, Protocol: "vless"}},
	}
	injectPanelEgress(cfg, "direct")
	stored := cfg.InboundConfigs[len(cfg.InboundConfigs)-1]
	ok, err := checkpointPanelEgressAuthorized(db, cfg, &stored)
	if err != nil || !ok {
		t.Fatalf("panel egress authorization = %v, %v", ok, err)
	}
	changedPort := stored
	changedPort.Port++
	if ok, err := checkpointPanelEgressAuthorized(db, cfg, &changedPort); err != nil || ok {
		t.Fatalf("changed panel egress port accepted: ok=%t err=%v", ok, err)
	}
	if err := (&SettingService{}).saveSetting("panelOutbound", "removed-target"); err != nil {
		t.Fatal(err)
	}
	if ok, err := checkpointPanelEgressAuthorized(db, cfg, &stored); err != nil || ok {
		t.Fatalf("removed panel egress target accepted: ok=%t err=%v", ok, err)
	}
}

func TestCheckpointAuthorizesAHandlerSharedByTwoInbounds(t *testing.T) {
	client := model.Client{Email: "checkpoint-shared@fixture", Enable: true, ID: "11111111-1111-4111-8111-111111111111"}
	isolateCheckpointDB(t)
	setupConflictDB(t)
	first := &model.Inbound{
		UserId: 1, Tag: "checkpoint-shared-one", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.VLESS, Settings: clientsSettings(t, []model.Client{client}), StreamSettings: `{"network":"tcp"}`,
	}
	second := &model.Inbound{
		UserId: 1, Tag: "checkpoint-shared-two", Port: freeLoopbackPort(t), Enable: true,
		Protocol: model.VLESS, Settings: clientsSettings(t, []model.Client{client}), StreamSettings: `{"network":"tcp"}`,
	}
	db := database.GetDB()
	if err := db.Create(first).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(second).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, first.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(nil, second.Id, []model.Client{client}); err != nil {
		t.Fatal(err)
	}
	svc := &XrayService{}
	cfg, err := svc.GetXrayConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(db, cfg); err != nil {
		t.Fatalf("shared-membership checkpoint authorization: %v", err)
	}
	if err := db.Where("inbound_id = ?", second.Id).Delete(&model.ClientInbound{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(db, cfg); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("checkpoint authorization error = %v, want stale after one shared link was removed", err)
	}
}

func TestCheckpointAuthorizesTuicRelayFromCanonicalMembership(t *testing.T) {
	isolateCheckpointDB(t)
	setupConflictDB(t)
	const email = "tuic-checkpoint@fixture"
	inbound := &model.Inbound{
		Tag: "tuic-checkpoint", Port: freeLoopbackPort(t), Enable: true, Protocol: model.TUIC,
		Settings: `{"certificate":"dummy-cert","private_key":"dummy-key","clients":[{"id":"a0000000-0000-0000-0000-000000000001","password":"p1","email":"` + email + `","enable":true}]}`,
	}
	created, _, err := (&InboundService{}).AddInbound(inbound)
	if err != nil {
		t.Fatal(err)
	}
	level, err := tuicRelayPolicyLevel(&xray.Config{})
	if err != nil {
		t.Fatal(err)
	}
	settings, err := tuic.SocksInboundSettings([]string{email}, "old-process-password", level)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &xray.Config{InboundConfigs: []xray.InboundConfig{{
		Listen: []byte(`"127.0.0.1"`), Port: tuic.SOCKSPortForInbound(created.Id), Protocol: "socks",
		Settings: settings, Sniffing: []byte(tuicEgressSniffingSettings), Tag: created.Tag,
	}}}
	svc := &XrayService{}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); err != nil {
		t.Fatalf("authorize TUIC relay checkpoint: %v", err)
	}
	if !cfg.InboundConfigs[0].TuicRelay || cfg.InboundConfigs[0].TuicInboundID != created.Id {
		t.Fatal("checkpoint restore lost the TUIC relay metadata")
	}
	if bytes.Contains(cfg.InboundConfigs[0].Settings, []byte("old-process-password")) {
		t.Fatal("checkpoint restore kept a process-scoped relay password")
	}

	if err := database.GetDB().Model(&model.ClientRecord{}).Where("email = ?", email).
		Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	if err := svc.checkpointAuthorized(database.GetDB(), cfg); !errors.Is(err, errXrayRecoveryStale) {
		t.Fatalf("disabled TUIC membership error = %v", err)
	}
}

// sameCheckpointConfig compares the semantic config, ignoring raw formatting.
func sameCheckpointConfig(left, right *xray.Config) bool {
	if left == nil || right == nil {
		return left == right
	}
	a, b := *left, *right
	a.InboundConfigs = append([]xray.InboundConfig(nil), a.InboundConfigs...)
	b.InboundConfigs = append([]xray.InboundConfig(nil), b.InboundConfigs...)
	normalizeCheckpointConfig(&a)
	normalizeCheckpointConfig(&b)
	leftJSON, leftErr := json.Marshal(&a)
	rightJSON, rightErr := json.Marshal(&b)
	return leftErr == nil && rightErr == nil && bytes.Equal(leftJSON, rightJSON)
}
