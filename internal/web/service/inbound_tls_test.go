package service

import (
	"bytes"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestValidateInboundTLSCertificates(t *testing.T) {
	tests := []struct {
		name           string
		streamSettings string
		wantErr        bool
	}{
		{"empty stream", "", false},
		{"whitespace stream", " \t\n", false},
		{"none ignores stale TLS settings", `{"security":"none","tlsSettings":{"certificates":[{}]}}`, false},
		{"reality needs no TLS certificate", `{"security":"reality","realitySettings":{}}`, false},
		{"missing TLS settings", `{"security":"tls"}`, true},
		{"uppercase TLS security", `{"security":"TLS","tlsSettings":{}}`, true},
		{"mixed-case TLS security", `{"security":"Tls","tlsSettings":{}}`, true},
		{"null TLS settings", `{"security":"tls","tlsSettings":null}`, true},
		{"missing certificates", `{"security":"tls","tlsSettings":{}}`, true},
		{"null certificates", `{"security":"tls","tlsSettings":{"certificates":null}}`, true},
		{"empty certificates", `{"security":"tls","tlsSettings":{"certificates":[]}}`, true},
		{"null certificate row", `{"security":"tls","tlsSettings":{"certificates":[null]}}`, true},
		{"empty default file fields", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"","keyFile":""}]}}`, true},
		{"empty default inline fields", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":[],"key":[]}]}}`, true},
		{"whitespace file fields", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":" \t","keyFile":" \n"}]}}`, true},
		{"whitespace inline certificate", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":[" ","\t"],"key":["private key"]}]}}`, true},
		{"whitespace inline key", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":["certificate"],"key":[" ","\n"]}]}}`, true},
		{"missing private key", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem"}]}}`, true},
		{"missing certificate", `{"security":"tls","tlsSettings":{"certificates":[{"keyFile":"/node/key.pem"}]}}`, true},
		{"verify only", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"verify","certificateFile":"/node/ca.pem"}]}}`, true},
		{"verify with private key still needs server certificate", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"verify","certificateFile":"/node/ca.pem","keyFile":"/node/key.pem"}]}}`, true},
		{"issue needs private key", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"issue","certificateFile":"/node/ca.pem"}]}}`, true},
		{"file credentials with default usage", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`, false},
		{"inline credentials", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":["certificate"],"key":["private key"]}]}}`, false},
		{"certificate file and inline key", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","key":["private key"]}]}}`, false},
		{"inline certificate and key file", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":["certificate"],"keyFile":"/node/key.pem"}]}}`, false},
		{"encipherment usage", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"encipherment","certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`, false},
		{"issue usage", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"issue","certificateFile":"/node/ca.pem","keyFile":"/node/ca-key.pem"}]}}`, false},
		{"unknown usage defaults to encipherment like Xray", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"custom","certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`, false},
		{"verify and server certificates", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"verify","certificateFile":"/node/ca.pem"},{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`, false},
		{"verify usage is case insensitive", `{"security":"tls","tlsSettings":{"certificates":[{"usage":"VERIFY","certificateFile":"/node/ca.pem"},{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`, false},
		{"empty extra certificate row", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"},{}]}}`, true},
		{"empty extra verify certificate", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"},{"usage":"verify"}]}}`, true},
		{"whitespace certificate file overrides inline content", `{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":" ","certificate":["certificate"],"key":["private key"]}]}}`, true},
		{"whitespace key file overrides inline content", `{"security":"tls","tlsSettings":{"certificates":[{"certificate":["certificate"],"keyFile":" ","key":["private key"]}]}}`, true},
		{"malformed stream", `{"security":"tls"`, true},
		{"malformed TLS settings", `{"security":"tls","tlsSettings":"invalid"}`, true},
		{"malformed certificate list", `{"security":"tls","tlsSettings":{"certificates":{}}}`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateInboundTLSCertificates(tt.streamSettings, false)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateInboundTLSCertificates() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateInboundTLSCertificatesIdentifiesIncompleteRow(t *testing.T) {
	err := validateInboundTLSCertificates(`{"security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"},{"certificateFile":"/node/other.pem"}]}}`, false)
	if err == nil || !strings.Contains(err.Error(), "TLS certificate 2") || !strings.Contains(err.Error(), "private key") {
		t.Fatalf("expected actionable error for the second certificate's private key, got %v", err)
	}
}

func TestAddInboundRejectsMissingTLSCertificates(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	fake := &fakeNodeRuntime{}
	mgr.SetLocalRuntimeOverride(fake)

	inbound := &model.Inbound{
		Tag:            "tls-missing-44310",
		Enable:         true,
		Listen:         "0.0.0.0",
		Port:           44310,
		Protocol:       model.VLESS,
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"","keyFile":""}]}}`,
		Settings:       `{"clients":[]}`,
	}
	_, needRestart, err := (&InboundService{}).AddInbound(inbound)
	if err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("AddInbound: expected TLS validation error, got %v", err)
	}
	if needRestart {
		t.Fatal("AddInbound: rejected TLS configuration requested a restart")
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil {
		t.Fatalf("count inbounds: %v", err)
	}
	if count != 0 {
		t.Fatalf("AddInbound: rejected TLS configuration created %d rows", count)
	}
	if fake.addInbound.Load() != 0 || fake.updateInbound.Load() != 0 || fake.delInbound.Load() != 0 {
		t.Fatal("AddInbound: rejected TLS configuration reached the runtime")
	}
}

func TestUpdateInboundRejectsMissingTLSCertificates(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	fake := &fakeNodeRuntime{}
	mgr.SetLocalRuntimeOverride(fake)

	cert, key := writeTestCertificate(t)
	valid := fmt.Sprintf(`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`, cert, key)
	seedInboundConflict(t, "tls-existing-44311", "0.0.0.0", 44311, model.VLESS, valid, `{"clients":[]}`)
	var existing model.Inbound
	if err := database.GetDB().Where("tag = ?", "tls-existing-44311").First(&existing).Error; err != nil {
		t.Fatalf("load existing inbound: %v", err)
	}
	update := existing
	update.Remark = "must not be saved"
	update.Enable = false // A stale form cannot turn off an enabled row.
	update.Port = 44312
	traffic := xray.ClientTraffic{InboundId: existing.Id, Email: "tls@example.test", Up: 123}
	if err := database.GetDB().Create(&traffic).Error; err != nil {
		t.Fatal(err)
	}
	update.StreamSettings = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem"}]}}`
	_, needRestart, err := (&InboundService{}).UpdateInbound(&update)
	if err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("UpdateInbound: expected TLS validation error, got %v", err)
	}
	if needRestart {
		t.Fatal("UpdateInbound: rejected TLS configuration requested a restart")
	}
	var reloaded model.Inbound
	if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
		t.Fatalf("reload existing inbound: %v", err)
	}
	if !reflect.DeepEqual(reloaded, existing) {
		t.Fatal("UpdateInbound: rejected TLS configuration changed the stored inbound")
	}
	var savedTraffic xray.ClientTraffic
	if err := database.GetDB().First(&savedTraffic, traffic.Id).Error; err != nil || !reflect.DeepEqual(traffic, savedTraffic) {
		t.Fatalf("rejected update changed client accounting: %v", err)
	}
	if fake.addInbound.Load() != 0 || fake.updateInbound.Load() != 0 || fake.delInbound.Load() != 0 {
		t.Fatal("UpdateInbound: rejected TLS configuration reached the runtime")
	}
}

// A disabled inbound may be edited while its TLS setup is incomplete.
func TestUpdateInboundAllowsDisabledTLSDrafts(t *testing.T) {
	const legacyStream = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"","keyFile":"","certificate":[],"key":[]}]}}`

	tests := []struct {
		name           string
		streamSettings string
	}{
		{"remark-only edit resends the stored block", legacyStream},
		{"form re-encodes the same block", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"key":[],"certificate":[],"keyFile":"","certificateFile":""}]}}`},
		{"a partial fix to the stored credentials is tolerated", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem"}]}}`},
		{"file paths can be set before the files are installed", `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"/node/cert.pem","keyFile":"/node/key.pem"}]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupConflictDB(t)
			mgr := useTestRuntimeManager(t)
			mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})

			seedInboundConflict(t, "tls-legacy-44321", "0.0.0.0", 44321, model.VLESS, legacyStream, `{"clients":[]}`)
			var existing model.Inbound
			if err := database.GetDB().Where("tag = ?", "tls-legacy-44321").First(&existing).Error; err != nil {
				t.Fatalf("load legacy inbound: %v", err)
			}

			if err := database.GetDB().Model(&existing).Update("enable", false).Error; err != nil {
				t.Fatal(err)
			}
			update := existing
			update.Remark = "renamed"
			update.Enable = true // The browser may still show the old enabled state.
			update.StreamSettings = tt.streamSettings
			if _, _, err := (&InboundService{}).UpdateInbound(&update); err != nil {
				t.Fatalf("UpdateInbound: %v", err)
			}
			var reloaded model.Inbound
			if err := database.GetDB().First(&reloaded, existing.Id).Error; err != nil {
				t.Fatalf("reload inbound: %v", err)
			}
			if reloaded.Enable {
				t.Fatal("the form changed the stored enable flag")
			}
			if reloaded.Remark != "renamed" {
				t.Fatalf("UpdateInbound: remark = %q, want %q", reloaded.Remark, "renamed")
			}
		})
	}
}

func TestUpdateInboundRejectsConcurrentActivationAfterRead(t *testing.T) {
	setupConflictDB(t)
	fake := &fakeNodeRuntime{}
	useTestRuntimeManager(t).SetLocalRuntimeOverride(fake)
	db := database.GetDB()
	svc := &InboundService{}
	ib := model.Inbound{
		Tag: "activating", Port: 44322, Protocol: model.VLESS,
		Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`,
	}
	if err := db.Create(&ib).Error; err != nil {
		t.Fatal(err)
	}

	// Activate after GetInbound has read the disabled row, before the edit's writer turn.
	query := db.Callback().Query()
	activated := false
	const barrier = "test:activate_after_inbound_read"
	if err := query.After("gorm:query").Register(barrier, func(tx *gorm.DB) {
		if activated || tx.Statement.Table != "inbounds" || tx.RowsAffected != 1 {
			return
		}
		activated = true
		if _, err := svc.SetInboundEnable(ib.Id, true); err != nil {
			t.Errorf("activate inbound at barrier: %v", err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(barrier) })

	update := ib
	update.Remark = "must not be saved"
	update.StreamSettings = `{"network":"tcp","security":"tls"}`
	if _, restart, err := svc.UpdateInbound(&update); err == nil || !strings.Contains(err.Error(), "enable state changed") || restart {
		t.Fatalf("concurrent update: restart=%t, err=%v", restart, err)
	}
	var saved model.Inbound
	if err := db.First(&saved, ib.Id).Error; err != nil || !activated || !saved.Enable ||
		saved.StreamSettings != ib.StreamSettings || saved.Remark != ib.Remark {
		t.Fatalf("edit did not preserve the concurrently activated inbound: %+v (%v)", saved, err)
	}
	if fake.addInbound.Load() != 1 || fake.delInbound.Load() != 1 || fake.updateInbound.Load() != 0 {
		t.Fatal("the rejected edit reached the runtime")
	}
}

// A push names any path on this host, and xray-core reads it whole in the panel process
// (a device never ends, /dev/zero never stops growing), so it is refused before storing.
func TestAddInboundRefusesACertificatePathThatIsNoRegularFile(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	fake := &fakeNodeRuntime{}
	mgr.SetLocalRuntimeOverride(fake)

	dir := filepath.ToSlash(t.TempDir())
	inbound := &model.Inbound{
		Tag:            "tls-device-44311",
		Enable:         true,
		Listen:         "0.0.0.0",
		Port:           44311,
		Protocol:       model.VLESS,
		StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"` + dir + `","KeyFile":"` + dir + `"}]}}`,
		Settings:       `{"clients":[]}`,
	}
	_, _, err := (&InboundService{FromNodeSync: true}).AddInbound(inbound)
	if err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("AddInbound = %v, want the certificate path refused", err)
	}
	var count int64
	if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("refused push stored %d row(s) (%v)", count, err)
	}
	if fake.addInbound.Load() != 0 {
		t.Fatal("refused push reached the runtime")
	}
}

// A node-sync token or the master's certificate pushes inbounds into this node's core,
// which runs as root: a push must not reach this host's files, sockets or own services.
func TestAddInboundRefusesPushedFieldsThatReachThisHost(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})
	push := &InboundService{FromNodeSync: true}
	vless := func(settings, stream string) *model.Inbound {
		return &model.Inbound{Enable: true, Port: 44401, Protocol: model.VLESS, Settings: settings, StreamSettings: stream}
	}
	// With TLS in place nothing but the push guard is left to refuse it.
	certificate, key := writeTestCertificate(t)
	hysteriaTLS := `"network":"hysteria","security":"tls","tlsSettings":{"certificates":[{"certificateFile":` +
		strconv.Quote(certificate) + `,"keyFile":` + strconv.Quote(key) + `}]}`
	for name, ib := range map[string]*model.Inbound{
		"file masquerade behind a repeated key": {
			Enable: true, Port: 44401, Protocol: model.Hysteria, Settings: `{"clients":[]}`,
			StreamSettings: `{` + hysteriaTLS + `,"HysteriaSettings":{"masquerade":{"Type":"FILE","dir":"/"}},"hysteriaSettings":{"masquerade":{"type":"404"}}}`,
		},
		"masterKeyLog":               vless(`{"clients":[]}`, `{"network":"tcp","security":"tls","tlsSettings":{"masterKeyLog":"/root/.ssh/authorized_keys"}}`),
		"tun inbound":                {Enable: true, Port: 44401, Protocol: model.Protocol("tun"), Settings: `{}`},
		"fallback to the core API":   vless(`{"clients":[],"fallbacks":[{"dest":62789}]}`, `{"network":"tcp"}`),
		"REALITY target on loopback": vless(`{"clients":[]}`, `{"network":"tcp","security":"reality","realitySettings":{"target":"127.0.0.1:2053"}}`),
		"local xdrive storage":       vless(`{"clients":[]}`, `{"network":"xdrive","xdriveSettings":{"service":"local","remoteFolder":"/etc/x-ui"}}`),
	} {
		if _, _, err := push.AddInbound(ib); err == nil {
			t.Errorf("%s: pushed inbound accepted", name)
		}
	}
	public := vless(`{"clients":[]}`, `{"network":"tcp","security":"reality","realitySettings":{"target":"www.example.com:443"}}`)
	if _, _, err := push.AddInbound(public); err != nil && strings.Contains(err.Error(), "pushed") {
		t.Errorf("public REALITY target: refused: %v", err)
	}
	s3 := xdriveInbound(44404, `{"service":"s3","remoteFolder":"x","secrets":["AKID","SECRET"],"s3":{"endpoint":"http://127.0.0.1:2053","region":"r","bucket":"b"}}`)
	if _, _, err := push.AddInbound(s3); err == nil || !strings.Contains(err.Error(), "may not set xdrive service") {
		t.Fatalf("pushed S3 storage on this host's own port = %v, want refused by the push guard", err)
	}
	if _, _, err := (&InboundService{}).AddInbound(&model.Inbound{Enable: true, Listen: "env:XUI_DB_DSN", Port: 44403, Protocol: model.VLESS, Settings: `{"clients":[]}`}); err == nil || !strings.Contains(err.Error(), "env:") {
		t.Fatalf("env: listen = %v, want refused for every caller", err)
	}
}

// What this node's own admin configured stays pushable: the master echoes the stored row
// back, and refusing it would stop that inbound syncing at all.
func TestUpdateInboundKeepsAHostReachTheNodeAlreadyStores(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})
	certificate, key := writeTestCertificate(t)
	masquerade := func(url string) string {
		return `{"network":"hysteria","security":"tls","tlsSettings":{"certificates":[{"certificateFile":` + strconv.Quote(certificate) +
			`,"keyFile":` + strconv.Quote(key) + `}]},"hysteriaSettings":{"masquerade":{"type":"proxy","url":` + strconv.Quote(url) + `}}}`
	}
	stream := masquerade("https://news.example.com")
	stored, _, err := (&InboundService{}).AddInbound(&model.Inbound{Tag: "hy", Enable: true, Port: 44410, Protocol: model.Hysteria, Settings: `{"clients":[]}`, StreamSettings: stream})
	if err != nil {
		t.Fatalf("admin add: %v", err)
	}
	push := &InboundService{FromNodeSync: true}
	echo := *stored
	if _, _, err := push.UpdateInbound(&echo); err != nil {
		t.Fatalf("pushing back the stored row: %v", err)
	}
	changed := *stored
	changed.StreamSettings = masquerade("http://127.0.0.1:2053")
	if _, _, err := push.UpdateInbound(&changed); err == nil {
		t.Fatal("a push moved the masquerade proxy to the panel's own port")
	}
}

// In a chain the inbound runs on a server further down, and its fallbacks lead to its neighbours there.
func TestPushedFallbackLeadsToTheServerOfTheInbound(t *testing.T) {
	setupConflictDB(t)
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})
	db := database.GetDB()
	below := &model.Node{Name: "below", Address: "192.0.2.1", Port: 2053, Enable: true, Status: "online", Guid: "below-guid"}
	if err := db.Create(below).Error; err != nil {
		t.Fatal(err)
	}
	mgr.SetRuntimeOverride(below.Id, &fakeNodeRuntime{})
	row := func(tag string, port int, nodeID *int, origin string) *model.Inbound {
		ib := &model.Inbound{
			UserId: 1, Tag: tag, Enable: true, Port: port, Protocol: model.VLESS, NodeID: nodeID, OriginNodeGuid: origin,
			Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: `{"network":"tcp","security":"none"}`,
		}
		if err := db.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
		return ib
	}
	host := row("host", 44420, &below.Id, "below-guid")
	row("site", 44421, &below.Id, "below-guid")
	row("further-down", 44422, &below.Id, "third-guid")
	row("here", 44423, nil, "")
	if err := db.Model(row("off", 44424, &below.Id, "below-guid")).Update("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	for port, accepted := range map[int]bool{44421: true, 44422: false, 44423: false, 44424: false} {
		pushed := *host
		pushed.NodeID = nil
		pushed.Settings = fmt.Sprintf(`{"clients":[],"decryption":"none","fallbacks":[{"dest":"127.0.0.1:%d"}]}`, port)
		_, _, err := (&InboundService{FromNodeSync: true}).UpdateInbound(&pushed)
		if refused := err != nil && strings.Contains(err.Error(), "may not set fallback dest"); refused == accepted || accepted && err != nil {
			t.Errorf("a fallback to port %d: %v, want accepted=%t", port, err, accepted)
		}
	}
}

func TestHostingInboundTLSCredentials(t *testing.T) {
	certFile, keyFile := writeTestCertificate(t)
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	_, otherKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherDER, err := x509.MarshalPKCS8PrivateKey(otherKey)
	if err != nil {
		t.Fatal(err)
	}
	otherPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: otherDER})
	dir := filepath.Dir(certFile)
	t.Setenv("XRAY_LOCATION_CERT", dir)
	for _, tc := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{"file pair", map[string]any{"certificateFile": certFile, "keyFile": keyFile}, ""},
		{"relative file pair", map[string]any{"certificateFile": filepath.Base(certFile), "keyFile": filepath.Base(keyFile)}, ""},
		{"inline pair", map[string]any{"certificate": []string{string(certPEM)}, "key": []string{string(keyPEM)}}, ""},
		{"file wins over inline", map[string]any{"certificateFile": filepath.Join(dir, "private-marker"), "certificate": []string{string(certPEM)}, "keyFile": keyFile}, "certificateFile: file is missing"},
		{"invalid certificate", map[string]any{"certificate": []string{"private-marker"}, "keyFile": keyFile}, "certificate has invalid PEM"},
		{"mismatched key", map[string]any{"certificateFile": certFile, "key": []string{string(otherPEM)}}, "does not match"},
		{"invalid key", map[string]any{"certificateFile": certFile, "key": []string{"private-marker"}}, "private key is invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"security": "tls", "tlsSettings": map[string]any{"certificates": []map[string]any{tc.fields}}})
			if err != nil {
				t.Fatal(err)
			}
			err = validateInboundTLSCertificates(string(raw), true)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private-marker")) {
				t.Fatalf("validate = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMasterRejectsOversizedInlineTLSBeforeStorage(t *testing.T) {
	setupConflictDB(t)
	db := database.GetDB()
	node := model.Node{Name: "tls-node", Enable: true, Status: "offline"}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	const originalStream = `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"node.pem","keyFile":"node.key"}]}}`
	stored := model.Inbound{
		NodeID: &node.Id, Protocol: model.VLESS, Enable: true, Port: 44325,
		Tag: "node-tls", Settings: `{"clients":[]}`, StreamSettings: originalStream,
	}
	if err := db.Create(&stored).Error; err != nil {
		t.Fatal(err)
	}

	svc := &InboundService{}
	for _, field := range []string{"certificate", "key"} {
		t.Run(field, func(t *testing.T) {
			stream := fmt.Sprintf(`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"node.pem","keyFile":"node.key",%q:[%q]}]}}`,
				field, "private-marker"+strings.Repeat("x", 1<<20))
			candidate := stored
			candidate.StreamSettings = stream
			checkSizeError := func(err error, restart bool) {
				t.Helper()
				if restart || err == nil || !strings.Contains(err.Error(), field+": inline TLS credential exceeds the size limit") ||
					strings.Contains(err.Error(), "private-marker") {
					t.Fatalf("expected safe %s size error, restart=%t, err=%v", field, restart, err)
				}
			}
			update := candidate
			_, restart, err := svc.UpdateInbound(&update)
			checkSizeError(err, restart)
			candidate.Port++
			_, restart, err = svc.AddInbound(&candidate)
			checkSizeError(err, restart)
			var rows []model.Inbound
			if err := db.Find(&rows).Error; err != nil || len(rows) != 1 ||
				rows[0].Id != stored.Id || rows[0].StreamSettings != originalStream {
				t.Fatalf("oversized credential changed stored config: rows=%d, err=%v", len(rows), err)
			}
		})
	}
}

func TestEnabledTLSInboundRejectsMissingHostFilesBeforeStorage(t *testing.T) {
	for _, push := range []bool{false, true} {
		name := "local"
		if push {
			name = "node push"
		}
		t.Run(name, func(t *testing.T) {
			setupConflictDB(t)
			fake := &fakeNodeRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(fake)
			svc := &InboundService{FromNodeSync: push}
			inbound := &model.Inbound{
				Enable: true, Port: 44315, Protocol: model.VLESS,
				Settings:       `{"clients":[],"decryption":"none"}`,
				StreamSettings: `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"nonexistent-private-marker.pem","keyFile":"nonexistent-key.pem"}]}}`,
			}
			_, restart, err := svc.AddInbound(inbound)
			if restart || err == nil || !strings.Contains(err.Error(), "file is missing on this host") || strings.Contains(err.Error(), "private-marker") {
				t.Fatalf("push=%t: rejected add restart=%t, err=%v", push, restart, err)
			}
			var count int64
			if err := database.GetDB().Model(&model.Inbound{}).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("rejected add stored %d inbounds: %v", count, err)
			}
			inbound.Enable = false
			saved, _, err := svc.AddInbound(inbound)
			if err != nil {
				t.Fatalf("disabled draft: %v", err)
			}
			if restart, err := svc.SetInboundEnable(saved.Id, true); err == nil || restart {
				t.Fatalf("activating invalid draft: restart=%t, err=%v", restart, err)
			}
			saved.Enable = true
			if _, restart, err := svc.UpdateInbound(saved); (err != nil) != push || restart {
				t.Fatalf("editing draft with enable=true (push=%t): restart=%t, err=%v", push, restart, err)
			}
			persisted, err := svc.GetInbound(saved.Id)
			if err != nil || persisted.Enable || fake.addInbound.Load() != 0 {
				t.Fatalf("unexpected runtime activation or enabled state, err=%v", err)
			}
		})
	}
}

func TestRejectedInboundTLSKeepsRealXrayServing(t *testing.T) {
	setupConflictDB(t)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	process, _ := startBalancerTestXray(t, balancerTestConfig{outbounds: allBalancerTestOutbounds})
	svc := &InboundService{FromNodeSync: true}
	stream := `{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":"absent.crt","keyFile":"absent.key"}]}}`
	inbound := &model.Inbound{
		Enable: true, Port: freeLoopbackPort(t), Listen: "127.0.0.1", Protocol: model.VLESS,
		Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: stream,
	}
	if _, restart, err := svc.AddInbound(inbound); err == nil || restart {
		t.Fatalf("bad push: restart=%t, err=%v", restart, err)
	}
	// Also exercise the restart guard with a row restored from an older panel.
	candidate := *process.GetConfig()
	candidate.InboundConfigs = append(append([]xray.InboundConfig(nil), candidate.InboundConfigs...), xray.InboundConfig{
		Port: inbound.Port, Tag: "invalid-tls", Protocol: string(inbound.Protocol), Listen: mustJSON(t, inbound.Listen),
		Settings: []byte(inbound.Settings), StreamSettings: []byte(stream),
	})
	t.Cleanup(func() { xrayState.setMismatchCause("") })
	err := (&XrayService{}).restartXrayFromLocked(true, XrayOriginWatchdog, XrayOriginWatchdog, false, 0, &candidate)
	if err == nil || !strings.Contains(err.Error(), "file is missing") || currentXrayProcess() != process || !process.IsRunning() {
		t.Fatalf("bad runtime config was not refused while preserving the running core: %v", err)
	}
	if _, err := liveBalancerInfo(process, "b1"); err != nil {
		t.Fatalf("working Xray API was interrupted: %v", err)
	}
}

func TestInboundTLSHotReplacementUsesPreparedCredentials(t *testing.T) {
	setupConflictDB(t)
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	_, apiPort := startBalancerTestXray(t, balancerTestConfig{outbounds: allBalancerTestOutbounds})
	api := &xray.XrayAPI{}
	if err := api.Init(apiPort); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(api.Close)

	port := freeLoopbackPort(t)
	const tag = "tls-listener"
	inbound := func(cert, key string) []byte {
		t.Helper()
		stream := fmt.Sprintf(`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`, cert, key)
		config := (&model.Inbound{
			Enable: true, Port: port, Tag: tag, Protocol: model.VLESS, Listen: "127.0.0.1",
			Settings: `{"clients":[],"decryption":"none"}`, StreamSettings: stream,
		}).GenXrayInboundConfig()
		return mustJSON(t, config)
	}
	checkListener := func(certFile string) {
		t.Helper()
		pemBytes, err := os.ReadFile(certFile)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		block, _ := pem.Decode(pemBytes)
		if block == nil || !roots.AppendCertsFromPEM(pemBytes) {
			t.Fatal("cannot load test certificate")
		}
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp",
			fmt.Sprintf("127.0.0.1:%d", port), &tls.Config{RootCAs: roots, ServerName: "golden-fixture.test"})
		if err != nil {
			t.Fatalf("TLS listener unavailable: %v", err)
		}
		defer conn.Close()
		if !bytes.Equal(conn.ConnectionState().PeerCertificates[0].Raw, block.Bytes) {
			t.Fatal("listener did not present the expected certificate")
		}
	}

	oldCert, oldKey := writeTestCertificate(t)
	if err := api.AddInbound(inbound(oldCert, oldKey)); err != nil {
		t.Fatal(err)
	}
	checkListener(oldCert)
	newCert, newKey := writeTestCertificate(t)
	bad := &xray.HotDiff{RemovedInboundTags: []string{tag}, AddedInbounds: []xray.InboundAddition{{Inbound: &xray.InboundConfig{Tag: tag}, JSON: inbound(newCert, oldKey)}}}
	if failure := applyXrayHotDiff(api, bad); failure.step != "prepare_inbound" || failure.err == nil {
		t.Fatalf("expected mismatched pair to fail before removal, got %+v", failure)
	}
	checkListener(oldCert)

	// Cross the file-removal barrier after the new handler is fully prepared.
	add, err := xray.PrepareAddInbound(inbound(newCert, newKey))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(newKey); err != nil {
		t.Fatal(err)
	}
	if err := api.DelInbound(tag); err != nil {
		t.Fatal(err)
	}
	if err := add(api); err != nil {
		t.Fatal(err)
	}
	checkListener(newCert)
}
