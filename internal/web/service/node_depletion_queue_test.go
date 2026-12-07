package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"

	"gorm.io/gorm"
)

func TestRemoteDepletionRetainsUnacknowledgedCutoff(t *testing.T) {
	for _, scenario := range []string{"pre-admission", "lost acknowledgement", "metadata edit", "token rotation", "renewal", "recreated email", "rebound node", "legacy refused", "legacy lost acknowledgement", "legacy HTTP failure", "legacy unauthorized", "legacy forbidden", "legacy dirty config"} {
		t.Run(scenario, func(t *testing.T) {
			if os.Getenv("XUI_DB_TYPE") == database.DialectPostgres {
				cleanup, err := testpg.IsolatePackage("depletion_delivery")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(cleanup)
				setupScaleDB(t)
			} else {
				setupConflictDB(t)
			}
			useTestRuntimeManager(t)
			db := database.GetDB()
			const email = "depleted@example.test"
			var requests, cutoffs atomic.Int32
			var upgraded atomic.Bool
			legacy := strings.HasPrefix(scenario, "legacy ")
			var receiver *httptest.Server
			receiver = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !legacy || upgraded.Load() {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				}
				if r.URL.Path == "/panel/api/inbounds/catalog" {
					if scenario == "legacy refused" && !upgraded.Load() {
						w.Header().Set("Connection", "close")
						_ = receiver.Listener.Close()
					}
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
					return
				}
				hit := requests.Add(1)
				if legacy && !upgraded.Load() {
					if r.URL.Path != "/panel/api/server/restartXrayService" {
						t.Errorf("legacy cutoff used %s", r.URL.Path)
					}
					if scenario == "legacy unauthorized" || scenario == "legacy forbidden" {
						if hit == 1 {
							code := http.StatusUnauthorized
							if scenario == "legacy forbidden" {
								code = http.StatusForbidden
							}
							http.Error(w, "rejected before handler", code)
							return
						}
						cutoffs.Add(1)
						fmt.Fprint(w, `{"success":true}`)
						return
					}
					if scenario == "legacy dirty config" {
						cutoffs.Add(1)
						fmt.Fprint(w, `{"success":true}`)
						return
					}
					if scenario == "legacy HTTP failure" {
						http.Error(w, "legacy upstream failure", http.StatusServiceUnavailable)
						return
					}
					cutoffs.Add(1)
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				if r.URL.Path != "/panel/api/server/dropDepletedSessions" {
					t.Errorf("cutoff used %s", r.URL.Path)
				}
				var body struct {
					Guid   string
					Emails []string
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
					body.Guid != "original" || len(body.Emails) != 1 || body.Emails[0] != email {
					t.Errorf("unexpected cutoff: %+v, %v", body, err)
				}
				if legacy {
					fmt.Fprint(w, `{"success":true}`)
					return
				}
				if hit == 1 && scenario != "lost acknowledgement" {
					http.Error(w, "request did not reach receiver", http.StatusServiceUnavailable)
					return
				}
				cutoffs.CompareAndSwap(0, 1)
				if hit == 1 {
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				fmt.Fprint(w, `{"success":true}`)
			}))
			receiver.Start()
			t.Cleanup(receiver.Close)
			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node := model.Node{
				Name: "depletion-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
				Enable: true, AllowPrivateAddress: true, Guid: "original", ApiToken: "test",
			}
			if err := db.Create(&node).Error; err != nil {
				t.Fatal(err)
			}
			client := model.Client{Email: email, ID: "00000000-0000-4000-8000-000000000011"}
			inbound := nodeInbound(t, node.Id, freeLoopbackPort(t), []model.Client{client})
			if err := db.Transaction(func(tx *gorm.DB) error {
				return queueRemoteDepletion(tx, map[int][]string{node.Id: {email}})
			}); err != nil {
				t.Fatal(err)
			}

			deliver := func() error {
				return deliverRemoteDepletion(t.Context(), db, node.Id, time.Now().Add(time.Second).UnixMilli())
			}
			assertPending := func(want int64) {
				t.Helper()
				var count int64
				if err := db.Model(&model.NodePendingDepletion{}).Count(&count).Error; err != nil || count != want {
					t.Fatalf("pending=%d want=%d: %v", count, want, err)
				}
			}
			if scenario == "legacy dirty config" {
				if err := db.Model(&node).Update("config_dirty", true).Error; err != nil {
					t.Fatal(err)
				}
				if err := deliver(); err != nil {
					t.Fatal(err)
				}
				assertPending(1)
				if requests.Load() != 0 {
					t.Fatalf("restart raced unapplied configuration: %d requests", requests.Load())
				}
				if err := db.Model(&node).Update("config_dirty", false).Error; err != nil {
					t.Fatal(err)
				}
				if err := deliver(); err != nil {
					t.Fatal(err)
				}
				assertPending(0)
				if got := cutoffs.Load(); got != 1 {
					t.Fatalf("reconciled config caused %d cutoffs, want 1", got)
				}
				return
			}
			if err := deliver(); err == nil {
				t.Fatal("first delivery acknowledged an injected failure")
			}
			assertPending(1)
			switch scenario {
			case "metadata edit":
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).
					Updates(map[string]any{"comment": "kept while disabled", "updated_at": time.Now().Add(time.Second).UnixMilli()}).Error; err != nil {
					t.Fatal(err)
				}
			case "token rotation":
				if err := db.Model(&node).Update("api_token", "rotated-test-token").Error; err != nil {
					t.Fatal(err)
				}
			case "legacy lost acknowledgement", "legacy HTTP failure":
				if err := database.CloseDB(); err != nil {
					t.Fatal(err)
				}
				if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = database.CloseDB() })
				db = database.GetDB()
				useTestRuntimeManager(t)
				if err := deliver(); !errors.Is(err, errLegacyDepletionUncertain) {
					t.Fatalf("legacy retry returned %v, want unresolved cutoff", err)
				}
				assertPending(1)
				if requests.Load() != 1 {
					t.Fatalf("legacy restart repeated after reopening: %d requests", requests.Load())
				}
				upgraded.Store(true)
			case "legacy refused":
				if requests.Load() != 0 {
					t.Fatalf("refused request reached receiver: %d requests", requests.Load())
				}
				var pending model.NodePendingDepletion
				if err := db.First(&pending).Error; err != nil || pending.LegacyAttemptID != "" {
					t.Fatalf("refused request should be eligible for retry: %+v (%v)", pending, err)
				}
				return
			case "renewal":
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("enable", true).Error; err != nil {
					t.Fatal(err)
				}
			case "recreated email":
				if err := db.Where("email = ?", email).Delete(&model.ClientRecord{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := (&ClientService{}).SyncInbound(nil, inbound.Id, []model.Client{client}); err != nil {
					t.Fatal(err)
				}
			case "rebound node":
				if err := db.Model(&node).Update("guid", "replacement").Error; err != nil {
					t.Fatal(err)
				}
			}
			if err := deliver(); err != nil {
				t.Fatal(err)
			}
			assertPending(0)
			switch scenario {
			case "pre-admission", "lost acknowledgement", "metadata edit", "token rotation", "legacy lost acknowledgement", "legacy unauthorized", "legacy forbidden":
				if requests.Load() != 2 || cutoffs.Load() != 1 {
					t.Fatalf("requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			case "legacy HTTP failure":
				if requests.Load() != 2 || cutoffs.Load() != 0 {
					t.Fatalf("unexpected legacy replay: requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			default:
				if requests.Load() != 1 || cutoffs.Load() != 0 {
					t.Fatalf("stale or legacy cutoff replayed: requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			}
		})
	}
}
