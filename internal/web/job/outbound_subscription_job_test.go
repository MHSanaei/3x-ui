package job

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/global"
	"github.com/mhsanaei/3x-ui/v3/internal/web/websocket"
)

type outboundSubJobWebServer struct {
	global.WebServer
	hub *websocket.Hub
}

func (s outboundSubJobWebServer) GetWSHub() any { return s.hub }

const (
	outboundSubJobBody        = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#node"
	outboundSubJobBodyRotated = "vless://00000000-0000-4000-8000-000000000000@8.8.8.9:443?security=tls&type=tcp#node"
)

// Issue #7437: the pending-restart flag and the outbounds invalidate may only be
// signalled when at least one subscription's fetched content changed.
func TestOutboundSubscriptionJobQueuesRestartOnlyWhenContentChanges(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()

	var rotating atomic.Bool
	rotatingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := outboundSubJobBody
		if rotating.Load() {
			body = outboundSubJobBodyRotated
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(rotatingServer.Close)
	stableServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(outboundSubJobBody))
	}))
	t.Cleanup(stableServer.Close)

	for _, url := range []string{stableServer.URL, rotatingServer.URL} {
		if err := db.Create(&model.OutboundSubscription{Url: url, AllowPrivate: true, Enabled: true}).Error; err != nil {
			t.Fatalf("seed subscription for %s: %v", url, err)
		}
	}

	hub := websocket.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	oldServer := global.GetWebServer()
	global.SetWebServer(outboundSubJobWebServer{hub: hub})
	t.Cleanup(func() { global.SetWebServer(oldServer) })
	listener := websocket.NewClient("outbound-sub-job")
	hub.Register(listener)
	deadline := time.Now().Add(2 * time.Second)
	for hub.GetClientCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if hub.GetClientCount() != 1 {
		t.Fatal("websocket client did not register on the hub")
	}

	job := NewOutboundSubscriptionJob()
	// The restart flag is a process-wide atomic; snapshot it and put it back.
	wasPending := false
	for job.xraySvc.IsNeedRestartAndSetFalse() {
		wasPending = true
	}
	t.Cleanup(func() {
		for job.xraySvc.IsNeedRestartAndSetFalse() {
		}
		if wasPending {
			job.xraySvc.SetToNeedRestart()
		}
	})

	markDue := func() {
		// UpdateInterval falls back to the schema default 600s on a zero insert,
		// so due-ness is forced instead: last_updated = 0 is due on every run.
		if err := db.Model(&model.OutboundSubscription{}).Where("enabled = ?", true).Update("last_updated", 0).Error; err != nil {
			t.Fatalf("reset due timestamps: %v", err)
		}
	}
	drainInvalidates := func() {
		for {
			select {
			case <-listener.Send:
			default:
				return
			}
		}
	}
	awaitOutboundsInvalidate := func(t *testing.T, want bool) {
		t.Helper()
		wait := time.Second
		if !want {
			wait = 300 * time.Millisecond
		}
		select {
		case raw := <-listener.Send:
			if !want {
				t.Fatalf("unchanged refresh emitted a websocket message %q, want none", raw)
			}
			var msg struct {
				Type    websocket.MessageType `json:"type"`
				Payload map[string]string     `json:"payload"`
			}
			if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != websocket.MessageTypeInvalidate ||
				msg.Payload["type"] != string(websocket.MessageTypeOutbounds) {
				t.Fatalf("changed refresh emitted %q (%v), want an outbounds invalidate", raw, err)
			}
		case <-time.After(wait):
			if want {
				t.Fatal("changed refresh never sent an invalidation to the client")
			}
		}
	}

	t.Run("changed content queues a restart", func(t *testing.T) {
		markDue()
		drainInvalidates()
		job.Run()
		if !job.xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("a refresh whose content changed did not queue an xray restart")
		}
		awaitOutboundsInvalidate(t, true)
	})

	t.Run("all-unchanged refresh leaves the restart flag clear", func(t *testing.T) {
		markDue()
		drainInvalidates()
		job.Run()
		if job.xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("an all-unchanged refresh queued an xray restart")
		}
		awaitOutboundsInvalidate(t, false)
	})

	t.Run("a later content change queues a restart again", func(t *testing.T) {
		rotating.Store(true)
		markDue()
		drainInvalidates()
		job.Run()
		if !job.xraySvc.IsNeedRestartAndSetFalse() {
			t.Fatal("a refresh that changed content did not queue an xray restart")
		}
		awaitOutboundsInvalidate(t, true)
	})
}
