package sub

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

func seedSmallAndHugeInbounds(t *testing.T, subID string) {
	t.Helper()
	small := seedSubInbound(t, subID, "small", 44301, 0, `{"network":"tcp","security":"none"}`)
	huge := seedSubInbound(t, subID, "huge", 44302, 1, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(small).Update("remark", "small").Error; err != nil {
		t.Fatalf("set small remark: %v", err)
	}
	if err := database.GetDB().Model(huge).Update("remark", strings.Repeat("r", maxRenderedBytes)).Error; err != nil {
		t.Fatalf("set huge remark: %v", err)
	}
}

func TestServerRenderSubscriptionDownload_InternalBudgetOverflowFailsClosed(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	seedSmallAndHugeInbounds(t, "sub-budget")
	srv, _ := startTestSubServer(t, map[string]string{"subEncrypt": "false"})

	for _, format := range []string{"standard", "json", "clash"} {
		t.Run(format, func(t *testing.T) {
			body, err := srv.RenderSubscriptionDownload(t.Context(), "sub-budget", format, "https://sub.example.test/sub/")
			if !errors.Is(err, ErrSubscriptionPayloadTooLarge) || body != "" {
				t.Fatalf("strict download = (%d bytes, %v), want empty ErrSubscriptionPayloadTooLarge", len(body), err)
			}
		})
	}

	base := NewSubService("")
	links, _, _, _, err := base.GetSubs("sub-budget", "sub.example.test")
	if err != nil {
		t.Fatalf("public GetSubs: %v", err)
	}
	publicRaw := strings.Join(links, "\n")
	if len(publicRaw) == 0 || len(publicRaw) >= maxRenderedBytes || strings.Contains(publicRaw, "rrrrrr") {
		t.Fatalf("public raw truncated body = %d bytes, want small retained body under cap", len(publicRaw))
	}
	jsonBody, _, err := NewSubJsonService("", "", "", "", base).GetJson("sub-budget", "sub.example.test", false)
	if err != nil || len(jsonBody) == 0 || len(jsonBody) >= maxRenderedBytes {
		t.Fatalf("public JSON body = %d bytes err=%v, want retained body under cap", len(jsonBody), err)
	}
	clashBody, _, err := NewSubClashService(false, "", false, base).GetClash("sub-budget", "sub.example.test")
	if err != nil || len(clashBody) == 0 || len(clashBody) >= maxRenderedBytes {
		t.Fatalf("public Clash body = %d bytes err=%v, want retained body under cap", len(clashBody), err)
	}
}

func TestServerRenderSubscriptionDownload_Base64GrowthRejected(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inbound := seedSubInbound(t, "sub-b64", "b64", 44301, 0, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(inbound).Update("remark", strings.Repeat("r", 7<<20)).Error; err != nil {
		t.Fatalf("set raw remark: %v", err)
	}
	srv, _ := startTestSubServer(t, map[string]string{"subEncrypt": "true"})

	body, err := srv.RenderSubscriptionDownload(t.Context(), "sub-b64", "standard", "https://sub.example.test/sub/")
	if !errors.Is(err, ErrSubscriptionPayloadTooLarge) || body != "" {
		t.Fatalf("base64 growth download = (%d bytes, %v), want empty ErrSubscriptionPayloadTooLarge", len(body), err)
	}
}

func TestServerRenderSubscriptionDownload_ExternalLinkBudgetFailsClosed(t *testing.T) {
	for _, format := range []string{"standard", "json", "clash"} {
		t.Run(format, func(t *testing.T) {
			dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
			seedSubInbound(t, "sub-ext-budget", "ext", 44301, 0, `{"network":"tcp","security":"none"}`)
			var rec model.ClientRecord
			if err := database.GetDB().Where("sub_id = ?", "sub-ext-budget").First(&rec).Error; err != nil {
				t.Fatalf("load client record: %v", err)
			}
			enabled := true
			if err := database.GetDB().Create(&model.ClientExternalLink{
				ClientId: rec.Id,
				Kind:     model.ExternalLinkKindLink,
				Value:    "vless://11111111-2222-4333-8444-555555555555@external.example.test:443?security=none#external",
				Remark:   strings.Repeat("e", maxRenderedBytes),
				Enable:   &enabled,
			}).Error; err != nil {
				t.Fatalf("seed external link: %v", err)
			}
			srv, _ := startTestSubServer(t, map[string]string{"subEncrypt": "false"})
			body, err := srv.RenderSubscriptionDownload(t.Context(), "sub-ext-budget", format, "https://sub.example.test/sub/")
			if !errors.Is(err, ErrSubscriptionPayloadTooLarge) || body != "" {
				t.Fatalf("external-overflow %s download = (%d bytes, %v), want empty ErrSubscriptionPayloadTooLarge", format, len(body), err)
			}
		})
	}
}

func TestServerRenderSubscriptionDownload_PreservesHiddenBalancerAndNormalOutput(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	shown := seedSubInbound(t, "sub-semantics", "shown", 4717, 2, tcpTLSStream)
	hidden := seedSubInbound(t, "sub-semantics", "hidden", 4716, 1, wsTLSStream)
	if err := database.GetDB().Model(hidden).Update("exclude_from_sub", true).Error; err != nil {
		t.Fatalf("hide inbound: %v", err)
	}
	if err := database.GetDB().Create(&model.SubBalancer{
		Remark: "auto", Strategy: "random", InboundIds: []int{shown.Id, hidden.Id}, SortOrder: 3, Enabled: true,
	}).Error; err != nil {
		t.Fatalf("seed balancer: %v", err)
	}
	srv, _ := startTestSubServer(t, map[string]string{"subEncrypt": "false"})

	base := NewSubService("")
	publicRaw, _, _, _, err := base.GetSubs("sub-semantics", "sub.example.test")
	if err != nil {
		t.Fatalf("public raw: %v", err)
	}
	publicJSON, _, err := NewSubJsonService("", "", "", "", base).GetJson("sub-semantics", "sub.example.test", false)
	if err != nil {
		t.Fatalf("public JSON: %v", err)
	}
	publicClash, _, err := NewSubClashService(false, "", false, base).GetClash("sub-semantics", "sub.example.test")
	if err != nil {
		t.Fatalf("public Clash: %v", err)
	}
	for _, tc := range []struct {
		format string
		want   string
	}{
		{"standard", strings.Join(publicRaw, "\n") + "\n"},
		{"json", publicJSON},
		{"clash", publicClash},
	} {
		t.Run(tc.format, func(t *testing.T) {
			body, err := srv.RenderSubscriptionDownload(t.Context(), "sub-semantics", tc.format, "https://sub.example.test/sub/")
			if err != nil {
				t.Fatalf("download %s: %v", tc.format, err)
			}
			if body != tc.want {
				t.Fatalf("download %s output differs from public rendering (got %d bytes, want %d)", tc.format, len(body), len(tc.want))
			}
		})
	}
	if !strings.Contains(publicJSON, "balancer") || strings.Contains(publicJSON, "hidden") && !strings.Contains(publicJSON, "auto") {
		t.Fatalf("hidden balancer semantics missing from public JSON: %s", publicJSON)
	}
}

func TestServerRenderSubscriptionDownload_InternalBudgetExactBoundary(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inbound := seedSubInbound(t, "sub-boundary", "boundary", 44301, 0, `{"network":"tcp","security":"none"}`)
	if err := database.GetDB().Model(inbound).Update("remark", "r").Error; err != nil {
		t.Fatalf("set baseline remark: %v", err)
	}
	srv, _ := startTestSubServer(t, map[string]string{"subEncrypt": "false"})

	baseline, err := srv.RenderSubscriptionDownload(t.Context(), "sub-boundary", "standard", "https://sub.example.test/sub/")
	if err != nil {
		t.Fatalf("baseline render: %v", err)
	}
	delta := maxRenderedBytes - len(baseline)
	if delta <= 0 {
		t.Fatalf("baseline %d already at/over max %d", len(baseline), maxRenderedBytes)
	}
	exactRemark := "r" + strings.Repeat("r", delta)
	if err := database.GetDB().Model(inbound).Update("remark", exactRemark).Error; err != nil {
		t.Fatalf("set exact remark: %v", err)
	}
	body, err := srv.RenderSubscriptionDownload(t.Context(), "sub-boundary", "standard", "https://sub.example.test/sub/")
	if err != nil || len(body) != maxRenderedBytes {
		t.Fatalf("exact internal boundary = (%d bytes, %v), want %d bytes success", len(body), err, maxRenderedBytes)
	}

	if err := database.GetDB().Model(inbound).Update("remark", exactRemark+"r").Error; err != nil {
		t.Fatalf("set one-over remark: %v", err)
	}
	body, err = srv.RenderSubscriptionDownload(t.Context(), "sub-boundary", "standard", "https://sub.example.test/sub/")
	if !errors.Is(err, ErrSubscriptionPayloadTooLarge) || body != "" {
		t.Fatalf("one-over internal boundary = (%d bytes, %v), want empty ErrSubscriptionPayloadTooLarge", len(body), err)
	}
}
