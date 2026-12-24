package service

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// TestBuildRuntimeInboundForAPI_InjectsFallbacks is the #5963 regression: the
// runtime inbound sent to nodes never carried the inbound_fallbacks rows, so
// fallbacks configured on the master silently vanished from every node.
func TestBuildRuntimeInboundForAPI_InjectsFallbacks(t *testing.T) {
	setupBulkDB(t)
	svc := &InboundService{}
	db := database.GetDB()

	clients := []model.Client{
		{Email: "fb@x", ID: "11111111-1111-1111-1111-111111111111", Enable: true},
	}
	master := mkInbound(t, 30201, model.VLESS, clientsSettings(t, clients))
	master.StreamSettings = `{"network":"tcp","security":"tls","tlsSettings":{"serverName":"s"}}`
	if err := db.Save(master).Error; err != nil {
		t.Fatalf("save master stream: %v", err)
	}

	fb := model.InboundFallback{MasterId: master.Id, ChildId: 0, Dest: "8081", Alpn: "h2", Path: "/fb", Xver: 1}
	if err := db.Create(&fb).Error; err != nil {
		t.Fatalf("seed fallback: %v", err)
	}

	runtimeIb, err := svc.buildInboundForLocalRuntime(db, master)
	if err != nil {
		t.Fatalf("buildInboundForLocalRuntime: %v", err)
	}

	var settings map[string]any
	if err := json.Unmarshal([]byte(runtimeIb.Settings), &settings); err != nil {
		t.Fatalf("runtime settings not valid json: %v", err)
	}
	fallbacks, ok := settings["fallbacks"].([]any)
	if !ok || len(fallbacks) != 1 {
		t.Fatalf("runtime settings must carry the fallback, got: %s", runtimeIb.Settings)
	}
	if !strings.Contains(runtimeIb.Settings, `"dest"`) || !strings.Contains(runtimeIb.Settings, "8081") {
		t.Fatalf("fallback dest missing from runtime settings: %s", runtimeIb.Settings)
	}
}

// A non-fallback-capable inbound (ws transport) must stay untouched.
func TestBuildRuntimeInboundForAPI_NoFallbacksOnWsInbound(t *testing.T) {
	setupBulkDB(t)
	svc := &InboundService{}
	db := database.GetDB()

	clients := []model.Client{
		{Email: "ws@x", ID: "22222222-2222-2222-2222-222222222222", Enable: true},
	}
	ib := mkInbound(t, 30202, model.VLESS, clientsSettings(t, clients))
	ib.StreamSettings = `{"network":"ws","security":"none"}`
	if err := db.Save(ib).Error; err != nil {
		t.Fatalf("save stream: %v", err)
	}
	fb := model.InboundFallback{MasterId: ib.Id, Dest: "8082"}
	if err := db.Create(&fb).Error; err != nil {
		t.Fatalf("seed fallback: %v", err)
	}

	runtimeIb, err := svc.buildInboundForLocalRuntime(db, ib)
	if err != nil {
		t.Fatalf("buildInboundForLocalRuntime: %v", err)
	}
	if strings.Contains(runtimeIb.Settings, "fallbacks") {
		t.Fatalf("ws inbound must not receive fallbacks: %s", runtimeIb.Settings)
	}
}

// #6835: a child that accepts PROXY protocol must get a header from its fallback, whichever
// was saved first; an explicit dest or a chosen xver stays the operator's.
func TestBuildFallbacksJSON_DerivesXverFromTheChild(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	master := mkInbound(t, 30301, model.VLESS, `{"clients":[]}`)

	cases := []struct {
		name   string
		stream string
		dest   string
		xver   int
		want   any
	}{
		{"raw transport flag", `{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`, "", 0, float64(1)},
		{"sockopt flag", `{"network":"grpc","sockopt":{"acceptProxyProtocol":true}}`, "", 0, float64(1)},
		{"websocket flag", `{"network":"ws","wsSettings":{"acceptProxyProtocol":true}}`, "", 0, float64(1)},
		{"stale flag of another transport", `{"network":"grpc","tcpSettings":{"acceptProxyProtocol":true}}`, "", 0, nil},
		{"child without PROXY protocol", `{"network":"tcp"}`, "", 0, nil},
		{"explicit dest keeps the stored xver", `{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`, "127.0.0.1:9000", 0, nil},
		{"chosen xver 2 stays", `{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`, "", 2, float64(2)},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Where("master_id = ?", master.Id).Delete(&model.InboundFallback{}).Error; err != nil {
				t.Fatal(err)
			}
			child := mkInboundStream(t, 30310+i, model.VLESS, `{"clients":[]}`, tc.stream)
			fb := model.InboundFallback{MasterId: master.Id, ChildId: child.Id, Dest: tc.dest, Xver: tc.xver}
			if err := db.Create(&fb).Error; err != nil {
				t.Fatal(err)
			}
			got, err := (&FallbackService{}).BuildFallbacksJSON(db, master.Id)
			if err != nil || len(got) != 1 {
				t.Fatalf("BuildFallbacksJSON = %v, %v", got, err)
			}
			raw, _ := json.Marshal(got[0])
			var entry map[string]any
			_ = json.Unmarshal(raw, &entry)
			if entry["xver"] != tc.want {
				t.Fatalf("xver = %v, want %v (entry %s)", entry["xver"], tc.want, raw)
			}
		})
	}
}

func TestBuildFallbacksJSON_DerivesDestFromTheChildListen(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	master := mkInbound(t, 30351, model.VLESS, `{"clients":[]}`)

	for listen, want := range map[string]string{
		"/run/child.sock":      "/run/child.sock",
		"/run/child.sock,0666": "/run/child.sock",
		"@child":               "@child",
		"::1":                  "[::1]:30352",
		"[::1]":                "[::1]:30352",
		"10.0.0.5":             "10.0.0.5:30352",
		"0.0.0.0":              "127.0.0.1:30352",
	} {
		t.Run(listen, func(t *testing.T) {
			child := mkInbound(t, 30352, model.VLESS, `{"clients":[]}`)
			child.Listen = listen
			if err := db.Save(child).Error; err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { db.Delete(child) })
			service := &FallbackService{}
			if err := service.SetByMaster(tlsFallbackMaster(t, master), []FallbackInput{{ChildId: child.Id}}); err != nil {
				t.Fatalf("SetByMaster: %v", err)
			}
			got, err := service.BuildFallbacksJSON(db, master.Id)
			if err != nil || len(got) != 1 || got[0]["dest"] != want {
				t.Fatalf("BuildFallbacksJSON = %v, %v, want dest %q", got, err, want)
			}
		})
	}
}

// tlsFallbackMaster makes the inbound one that may carry fallbacks and returns its id.
func tlsFallbackMaster(t *testing.T, master *model.Inbound) int {
	t.Helper()
	master.StreamSettings = `{"network":"tcp","security":"tls"}`
	if err := database.GetDB().Save(master).Error; err != nil {
		t.Fatal(err)
	}
	return master.Id
}

// One row the core refuses keeps the whole config from starting, so the stored list has to survive.
func TestSetByMaster_RefusesWhatTheCoreRefuses(t *testing.T) {
	setupBulkDB(t)
	id := tlsFallbackMaster(t, mkInbound(t, 30361, model.Trojan, `{"clients":[]}`))
	service := &FallbackService{}
	if err := service.SetByMaster(id, []FallbackInput{{Dest: "127.0.0.1:8080", Path: "/ws", Xver: 2}}); err != nil {
		t.Fatalf("valid fallback: %v", err)
	}

	for name, tc := range map[string]struct {
		row  FallbackInput
		want string
	}{
		"path without a slash": {FallbackInput{Dest: "8080", Path: "GunService"}, `"path" must be empty or start with "/"`},
		"dest without a port":  {FallbackInput{Dest: "nginx"}, `valid value for every "dest"`},
		"PROXY protocol 3":     {FallbackInput{Dest: "8080", Xver: 3}, `"xver" only accepts 0, 1, 2`},
	} {
		t.Run(name, func(t *testing.T) {
			err := service.SetByMaster(id, []FallbackInput{{Dest: "80"}, tc.row})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("SetByMaster = %v, want %q", err, tc.want)
			}
			rows, err := service.GetByMaster(id)
			if err != nil || len(rows) != 1 || rows[0].Path != "/ws" {
				t.Fatalf("stored fallbacks = %+v, %v, want the previous list", rows, err)
			}
		})
	}
}

// The running master keeps the fallback it was built with, so turning PROXY protocol on in a
// linked child must rebuild the master too; an inbound no fallback derives from needs nothing.
func TestUpdateInbound_FallbackChildChangeRebuildsItsMaster(t *testing.T) {
	setupBulkDB(t)
	mgr := useTestRuntimeManager(t)
	mgr.SetLocalRuntimeOverride(&fakeNodeRuntime{})
	db := database.GetDB()
	master := mkInboundStream(t, 30401, model.VLESS, `{"clients":[]}`, `{"network":"tcp","security":"tls"}`)
	linked := mkInboundStream(t, 30402, model.VLESS, `{"clients":[]}`, `{"network":"tcp"}`)
	unlinked := mkInboundStream(t, 30403, model.VLESS, `{"clients":[]}`, `{"network":"tcp"}`)
	if err := db.Create(&model.InboundFallback{MasterId: master.Id, ChildId: linked.Id}).Error; err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		ib   *model.Inbound
		want bool
	}{{"linked child", linked, true}, {"unlinked inbound", unlinked, false}} {
		t.Run(tc.name, func(t *testing.T) {
			update := *tc.ib
			update.StreamSettings = `{"network":"tcp","tcpSettings":{"acceptProxyProtocol":true}}`
			_, needRestart, err := (&InboundService{}).UpdateInbound(&update)
			if err != nil {
				t.Fatalf("UpdateInbound: %v", err)
			}
			if needRestart != tc.want {
				t.Fatalf("needRestart = %v, want %v", needRestart, tc.want)
			}
		})
	}
}

func TestUpdateInboundClearsIncompatibleFallbacksAtomically(t *testing.T) {
	cert, key := writeTestCertificate(t)
	tlsStream := fmt.Sprintf(`{"network":"tcp","security":"tls","tlsSettings":{"certificates":[{"certificateFile":%q,"keyFile":%q}]}}`, cert, key)
	const plainStream = `{"network":"tcp","security":"none"}`
	activeDecryption := `{"clients":[],"decryption":"` + fallbackTestDecryption() + `"}`

	cases := []struct {
		name       string
		stream     string
		settings   string
		decryption bool
		conflict   bool
		failWrite  bool
		noOptIn    bool
		fromNode   bool
		noSeed     bool
		wantErr    string
		wantClear  bool
	}{
		{name: "port conflict keeps fallbacks", stream: plainStream, conflict: true, wantErr: "31102"},
		{name: "later write failure rolls back deletion", stream: plainStream, failWrite: true, wantErr: "reject inbound write"},
		{name: "TLS disabled", stream: plainStream, wantClear: true},
		{name: "TCP replaced", stream: `{"network":"ws","security":"none"}`, wantClear: true},
		{name: "VLESS decryption enabled", stream: tlsStream, decryption: true, wantClear: true},
		{name: "compatible inbound keeps fallbacks", stream: tlsStream},
		{name: "absent flag keeps fallbacks", stream: plainStream, noOptIn: true},
		{name: "node sync ignores the flag", stream: plainStream, fromNode: true},
		{name: "zero managed rows succeeds", stream: plainStream, noSeed: true},
		{name: "raw fallback still rejected", stream: tlsStream, settings: strings.TrimSuffix(activeDecryption, "}") + `,"fallbacks":[{"dest":8080}]}`, wantErr: "fallbacks cannot be used"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupBulkDB(t)
			rt := &fakeNodeRuntime{}
			useTestRuntimeManager(t).SetLocalRuntimeOverride(rt)
			db := database.GetDB()
			const settings = `{"clients":[],"decryption":"none"}`
			master := mkInboundStream(t, 31101, model.VLESS, settings, tlsStream)
			other := mkInboundStream(t, 31102, model.VLESS, settings, tlsStream)
			fallbackSvc := &FallbackService{}
			if !tc.noSeed {
				if err := fallbackSvc.SetByMaster(master.Id, []FallbackInput{{Dest: "8080"}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := fallbackSvc.SetByMaster(other.Id, []FallbackInput{{Dest: "8080"}}); err != nil {
				t.Fatal(err)
			}

			update := *master
			update.StreamSettings = tc.stream
			if tc.settings != "" {
				update.Settings = tc.settings
			} else if tc.decryption {
				update.Settings = activeDecryption
			}
			if tc.conflict {
				update.Port = other.Port
			}
			if tc.failWrite {
				// Fail the inbound write after the fallback DELETE has run.
				if err := db.Exec(`CREATE TRIGGER reject_inbound_write BEFORE UPDATE ON inbounds
					BEGIN SELECT RAISE(ABORT, 'reject inbound write'); END`).Error; err != nil {
					t.Fatal(err)
				}
			}

			svc := &InboundService{ClearIncompatibleFallbacks: !tc.noOptIn, FromNodeSync: tc.fromNode}
			saved, _, err := svc.UpdateInbound(&update)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("UpdateInbound error = %v, want %q", err, tc.wantErr)
			}

			var stored model.Inbound
			if err := db.First(&stored, master.Id).Error; err != nil {
				t.Fatal(err)
			}
			if stored.Enable != master.Enable {
				t.Fatalf("stored enable = %v, want %v", stored.Enable, master.Enable)
			}
			if tc.wantErr != "" {
				if stored.Port != master.Port || stored.StreamSettings != master.StreamSettings || stored.Settings != master.Settings {
					t.Fatalf("failed update changed stored inbound: %+v", stored)
				}
				if rt.addInbound.Load()+rt.delInbound.Load()+rt.updateInbound.Load() != 0 {
					t.Fatalf("failed update touched runtime: add=%d del=%d update=%d", rt.addInbound.Load(), rt.delInbound.Load(), rt.updateInbound.Load())
				}
			} else if stored.StreamSettings != saved.StreamSettings {
				t.Fatalf("unexpected saved inbound: %+v", stored)
			}

			rows, err := fallbackSvc.GetByMaster(master.Id)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantClear {
				if len(rows) != 0 {
					t.Fatalf("expected fallback deletion, got %+v", rows)
				}
				if rt.delInbound.Load() == 0 || rt.addInbound.Load() == 0 {
					t.Fatalf("successful removal did not rebuild: add=%d del=%d update=%d", rt.addInbound.Load(), rt.delInbound.Load(), rt.updateInbound.Load())
				}
				if rt.updateInbound.Load() != 0 {
					t.Fatalf("successful removal used a users-only apply: %d updates", rt.updateInbound.Load())
				}
				built, err := svc.buildInboundForLocalRuntime(db, &stored)
				if err != nil {
					t.Fatalf("build runtime inbound: %v", err)
				}
				if strings.Contains(built.Settings, `"fallbacks"`) {
					t.Fatalf("runtime payload still carries removed fallbacks: %s", built.Settings)
				}
			} else if tc.noSeed {
				if len(rows) != 0 {
					t.Fatalf("zero-row save created fallbacks: %+v", rows)
				}
			} else if len(rows) != 1 || rows[0].Dest != "8080" {
				t.Fatalf("expected original fallback, got %+v", rows)
			}
			otherRows, err := fallbackSvc.GetByMaster(other.Id)
			if err != nil || len(otherRows) != 1 || otherRows[0].Dest != "8080" {
				t.Fatalf("unrelated fallback changed: %+v, %v", otherRows, err)
			}
		})
	}
}

// A node-bound master still marks its node dirty after the atomic clear, and the
// pushed payload cannot carry the rows that no longer exist.
func TestUpdateInboundRemoteClearMarksNodeDirtyAndOmitsFallbacks(t *testing.T) {
	setupBulkDB(t)
	nodeID, _ := setupNodeRuntime(t)
	db := database.GetDB()
	master := mkInboundStream(t, 31103, model.VLESS, `{"clients":[],"decryption":"none"}`, `{"network":"tcp","security":"tls"}`)
	if err := db.Model(&model.Inbound{}).Where("id = ?", master.Id).Update("node_id", nodeID).Error; err != nil {
		t.Fatal(err)
	}
	master.NodeID = &nodeID
	if err := (&FallbackService{}).SetByMaster(master.Id, []FallbackInput{{Dest: "8080"}}); err != nil {
		t.Fatal(err)
	}
	update := *master
	update.StreamSettings = `{"network":"tcp","security":"none"}`
	_, _, err := (&InboundService{ClearIncompatibleFallbacks: true}).UpdateInbound(&update)
	if err != nil {
		t.Fatalf("UpdateInbound: %v", err)
	}
	rows, err := (&FallbackService{}).GetByMaster(master.Id)
	if err != nil || len(rows) != 0 {
		t.Fatalf("fallback rows after clear = %+v, %v", rows, err)
	}
	var node model.Node
	if err := db.First(&node, nodeID).Error; err != nil {
		t.Fatal(err)
	}
	if !node.ConfigDirty || node.ConfigDirtyAt == 0 {
		t.Fatalf("remote clear did not dirty the node: %+v", node)
	}
	var stored model.Inbound
	if err := db.First(&stored, master.Id).Error; err != nil {
		t.Fatal(err)
	}
	built, err := (&InboundService{}).buildInboundForNodePush(db, &stored)
	if err != nil {
		t.Fatalf("buildInboundForNodePush: %v", err)
	}
	if strings.Contains(built.Settings, `"fallbacks"`) {
		t.Fatalf("node payload carries cleared fallbacks: %s", built.Settings)
	}
}
