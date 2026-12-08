package job

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
)

// Issue #7437: the auto-refresh arms the Xray restart only when fetch content
// changes. The restart flag is service-global, so read-and-reset it around Run.
func TestOutboundSubscriptionJobArmsRestartOnlyOnChangedContent(t *testing.T) {
	xuilogger.InitLogger(logging.ERROR)
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))

	const initial = "vless://00000000-0000-4000-8000-000000000000@8.8.8.8:443?security=tls&type=tcp#Node"
	const moved = "vless://00000000-0000-4000-8000-000000000000@9.9.9.9:443?security=tls&type=tcp#Node"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests <= 2 {
			_, _ = w.Write([]byte(initial))
		} else {
			_, _ = w.Write([]byte(moved))
		}
	}))
	t.Cleanup(server.Close)

	sub := &model.OutboundSubscription{Url: server.URL, AllowPrivate: true, TagPrefix: "p-"}
	if err := database.GetDB().Create(sub).Error; err != nil {
		t.Fatalf("seed subscription: %v", err)
	}
	// A zero interval is stored as the 600 column default on Create; set it
	// explicitly so every tick is due.
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).Update("update_interval", 0).Error; err != nil {
		t.Fatalf("make every tick due: %v", err)
	}

	job := NewOutboundSubscriptionJob()
	job.xraySvc.IsNeedRestartAndSetFalse()

	// The initial fetch stores the first content and must arm reconciliation.
	job.Run()
	if !job.xraySvc.IsNeedRestartAndSetFalse() {
		t.Fatal("the first fetch of a subscription left Xray unflagged for restart")
	}

	// An identical tick refreshes timestamps but must not arm reconciliation.
	job.Run()
	if job.xraySvc.IsNeedRestartAndSetFalse() {
		t.Fatal("an unchanged tick armed the Xray restart")
	}

	// Real content change: the restart flows through again.
	job.Run()
	if !job.xraySvc.IsNeedRestartAndSetFalse() {
		t.Fatal("a content-changing tick left Xray unflagged for restart")
	}
}
