package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/crypto"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"google.golang.org/protobuf/proto"
)

// nodeUnderContract serves the production router as a node and records every
// request the node refused for auth or scope.
type nodeUnderContract struct {
	srv           *httptest.Server
	stripProtobuf atomic.Bool
	// oldMaster drops what the pushes of a build without named switches lack.
	oldMaster atomic.Bool
	mu        sync.Mutex
	refused   []string
}

func startContractNode(t *testing.T) *nodeUnderContract {
	t.Helper()
	dbDir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
	prevMgr := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(prevMgr) })

	previous := global.GetWebServer()
	s := NewServer(nil)
	s.cron = cron.New(cron.WithLocation(time.Local), cron.WithSeconds())
	global.SetWebServer(s)
	t.Cleanup(func() {
		s.cancel()
		global.SetWebServer(previous)
	})
	engine, err := s.initRouter()
	if err != nil {
		t.Fatalf("initRouter: %v", err)
	}
	n := &nodeUnderContract{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK, stripProtobuf: n.stripProtobuf.Load()}
		if n.oldMaster.Load() {
			r.Header.Del(wirecodec.NamesSwitchesHeader)
		}
		engine.ServeHTTP(rec, r)
		if rec.status == http.StatusUnauthorized || rec.status == http.StatusForbidden {
			n.mu.Lock()
			n.refused = append(n.refused, r.Method+" "+r.URL.Path+" -> "+strconv.Itoa(rec.status))
			n.mu.Unlock()
		}
	}))
	t.Cleanup(n.srv.Close)
	return n
}

type statusRecorder struct {
	http.ResponseWriter
	status        int
	stripProtobuf bool
	wroteHeader   bool
}

func (r *statusRecorder) stripCapsHeader() {
	if !r.stripProtobuf {
		return
	}
	if caps := r.Header().Get(wirecodec.CapsHeader); caps != "" {
		var kept []string
		for _, c := range strings.Split(caps, ",") {
			if strings.TrimSpace(c) != wirecodec.CapProtobuf {
				kept = append(kept, c)
			}
		}
		r.Header().Set(wirecodec.CapsHeader, strings.Join(kept, ","))
	}
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.wroteHeader = true
		r.stripCapsHeader()
	}
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
		r.stripCapsHeader()
	}
	return r.ResponseWriter.Write(p)
}

func (n *nodeUnderContract) takeRefused() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.refused
	n.refused = nil
	return out
}

func (n *nodeUnderContract) masterWithToken(t *testing.T, scope string) *runtime.Remote {
	t.Helper()
	token := "contract-" + scope
	if err := database.GetDB().Create(&model.ApiToken{
		Name: "master-" + scope, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: scope,
	}).Error; err != nil {
		t.Fatalf("seed %s token: %v", scope, err)
	}
	u, _ := url.Parse(n.srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return runtime.NewRemote(&model.Node{
		Id: 1, Name: "contract-node", Scheme: "http", Address: u.Hostname(), Port: port,
		BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
	}, nil)
}

func nodeRow(t *testing.T, tag string) (*model.Inbound, bool) {
	t.Helper()
	var ib model.Inbound
	err := database.GetDB().Where("tag = ?", tag).First(&ib).Error
	return &ib, err == nil
}

func nodeTraffic(t *testing.T, email string) int64 {
	t.Helper()
	var ct xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", email).First(&ct).Error; err != nil {
		t.Fatalf("client_traffics %s: %v", email, err)
	}
	return ct.Up + ct.Down
}

func seedNodeTraffic(t *testing.T, emails ...string) {
	t.Helper()
	for _, e := range emails {
		if err := database.GetDB().Model(&xray.ClientTraffic{}).Where("email = ?", e).
			Updates(map[string]any{"up": 100, "down": 200}).Error; err != nil {
			t.Fatalf("seed traffic %s: %v", e, err)
		}
	}
	if err := database.GetDB().Model(&model.Inbound{}).Where("tag = ?", contractTag).
		Updates(map[string]any{"up": 100, "down": 200}).Error; err != nil {
		t.Fatalf("seed inbound traffic: %v", err)
	}
}

const contractTag = "in-51001-tcp"

func TestRemoteInboundCatalogScopeAndProjection(t *testing.T) {
	cleanup, err := testpg.IsolatePackage("inbound_catalog")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	node := startContractNode(t)
	db := database.GetDB()
	var user model.User
	if err := db.Order("id ASC").First(&user).Error; err != nil {
		t.Fatal(err)
	}
	guid, err := (&service.SettingService{}).GetPanelGuid()
	if err != nil || guid == "" {
		t.Fatalf("panel guid = %q, %v", guid, err)
	}
	owned := masterInbound("owned", true, "private")
	owned.UserId, owned.Listen = user.Id, "127.0.0.1"
	other := masterInbound("different owner", true, "private-other")
	other.UserId, other.Port, other.Tag = user.Id+1, 51002, "in-51002-tcp"
	if err := db.Create([]*model.Inbound{owned, other}).Error; err != nil {
		t.Fatal(err)
	}
	var reads, wide atomic.Int32
	if err := db.Callback().Query().After("gorm:query").Register("test:catalog_projection", func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" {
			reads.Add(1)
			sql := tx.Statement.SQL.String()
			if strings.Contains(sql, "*") || strings.Contains(sql, "settings") {
				wide.Add(1)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{model.ApiScopeAdmin, model.ApiScopeNodeAdmin, model.ApiScopeNodeSync, model.ApiScopeMonitor} {
		t.Run(scope, func(t *testing.T) {
			node.masterWithToken(t, scope)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, node.srv.URL+"/panel/api/inbounds/catalog", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer contract-"+scope)
			resp, err := node.srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if scope == model.ApiScopeMonitor {
				if resp.StatusCode != http.StatusForbidden {
					t.Fatalf("monitor catalog status=%d, want forbidden", resp.StatusCode)
				}
				return
			}
			var envelope struct {
				Success bool
				Obj     []map[string]any
			}
			if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || !envelope.Success || len(envelope.Obj) != 1 {
				t.Fatalf("catalog status=%d envelope=%+v", resp.StatusCode, envelope)
			}
			got := envelope.Obj[0]
			if len(got) != 7 || got["originNodeGuid"] != guid || got["id"] != float64(owned.Id) || got["tag"] != owned.Tag ||
				got["remark"] != owned.Remark || got["listen"] != owned.Listen ||
				got["protocol"] != string(owned.Protocol) || got["port"] != float64(owned.Port) {
				t.Fatalf("unexpected catalog fields: %v", got)
			}
		})
	}
	if reads.Load() != 3 || wide.Load() != 0 {
		t.Fatalf("catalog queries = %d, wide queries = %d", reads.Load(), wide.Load())
	}
}

func masterInbound(remark string, enable bool, clients ...string) *model.Inbound {
	entries := make([]string, 0, len(clients))
	for i, email := range clients {
		entries = append(entries, `{"email":"`+email+`","enable":true,"subId":"s-`+email+
			`","id":"0b6d5c2e-7c1a-4f4e-9d3b-00000000000`+strconv.Itoa(i)+`"}`)
	}
	return &model.Inbound{
		Tag: contractTag, Remark: remark, Enable: enable, Port: 51001, Protocol: model.VLESS,
		Settings:       `{"clients":[` + strings.Join(entries, ",") + `],"decryption":"none"}`,
		StreamSettings: `{"network":"tcp","security":"none","tcpSettings":{"header":{"type":"none"}}}`,
		Sniffing:       `{}`,
	}
}

func nodeEmails(t *testing.T) []string {
	t.Helper()
	ib, ok := nodeRow(t, contractTag)
	if !ok {
		t.Fatal("node has no contract inbound")
	}
	clients, err := (&service.InboundService{}).GetClients(ib)
	if err != nil {
		t.Fatalf("parse node clients: %v", err)
	}
	emails := make([]string, 0, len(clients))
	for _, c := range clients {
		emails = append(emails, c.Email)
	}
	return emails
}

// TestMasterNodeContract sends every node call the master makes through the production
// router, once per enrollment scope; UpdatePanel is excluded from node-sync on purpose.
func TestMasterNodeContract(t *testing.T) {
	for _, tc := range []struct {
		name          string
		scope         string
		stripProtobuf bool
	}{
		{name: model.ApiScopeAdmin, scope: model.ApiScopeAdmin},
		{name: model.ApiScopeNodeSync, scope: model.ApiScopeNodeSync},
		{name: model.ApiScopeNodeSync + "_legacy_json", scope: model.ApiScopeNodeSync, stripProtobuf: true},
	} {
		scope := tc.scope
		t.Run(tc.name, func(t *testing.T) {
			// A temporary SQLite path is already isolated. PostgreSQL needs a
			// separate schema per scope, including move receipts and API tokens.
			cleanup, err := testpg.IsolatePackage("node_contract_" + tc.name)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(cleanup)
			node := startContractNode(t)
			node.stripProtobuf.Store(tc.stripProtobuf)
			master := node.masterWithToken(t, scope)
			ctx := context.Background()
			restarts := make(chan struct{}, 1)
			global.SetRestartHook(func() { restarts <- struct{}{} })
			t.Cleanup(func() { global.SetRestartHook(func() {}) })

			cells := []struct {
				name   string
				covers []string
				run    func() error
				check  func(t *testing.T)
			}{
				{"CheckPreserveClientTraffic reads the node's reset capability", []string{"CheckPreserveClientTraffic"}, func() error {
					return master.CheckPreserveClientTraffic(ctx)
				}, nil},
				{"CheckWireguardDevices reads the node's device capability", []string{"CheckWireguardDevices"}, func() error {
					return master.CheckWireguardDevices(ctx)
				}, nil},
				{"AddInbound creates the inbound with its clients", []string{"AddInbound"}, func() error {
					return master.AddInbound(ctx, masterInbound("added", true, "c0", "c1"))
				}, func(t *testing.T) {
					if got := nodeEmails(t); strings.Join(got, ",") != "c0,c1" {
						t.Fatalf("node clients = %v, want c0,c1", got)
					}
				}},
				{"UpdateInbound applies remark, clients and enable", []string{"UpdateInbound", "AddUser", "RemoveUser", "ReconcileInbound"}, func() error {
					ib := masterInbound("updated", false, "c0", "c1", "c2")
					if err := master.AddUser(ctx, ib, nil); err != nil {
						return err
					}
					if err := master.RemoveUser(ctx, ib, ""); err != nil {
						return err
					}
					row, _ := nodeRow(t, contractTag)
					if _, err := master.ReconcileInbound(ctx, ib, &runtime.RemoteInboundOption{Id: row.Id, Tag: row.Tag}); err != nil {
						return err
					}
					return master.UpdateInbound(ctx, ib, ib)
				}, func(t *testing.T) {
					ib, _ := nodeRow(t, contractTag)
					if ib.Remark != "updated" || ib.Enable {
						t.Fatalf("node remark=%q enable=%v, want updated/false", ib.Remark, ib.Enable)
					}
					if got := nodeEmails(t); strings.Join(got, ",") != "c0,c1,c2" {
						t.Fatalf("node clients = %v, want c0,c1,c2", got)
					}
				}},
				{"a refused push names the fallbacks that lead nowhere on the node", []string{"AddInbound"}, func() error {
					ib := masterInbound("falls back", true)
					ib.Tag, ib.Port = contractTag+"-host", ib.Port+9
					ib.Settings = `{"clients":[],"decryption":"none","fallbacks":[{"dest":"www.example.com:443"},{"dest":9},{"dest":"/run/none.sock"}]}`
					err := master.AddInbound(ctx, ib)
					if refused, _ := errors.AsType[wirecodec.RefusedFallbacks](err); !slices.Equal(refused, []string{"9", "/run/none.sock"}) {
						return fmt.Errorf("the refusal names %q: %w", []string(refused), err)
					}
					return nil
				}, nil},
				{"a push that names its changes leaves the rest, and the catalog tells of it", []string{"UpdateInbound", "ListInboundOptions", "CatalogConfigMark"}, func() error {
					mark := func() (model.ConfigMark, error) {
						_, err := master.ListInboundOptions(ctx)
						return master.CatalogConfigMark(), err
					}
					before, err := mark()
					if err != nil {
						return err
					}
					ib := masterInbound("not a change", false, "c0", "c1")
					ib.Total, ib.RosterScoped = 5, true
					if ib.NodeBase, err = runtime.NewInboundBase(ib, 0, nil); err != nil {
						return err
					}
					ib.ExpiryTime, ib.TrafficReset, ib.TrafficResetZone = 1893456000000, "daily", "Asia/Tehran"
					if err := master.UpdateInbound(ctx, ib, ib); err != nil {
						return err
					}
					if after, err := mark(); err != nil || before.Sequence == 0 || after.Sequence <= before.Sequence || before.Run == "" || after.Run != before.Run {
						return fmt.Errorf("config mark went from %+v to %+v (%w)", before, after, err)
					}
					return nil
				}, func(t *testing.T) {
					ib, _ := nodeRow(t, contractTag)
					if ib.Remark != "updated" || ib.Total != 0 || ib.ExpiryTime != 1893456000000 {
						t.Fatalf("node remark=%q total=%d expiry=%d, want only the expiry changed", ib.Remark, ib.Total, ib.ExpiryTime)
					}
					if ib.TrafficReset != "daily" || ib.TrafficResetZone != "Asia/Tehran" {
						t.Fatalf("node resets it %q in the zone %q", ib.TrafficReset, ib.TrafficResetZone)
					}
					if got := nodeEmails(t); strings.Join(got, ",") != "c0,c1,c2" {
						t.Fatalf("node clients = %v, want c0,c1,c2", got)
					}
				}},
				{"ReconcileInbound moves the node's inbound in place", []string{"ReconcileInbound", "FetchInbounds", "InboundID"}, func() error {
					row, ok := nodeRow(t, contractTag)
					if !ok {
						return fmt.Errorf("inbound %q is missing", contractTag)
					}
					held := &runtime.RemoteInboundOption{Id: row.Id, Tag: row.Tag}
					renamed := masterInbound("updated", false, "c0", "c1", "c2")
					renamed.Tag, renamed.Port = contractTag+"-moved", renamed.Port+1
					if pushed, err := master.ReconcileInbound(ctx, renamed, held); err != nil || !pushed {
						return fmt.Errorf("rename pushed=%t: %w", pushed, err)
					}
					if id, _ := master.InboundID(renamed); id != row.Id {
						return fmt.Errorf("the renamed inbound has id %d, want %d", id, row.Id)
					}
					list, err := master.FetchInbounds(ctx)
					if err != nil {
						return err
					}
					moved := list[row.Id]
					if moved == nil || moved.Tag != renamed.Tag || moved.Port != renamed.Port || !strings.Contains(moved.Settings, "c2") {
						return fmt.Errorf("node inbound %d after the rename = %+v", row.Id, moved)
					}
					back := &runtime.RemoteInboundOption{Id: row.Id, Tag: renamed.Tag}
					_, err = master.ReconcileInbound(ctx, masterInbound("updated", false, "c0", "c1", "c2"), back)
					return err
				}, func(t *testing.T) {
					if _, stale := nodeRow(t, contractTag+"-moved"); stale {
						t.Fatal("the node kept a second inbound under the old tag")
					}
				}},
				{"ReconcileAlias changes the inbound it is given, not the one that has the tag", []string{"ReconcileAlias"}, func() error {
					row, ok := nodeRow(t, contractTag)
					if !ok {
						return fmt.Errorf("inbound %q is missing", contractTag)
					}
					ib := masterInbound("aliased", false, "c0", "c1", "c2")
					ib.Tag, ib.NodeDeliveredFp = "another-name", "an older config"
					pushed, err := master.ReconcileAlias(ctx, ib, runtime.RemoteInboundOption{Id: row.Id, Tag: row.Tag})
					if err != nil || !pushed {
						return fmt.Errorf("alias pushed=%t: %w", pushed, err)
					}
					if held, _ := nodeRow(t, ib.Tag); held.Id != row.Id || held.Remark != "aliased" {
						return fmt.Errorf("node inbound %d is %q, want %d changed", held.Id, held.Remark, row.Id)
					}
					_, err = master.ReconcileInbound(ctx, masterInbound("updated", false, "c0", "c1", "c2"), &runtime.RemoteInboundOption{Id: row.Id, Tag: ib.Tag})
					return err
				}, func(t *testing.T) {
					if ib, _ := nodeRow(t, contractTag); ib.Remark != "updated" {
						t.Fatalf("node remark=%q, want updated", ib.Remark)
					}
				}},
				{"PlaceInbound sets the node's inbound aside until its own place is free", []string{"PlaceInbound"}, func() error {
					row, ok := nodeRow(t, contractTag)
					if !ok {
						return fmt.Errorf("inbound %q is missing", contractTag)
					}
					ib := masterInbound("updated", false, "c0", "c1", "c2")
					ib.Enable = true
					aside := *ib
					aside.Tag, aside.Port, aside.Enable = "moving-1", ib.Port+1, false
					if err := master.PlaceInbound(ctx, ib, &aside, runtime.RemoteInboundOption{Id: row.Id, Tag: row.Tag}); err != nil {
						return err
					}
					if moved, _ := nodeRow(t, aside.Tag); moved.Id != row.Id || moved.Port != aside.Port || moved.Enable {
						return fmt.Errorf("the inbound set aside = %d on port %d, enabled %t", moved.Id, moved.Port, moved.Enable)
					}
					if _, err := master.ReconcileInbound(ctx, ib, &runtime.RemoteInboundOption{Id: row.Id, Tag: aside.Tag}); err != nil {
						return err
					}
					if back, _ := nodeRow(t, contractTag); back.Id != row.Id || back.Port != ib.Port || !back.Enable {
						return fmt.Errorf("the inbound came back as %d on port %d, enabled %t", back.Id, back.Port, back.Enable)
					}
					return master.UpdateInbound(ctx, ib, masterInbound("updated", false, "c0", "c1", "c2"))
				}, func(t *testing.T) {
					if got := nodeEmails(t); strings.Join(got, ",") != "c0,c1,c2" {
						t.Fatalf("node clients = %v, want c0,c1,c2", got)
					}
				}},
				{"SetInboundSubSortIndex reaches the node", []string{"SetInboundSubSortIndex"}, func() error {
					return master.SetInboundSubSortIndex(ctx, masterInbound("updated", false), 7)
				}, func(t *testing.T) {
					if ib, _ := nodeRow(t, contractTag); ib.SubSortIndex != 7 {
						t.Fatalf("node subSortIndex = %d, want 7", ib.SubSortIndex)
					}
				}},
				{"Guarded remark preserves clients and enable", []string{"ReconcileInboundRemark"}, func() error {
					ib, ok := nodeRow(t, contractTag)
					if !ok {
						return fmt.Errorf("inbound %q is missing", contractTag)
					}
					target := runtime.RemoteInboundOption{Id: ib.Id, Tag: ib.Tag}
					return master.ReconcileInboundRemark(ctx, target, "guarded", []string{"unrelated-pending@example.test"})
				}, func(t *testing.T) {
					ib, _ := nodeRow(t, contractTag)
					if ib.Remark != "guarded" || ib.Enable {
						t.Fatalf("node remark=%q enable=%v, want guarded/false", ib.Remark, ib.Enable)
					}
					if got := nodeEmails(t); strings.Join(got, ",") != "c0,c1,c2" {
						t.Fatalf("node clients = %v, want c0,c1,c2", got)
					}
				}},
				{"AddClient attaches one client", []string{"AddClient"}, func() error {
					_, err := master.AddClient(ctx, masterInbound("updated", false), model.Client{
						Email: "c3", ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000003", SubID: "s-c3", Enable: true,
					})
					return err
				}, func(t *testing.T) {
					if got := nodeEmails(t); !strings.Contains(strings.Join(got, ","), "c3") {
						t.Fatalf("node clients = %v, want c3 among them", got)
					}
				}},
				{"AddClientGroup attaches one client to two inbounds", []string{"AddClientGroup"}, func() error {
					second := masterInbound("grouped", false)
					second.Tag, second.Port = "in-51002-tcp", 51002
					if err := master.AddInbound(ctx, second); err != nil {
						return err
					}
					client, err := json.Marshal(model.Client{
						Email: "grouped", ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000004", SubID: "s-grouped", Enable: true,
					})
					if err != nil {
						return err
					}
					_, ack, err := master.AddClientGroup(ctx, []*model.Inbound{{Tag: contractTag}, {Tag: second.Tag}}, client)
					if err == nil && !slices.Equal(ack, []bool{true, true}) {
						return fmt.Errorf("acknowledged inbounds %v, want both", ack)
					}
					return err
				}, func(t *testing.T) {
					for _, tag := range []string{contractTag, "in-51002-tcp"} {
						inbound, ok := nodeRow(t, tag)
						if !ok {
							t.Fatalf("node has no inbound %s", tag)
						}
						clients, err := (&service.InboundService{}).GetClients(inbound)
						if err != nil || !slices.ContainsFunc(clients, func(c model.Client) bool { return c.Email == "grouped" }) {
							t.Fatalf("node inbound %s received no grouped client, err=%v", tag, err)
						}
					}
				}},
				{"UpdateUser changes the client's limits", []string{"UpdateUser"}, func() error {
					_, err := master.UpdateUser(ctx, masterInbound("updated", false), "c3", model.Client{
						Email: "c3", ID: "0b6d5c2e-7c1a-4f4e-9d3b-000000000003", SubID: "s-c3", Enable: true, TotalGB: 5 << 30,
					})
					return err
				}, func(t *testing.T) {
					var ct xray.ClientTraffic
					database.GetDB().Where("email = ?", "c3").First(&ct)
					if ct.Total != 5<<30 {
						t.Fatalf("node c3 total = %d, want %d", ct.Total, int64(5<<30))
					}
				}},
				{"ResetClientTraffic zeroes one client", []string{"ResetClientTraffic"}, func() error {
					seedNodeTraffic(t, "c0")
					return master.ResetClientTraffic(ctx, nil, "c0")
				}, func(t *testing.T) {
					if u := nodeTraffic(t, "c0"); u != 0 {
						t.Fatalf("node c0 usage = %d, want 0", u)
					}
				}},
				{"ResetClientTraffics zeroes several clients", []string{"ResetClientTraffics"}, func() error {
					seedNodeTraffic(t, "c1", "c2")
					return master.ResetClientTraffics(ctx, []string{"c1", "c2"})
				}, func(t *testing.T) {
					if u := nodeTraffic(t, "c1") + nodeTraffic(t, "c2"); u != 0 {
						t.Fatalf("node c1+c2 usage = %d, want 0", u)
					}
				}},
				{"ResetInboundTraffic zeroes the inbound", []string{"ResetInboundTraffic"}, func() error {
					seedNodeTraffic(t)
					return master.ResetInboundTraffic(ctx, masterInbound("updated", false))
				}, func(t *testing.T) {
					if ib, _ := nodeRow(t, contractTag); ib.Up+ib.Down != 0 {
						t.Fatalf("node inbound usage = %d, want 0", ib.Up+ib.Down)
					}
				}},
				{"FetchTrafficSnapshot reads every part of the snapshot", []string{"FetchTrafficSnapshot"}, func() error {
					for i := range 3 {
						snapshot, err := master.FetchTrafficSnapshot(ctx)
						if err != nil {
							return err
						}
						if i > 0 && snapshot.StructuralRevision == "" {
							return fmt.Errorf("node did not negotiate compact snapshots")
						}
						if !snapshot.RunsResetZones {
							return fmt.Errorf("node does not say that it runs reset schedules by the zone it is given")
						}
						if slices.ContainsFunc(snapshot.Inbounds, func(ib *model.Inbound) bool { return ib.LacksFlags }) {
							return fmt.Errorf("node is taken for a build without the switches of an inbound")
						}
					}
					return nil
				}, nil},
				{"PushGlobalClientTraffics is accepted", []string{"PushGlobalClientTraffics"}, func() error {
					return master.PushGlobalClientTraffics(ctx, "master-guid", []*xray.ClientTraffic{{Email: "c0", Up: 1, Down: 2}})
				}, nil},
				{"PushRoutingRules reaches the node's own checks only with node-admin authority", []string{"PushRoutingRules", "SupportsMasterRouting"}, func() error {
					supported, err := master.SupportsMasterRouting(ctx)
					if err != nil {
						return err
					}
					if !supported {
						return errors.New("the node does not advertise master routing")
					}
					_, err = master.PushRoutingRules(ctx, "master-guid", []map[string]any{{"domain": []string{"a.example"}, "outboundTag": "warp"}})
					if err == nil {
						return errors.New("a rule to a missing outbound was accepted")
					}
					var refusal *runtime.RoutingRefusedError
					if !errors.As(err, &refusal) {
						return fmt.Errorf("push failed before the node's own checks: %w", err)
					}
					if scope == model.ApiScopeNodeSync {
						if refused := node.takeRefused(); !refusal.Forbidden || len(refused) != 1 || refused[0] != "POST /panel/api/xray/masterRouting -> 403" {
							return fmt.Errorf("node-sync push: forbidden=%t, refused requests = %v", refusal.Forbidden, refused)
						}
						return nil
					}
					if refusal.Forbidden || refusal.Reason != `outbound "warp" does not exist on this node` {
						return fmt.Errorf("refusal: forbidden=%t reason=%q, want the missing outbound named", refusal.Forbidden, refusal.Reason)
					}
					hash, err := master.PushRoutingRules(ctx, "master-guid", nil)
					if err != nil {
						return fmt.Errorf("clearing push: %w", err)
					}
					if hash != "" {
						return fmt.Errorf("clearing push left hash %q", hash)
					}
					return nil
				}, nil},
				{"client IP sync is accepted both ways", []string{"FetchAllClientIps", "PushAllClientIps", "FetchClientIpsByGuid"}, func() error {
					ips, err := master.FetchAllClientIps(ctx)
					if err != nil {
						return err
					}
					if err := master.PushAllClientIps(ctx, ips); err != nil {
						return err
					}
					_, err = master.FetchClientIpsByGuid(ctx)
					return err
				}, nil},
				{"host groups, descendants and web cert files are readable", []string{"FetchHostGroups", "GetDescendants", "GetWebCertFiles", "ListInboundOptions"}, func() error {
					if _, err := master.FetchHostGroups(ctx); err != nil {
						return err
					}
					if _, err := master.GetDescendants(ctx); err != nil {
						return err
					}
					if _, err := master.GetWebCertFiles(ctx); err != nil {
						return err
					}
					_, err := master.ListInboundOptions(ctx)
					return err
				}, nil},
				{"GetCertHash hashes the node's own file", []string{"GetCertHash"}, func() error {
					srv := httptest.NewTLSServer(nil)
					defer srv.Close()
					certFile := filepath.Join(t.TempDir(), "node.pem")
					block := &pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}
					if err := os.WriteFile(certFile, pem.EncodeToMemory(block), 0o600); err != nil {
						return err
					}
					settings := &service.SettingService{}
					if err := settings.SetCertFile(certFile); err != nil {
						return err
					}
					defer func() { _ = settings.SetCertFile("") }()
					hashes, err := master.GetCertHash(ctx, certFile)
					if err != nil {
						return err
					}
					sum := sha256.Sum256(srv.Certificate().Raw)
					if want := hex.EncodeToString(sum[:]); len(hashes) != 1 || hashes[0] != want {
						return fmt.Errorf("hashes = %v, want [%s]", hashes, want)
					}
					return nil
				}, nil},
				{"inbound move requires enrollment and stores a disabled copy", []string{
					"IdentifyInboundMovePeer", "CheckInboundMovePeer", "EnrollInboundMovePeer", "ReserveInboundMovePeer",
					"ApplyInboundMovePeer", "LookupInboundMovePeer", "ReadInboundMoveRecovery", "ResolveInboundMoveSource", "ReleaseInboundMovePeer",
				}, func() error {
					srv := httptest.NewTLSServer(node.srv.Config.Handler)
					defer srv.Close()
					address := srv.Listener.Addr().(*net.TCPAddr)
					pin := sha256.Sum256(srv.Certificate().Raw)
					const token = "move-contract-admin"
					if err := database.GetDB().Create(&model.ApiToken{
						Name: "move-master", Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: model.ApiScopeNodeAdmin,
					}).Error; err != nil {
						return err
					}
					guid, err := (&service.SettingService{}).GetPanelGuid()
					if err != nil {
						return err
					}
					remote := runtime.NewRemote(&model.Node{
						Scheme: "https", Address: address.IP.String(), Port: address.Port, Guid: guid,
						BasePath: "/", ApiToken: token, AllowPrivateAddress: true,
						TlsVerifyMode: "pin", PinnedCertSha256: hex.EncodeToString(pin[:]),
					}, nil)
					peer, err := remote.IdentifyInboundMovePeer(ctx)
					if err != nil {
						return err
					}
					req := runtime.InboundMovePeerRequest{
						Peer: peer, CoordinatorGUID: "move-contract-master", CoordinatorIncarnation: strings.Repeat("b", 64),
					}
					if err := remote.CheckInboundMovePeer(ctx, req); err == nil {
						return errors.New("identity negotiation unexpectedly enrolled the peer")
					} else if !strings.Contains(err.Error(), "HTTP 409") {
						return fmt.Errorf("expected unenrolled peer rejection: %w", err)
					}
					if err := remote.EnrollInboundMovePeer(ctx, req); err != nil {
						return err
					}
					req.OperationID, req.Epoch, req.InboundID = uuid.NewString(), 8, 8
					req.Role, req.Resource, req.KeepDisabled = "destination", "tag:move-contract", true
					draft := model.Inbound{
						Tag: "move-contract", Port: 51012, Protocol: model.VLESS,
						Settings: "{\"clients\":[]}", StreamSettings: "{}", Sniffing: "{}",
					}
					bound := draft
					bound.StreamSettings = `{"security":"reality","realitySettings":{"target":"127.0.0.1:2053"}}`
					stage, err := json.Marshal(service.MoveStagePayload{Inbound: bound})
					if err != nil {
						return err
					}
					sum := sha256.Sum256(stage)
					check := req
					check.Step, check.Stage, check.RequestDigest = "stage_destination", stage, hex.EncodeToString(sum[:])
					check.SnapshotDigest = check.RequestDigest
					if err := remote.CheckInboundMovePeer(ctx, check); !errors.Is(err, inboundmove.ErrHostBoundSetting) {
						return fmt.Errorf("the answer to an inbound with a target on its own server: %w", err)
					}
					payload, err := json.Marshal(service.MoveStagePayload{Inbound: draft})
					if err != nil {
						return err
					}
					digest := sha256.Sum256(payload)
					req.SnapshotDigest = hex.EncodeToString(digest[:])
					if _, err := remote.ReserveInboundMovePeer(ctx, req); err != nil {
						return err
					}
					req.Step, req.Stage, req.RequestDigest = "stage_destination", payload, req.SnapshotDigest
					staged, err := remote.ApplyInboundMovePeer(ctx, req)
					if err != nil {
						return err
					}
					req.Stage = nil
					got, err := remote.LookupInboundMovePeer(ctx, req)
					if err != nil {
						return err
					}
					if got != staged || got.LocalInboundID <= 0 || got.EvidenceDigest != req.RequestDigest {
						return errors.New("stage evidence was not durable")
					}
					option, err := remote.ResolveInboundMoveSource(ctx, &model.Inbound{
						Tag: "move-contract", Port: 51012, Protocol: model.VLESS,
					})
					if err != nil {
						return err
					}
					if option.Id != got.LocalInboundID {
						return errors.New("source lookup did not return the staged local ID")
					}
					state, err := remote.ReadInboundMoveRecovery(ctx, runtime.InboundMovePeerRecoveryRequest{
						Peer: peer, CoordinatorGUID: req.CoordinatorGUID, InboundID: req.InboundID,
					})
					if err != nil {
						return err
					}
					if state.Evidence.HighWaterEpoch != req.Epoch {
						return errors.New("recovery evidence lost the move epoch")
					}
					fenced := func() error { return inboundmove.CheckInboundFence(ctx, database.GetDB(), got.LocalInboundID) }
					if err := fenced(); !errors.Is(err, inboundmove.ErrReserved) {
						return fmt.Errorf("the staged copy is not reserved: %w", err)
					}
					// Another generation of the master gives the move up.
					req.Step, req.CoordinatorIncarnation = string(inboundmove.AbandonMove), strings.Repeat("c", 64)
					if err := remote.ReleaseInboundMovePeer(ctx, req); err != nil {
						return err
					}
					return fenced()
				}, nil},
				{"Depletion cutoff uses the advertised capability and validates receiver identity", []string{"SupportsDepletionCutoff", "ConfirmDepletionCutoff"}, func() error {
					if supported, err := master.SupportsDepletionCutoff(ctx, false); err != nil || !supported {
						return fmt.Errorf("depletion cutoff capability is not available: %w", err)
					}
					guid, err := (&service.SettingService{}).GetPanelGuid()
					if err != nil {
						return err
					}
					emails := []string{"absent-depleted-client"}
					if err := master.ConfirmDepletionCutoff(ctx, guid+"-different", emails); err == nil ||
						!strings.Contains(err.Error(), "depletion cutoff receiver identity mismatch") {
						return fmt.Errorf("expected mismatched receiver rejection: %w", err)
					}
					return master.ConfirmDepletionCutoff(ctx, guid, emails)
				}, nil},
				{"Legacy depletion cutoff uses the forced restart route", []string{"TryLegacyDepletionCutoff"}, func() error {
					dispatched, err := master.TryLegacyDepletionCutoff(ctx)
					if !dispatched || (err != nil && !strings.Contains(err.Error(), "rebooting the Xray")) {
						return fmt.Errorf("legacy cutoff dispatched=%t: %w", dispatched, err)
					}
					return nil
				}, nil},
				{"RestartXray is accepted by the node", []string{"RestartXray"}, func() error {
					// No core binary here: only the node's own restart failure may come back.
					if err := master.RestartXray(ctx); err != nil && !strings.Contains(err.Error(), "rebooting the Xray") {
						return err
					}
					return nil
				}, nil},
				{"RestartPanel respects enrollment authority and schedules a restart", []string{"RestartPanel"}, func() error {
					err := master.RestartPanel(ctx)
					if scope == model.ApiScopeNodeSync {
						if err == nil {
							return fmt.Errorf("node-sync unexpectedly restarted the panel")
						}
						if !strings.Contains(err.Error(), "HTTP 403") {
							return fmt.Errorf("node-sync restart should return HTTP 403: %w", err)
						}
						refused := node.takeRefused()
						if len(refused) != 1 || refused[0] != "POST /panel/api/setting/restartPanel -> 403" {
							return fmt.Errorf("refused requests = %v", refused)
						}
						return nil
					}
					if err != nil {
						return err
					}
					select {
					case <-restarts:
						return fmt.Errorf("panel restarted before the response")
					default:
					}
					select {
					case <-restarts:
						return nil
					case <-time.After(6 * time.Second):
						return fmt.Errorf("panel restart was not scheduled")
					}
				}, nil},
				{"DeleteUser detaches the client from the inbound", []string{"DeleteUser"}, func() error {
					_, err := master.DeleteUser(ctx, masterInbound("updated", false), "c3")
					return err
				}, func(t *testing.T) {
					if got := nodeEmails(t); strings.Contains(strings.Join(got, ","), "c3") {
						t.Fatalf("node clients = %v, want c3 gone", got)
					}
				}},
				{"DeleteClient removes the client everywhere", []string{"DeleteClient"}, func() error {
					_, err := master.DeleteClient(ctx, "c2")
					return err
				}, func(t *testing.T) {
					if got := nodeEmails(t); strings.Contains(strings.Join(got, ","), "c2") {
						t.Fatalf("node clients = %v, want c2 gone", got)
					}
				}},
				{"DeleteClient does not verify absence while the runtime is unavailable", []string{"DeleteClient"}, func() error {
					result, err := master.DeleteClient(ctx, "c2")
					if err != nil {
						return err
					}
					if !result.DownstreamPending {
						return fmt.Errorf("receiver verified absence without a runtime")
					}
					return nil
				}, nil},
				{"Bound deletion verifies an absent target without treating the unavailable runtime as complete", []string{"SupportsBoundClientDelete", "BindClientDelete", "DeleteBoundClient"}, func() error {
					if supported, err := master.SupportsBoundClientDelete(ctx); err != nil || !supported {
						return fmt.Errorf("receiver did not advertise bound deletion")
					}
					id, version, err := master.BindClientDelete(ctx, "c2", "")
					if err != nil {
						return fmt.Errorf("check absent binding: %w", err)
					}
					if id != 0 {
						return fmt.Errorf("absent binding returned record ID %d", id)
					}
					result, err := master.DeleteBoundClient(ctx, "c2", version, id)
					if err != nil {
						return fmt.Errorf("verify absent client: %w", err)
					}
					if !result.DownstreamPending {
						return fmt.Errorf("absence without runtime inspection: %+v", result)
					}
					return nil
				}, nil},
				{"Legacy-only delete is denied after a receiver upgrade", []string{"DeleteLegacyClient"}, func() error {
					if _, err := master.DeleteLegacyClient(ctx, "c2"); err == nil {
						return fmt.Errorf("receiver accepted a legacy-only delete")
					}
					return nil
				}, nil},
				{"Conditional replica retirement advertises capability and verifies absent targets without treating unavailable runtime as complete", []string{"SupportsConditionalReplicaRetire", "RetireManagedReplica"}, func() error {
					if supported, err := master.SupportsConditionalReplicaRetire(ctx, false); err != nil || !supported {
						return fmt.Errorf("receiver did not advertise conditional replica retirement: supported=%t err=%w", supported, err)
					}
					masterGuid, guidErr := (&service.SettingService{}).GetPanelGuid()
					if guidErr != nil {
						return fmt.Errorf("panel guid: %w", guidErr)
					}
					result, err := master.RetireManagedReplica(ctx, runtime.RetireReplicaRequest{
						Email:      "c2",
						Identity:   strings.Repeat("a", 64),
						MasterGuid: masterGuid,
					})
					if err != nil {
						return fmt.Errorf("retire absent replica: %w", err)
					}
					if !result.DownstreamPending {
						return fmt.Errorf("replica absence verified without runtime inspection: %+v", result)
					}
					return nil
				}, nil},
				{"DelInbound removes the inbound", []string{"DelInbound"}, func() error {
					return master.DelInbound(ctx, masterInbound("updated", false))
				}, func(t *testing.T) {
					if _, ok := nodeRow(t, contractTag); ok {
						t.Fatal("node still has the inbound")
					}
				}},
				{"DropInbound removes the inbound under that id", []string{"DropInbound"}, func() error {
					dropped := masterInbound("dropped", false)
					dropped.Tag, dropped.Port = contractTag+"-dropped", dropped.Port+2
					if err := master.AddInbound(ctx, dropped); err != nil {
						return err
					}
					id, ok := master.InboundID(dropped)
					if !ok {
						return errors.New("the added inbound has no id")
					}
					return master.DropInbound(ctx, id, dropped.Tag)
				}, func(t *testing.T) {
					if _, ok := nodeRow(t, contractTag+"-dropped"); ok {
						t.Fatal("node still has the inbound")
					}
				}},
				{"DelInbound is idempotent after confirmed absence", []string{"DelInbound"}, func() error {
					return master.DelInbound(ctx, masterInbound("already missing", false))
				}, nil},
				{"UpdateInbound reseeds an inbound confirmed missing", []string{"UpdateInbound"}, func() error {
					inbound := masterInbound("reseeded", false)
					return master.UpdateInbound(ctx, inbound, inbound)
				}, func(t *testing.T) {
					inbound, ok := nodeRow(t, contractTag)
					if !ok || inbound.Remark != "reseeded" {
						t.Fatalf("reseeded inbound = %+v", inbound)
					}
				}},
			}
			covered := map[string]bool{}
			for _, c := range cells {
				for _, m := range c.covers {
					covered[m] = true
				}
			}
			assertEveryRemoteCallCovered(t, covered)
			for _, c := range cells {
				t.Run(c.name, func(t *testing.T) {
					node.takeRefused()
					if err := c.run(); err != nil {
						t.Fatalf("master call failed: %v", err)
					}
					if refused := node.takeRefused(); len(refused) != 0 {
						t.Fatalf("node refused master requests: %v", refused)
					}
					if c.check != nil {
						c.check(t)
					}
				})
			}
		})
	}
}

// Remote methods that never reach the node, or that this table must not run.
var remoteMethodsOutsideContract = map[string]string{
	"SnapshotFetchBudget":         "local retry budgeting",
	"BeginInboundReconcile":       "local retry roster and cursor bookkeeping",
	"Name":                        "local label",
	"RecordAdoptedInbound":        "local fingerprint bookkeeping",
	"AdoptInboundAlias":           "local alias bookkeeping",
	"AdoptedInboundAliases":       "local alias bookkeeping",
	"AdvancePushedInbound":        "local fingerprint bookkeeping",
	"PreparePushedInboundAdvance": "local fingerprint bookkeeping",
	"ForgetPushedInbound":         "local fingerprint bookkeeping",
	"ForgetInbound":               "local bookkeeping for an inbound the node no longer has",
	"MatchesDeliveryEnrollment":   "local enrollment and database generation verification",
	"UpdatePanel":                 "replaces the node binary; node-sync is denied it on purpose (#6201)",
	"UpdatePanelWithChannel":      "replaces the node binary; node-sync is denied it on purpose (#6201)",
}

// A Remote method with no cell is how activeInbounds and bulkResetTraffic
// drifted out of the node-sync allowlist unnoticed.
func assertEveryRemoteCallCovered(t *testing.T, covered map[string]bool) {
	t.Helper()
	rt := reflect.TypeOf(&runtime.Remote{})
	for i := 0; i < rt.NumMethod(); i++ {
		name := rt.Method(i).Name
		if _, skip := remoteMethodsOutsideContract[name]; skip {
			continue
		}
		if !covered[name] {
			t.Errorf("runtime.Remote.%s has no cell in TestMasterNodeContract", name)
		}
	}
}

func TestRoutingPushNeedsNodeAdminAuthority(t *testing.T) {
	node := startContractNode(t)
	for _, tc := range []struct {
		scope   string
		allowed bool
	}{
		{model.ApiScopeAdmin, true},
		{model.ApiScopeNodeAdmin, true},
		{model.ApiScopeNodeSync, false},
		{model.ApiScopeMonitor, false},
	} {
		t.Run(tc.scope, func(t *testing.T) {
			master := node.masterWithToken(t, tc.scope)
			_, err := master.PushRoutingRules(context.Background(), "master-guid", nil)
			var refusal *runtime.RoutingRefusedError
			forbidden := errors.As(err, &refusal) && refusal.Forbidden
			if tc.allowed && err != nil {
				t.Fatalf("push with a %s token failed: %v", tc.scope, err)
			}
			if !tc.allowed && !forbidden {
				t.Fatalf("push with a %s token = %v, want it forbidden", tc.scope, err)
			}
		})
	}
}

func TestUpdatePanelNeedsNodeAdminAuthority(t *testing.T) {
	t.Setenv("XUI_IN_DOCKER", "true")
	node := startContractNode(t)
	scopes := []struct {
		scope   string
		allowed bool
	}{
		{model.ApiScopeAdmin, true},
		{model.ApiScopeNodeAdmin, true},
		{model.ApiScopeNodeSync, false},
		{model.ApiScopeMonitor, false},
	}
	// Seed one token per scope once; reuse fresh Remote instances across wire modes.
	u, _ := url.Parse(node.srv.URL)
	port, _ := strconv.Atoi(u.Port())
	for _, sc := range scopes {
		token := "contract-" + sc.scope
		if err := database.GetDB().Create(&model.ApiToken{
			Name: "update-panel-" + sc.scope, Token: crypto.HashTokenSHA256(token), Enabled: true, Scope: sc.scope,
		}).Error; err != nil {
			t.Fatalf("seed %s token: %v", sc.scope, err)
		}
	}
	f, tr := false, true
	for _, protoMode := range []bool{false, true} {
		wireName := "form"
		if protoMode {
			wireName = "protobuf"
		}
		for _, devCase := range []struct {
			name string
			dev  *bool
		}{
			{"omitted", nil},
			{"false", &f},
			{"true", &tr},
		} {
			for _, tc := range scopes {
				t.Run(wireName+"/"+devCase.name+"/"+tc.scope, func(t *testing.T) {
					token := "contract-" + tc.scope
					if protoMode && tc.scope == model.ApiScopeMonitor {
						// Monitor cannot prime caps via getWebCertFiles; exercise protobuf auth directly.
						var body []byte
						if devCase.dev != nil {
							var merr error
							body, merr = proto.Marshal(&nodepb.UpdatePanelRequest{Dev: devCase.dev})
							if merr != nil {
								t.Fatal(merr)
							}
						}
						req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, node.srv.URL+"/panel/api/server/updatePanel", bytes.NewReader(body))
						if err != nil {
							t.Fatal(err)
						}
						req.Header.Set("Authorization", "Bearer "+token)
						req.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
						if devCase.dev != nil {
							req.Header.Set("Content-Type", wirecodec.MediaTypeProtobuf)
						}
						resp, err := http.DefaultClient.Do(req)
						if err != nil {
							t.Fatal(err)
						}
						defer resp.Body.Close()
						if resp.StatusCode != http.StatusForbidden {
							t.Fatalf("monitor protobuf updatePanel status = %d, want 403", resp.StatusCode)
						}
						return
					}
					master := runtime.NewRemote(&model.Node{
						Id: 1, Name: "contract-node", Scheme: "http", Address: u.Hostname(), Port: port,
						BasePath: "/", ApiToken: token, Enable: true, AllowPrivateAddress: true,
					}, nil)
					if protoMode {
						if _, err := master.GetWebCertFiles(context.Background()); err != nil {
							t.Fatalf("prime protobuf caps (%s): %v", tc.scope, err)
						}
					}
					err := master.UpdatePanelWithChannel(context.Background(), devCase.dev)
					if err == nil {
						t.Fatalf("expected Docker refusal or 403, got nil")
					}
					msg := err.Error()
					if tc.allowed {
						if !strings.Contains(msg, "Docker image") {
							t.Fatalf("%s should reach handler Docker refusal, got: %v", tc.scope, err)
						}
						return
					}
					if !strings.Contains(msg, "403") && !strings.Contains(strings.ToLower(msg), "forbidden") {
						t.Fatalf("%s should be forbidden (403), got: %v", tc.scope, err)
					}
				})
			}
		}
	}
}
