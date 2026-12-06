package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"

	"gorm.io/gorm"
)

func TestRemoteDepletionRetainsUnacknowledgedCutoff(t *testing.T) {
	for _, scenario := range []string{"pre-admission", "lost acknowledgement", "renewal", "recreated email", "rebound node", "legacy"} {
		t.Run(scenario, func(t *testing.T) {
			setupConflictDB(t)
			useTestRuntimeManager(t)
			db := database.GetDB()
			const email = "depleted@example.test"
			var requests, cutoffs atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario != "legacy" {
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapDepletionCutoff)
				}
				if r.URL.Path == "/panel/api/inbounds/catalog" {
					fmt.Fprint(w, `{"success":true,"obj":[]}`)
					return
				}
				hit := requests.Add(1)
				if scenario == "legacy" {
					if r.URL.Path != "/panel/api/server/restartXrayService" {
						t.Errorf("legacy cutoff used %s", r.URL.Path)
					}
					http.Error(w, "legacy reply lost", http.StatusServiceUnavailable)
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
			t.Cleanup(receiver.Close)
			port := receiver.Listener.Addr().(*net.TCPAddr).Port
			node := model.Node{Name: "depletion-peer", Scheme: "http", Address: "127.0.0.1", Port: port,
				Enable: true, AllowPrivateAddress: true, Guid: "original", ApiToken: "test"}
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
			if err := deliver(); err == nil {
				t.Fatal("first delivery acknowledged an injected failure")
			}
			if scenario == "legacy" {
				assertPending(0)
			} else {
				assertPending(1)
			}
			switch scenario {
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
			case "pre-admission", "lost acknowledgement":
				if requests.Load() != 2 || cutoffs.Load() != 1 {
					t.Fatalf("requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			default:
				if requests.Load() != 1 || cutoffs.Load() != 0 {
					t.Fatalf("stale or legacy cutoff replayed: requests=%d cutoffs=%d", requests.Load(), cutoffs.Load())
				}
			}
		})
	}
}
