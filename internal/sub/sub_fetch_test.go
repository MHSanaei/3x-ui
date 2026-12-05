package sub

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestRecordSubscriptionFetch(t *testing.T) {
	for _, format := range []string{"links", "json", "clash"} {
		t.Run(format, func(t *testing.T) {
			initSubFetchDB(t)
			seedSubInbound(t, "sub-alpha", "alpha", 9441, 0, wsTLSStream)
			seedSubInbound(t, "sub-alpha", "shared", 9442, 0, wsTLSStream)
			seedSubInbound(t, "sub-other", "other", 9443, 0, wsTLSStream)
			base := NewSubService("")
			controller := &SUBController{subService: base}
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodGet, "http://panel.example/sub/sub-alpha", nil)
			ctx.Params = gin.Params{{Key: "subid", Value: "sub-alpha"}}
			db := database.GetDB()
			for _, email := range []string{"alpha@e", "shared@e", "other@e"} {
				if err := db.Create(&xray.ClientTraffic{Email: email, Enable: true}).Error; err != nil {
					t.Fatal(err)
				}
			}
			service.StartTrafficWriter()
			t.Cleanup(service.StopTrafficWriter)
			observation := controller.fetchCursors.observe("sub-alpha")
			switch format {
			case "links":
				request := base.ForRequest("panel.example")
				request.fetchObservation = observation
				if links, _, _, _, err := request.getSubs("sub-alpha"); err != nil || len(links) == 0 {
					t.Fatalf("links: %v, %v", links, err)
				}
			case "json":
				jsonService := NewSubJsonService("", "", "", "", base)
				if body, _, err := jsonService.getJSON("sub-alpha", "panel.example", true, observation); err != nil || body == "" {
					t.Fatalf("JSON did not render: %v", err)
				}
			case "clash":
				clashService := NewSubClashService(false, "", false, base)
				if body, _, err := clashService.getClash("sub-alpha", "panel.example", false, observation); err != nil || body == "" {
					t.Fatalf("Clash did not render: %v", err)
				}
			}
			if len(observation.identities) != 2 {
				t.Fatalf("observed %d identities, want two shared clients", len(observation.identities))
			}
			ctx.Status(http.StatusNotFound)
			controller.recordSubscriptionFetch(ctx, observation)
			service.StopTrafficWriter()
			assertSubFetches(t, map[string]bool{"alpha@e": false, "shared@e": false, "other@e": false})

			service.StartTrafficWriter()
			ctx.Status(http.StatusOK)
			controller.recordSubscriptionFetch(ctx, observation)
			service.StopTrafficWriter()
			assertSubFetches(t, map[string]bool{"alpha@e": true, "shared@e": true, "other@e": false})
		})
	}
}

func assertSubFetches(t *testing.T, expected map[string]bool) {
	t.Helper()
	for email, recorded := range expected {
		var traffic xray.ClientTraffic
		if err := database.GetDB().Where("email = ?", email).First(&traffic).Error; err != nil {
			t.Fatal(err)
		}
		if (traffic.LastSubFetch != 0) != recorded {
			t.Errorf("email=%q timestamp=%d, want recorded=%t", email, traffic.LastSubFetch, recorded)
		}
	}
}

func initSubFetchDB(t *testing.T) {
	t.Helper()
	cleanup, err := testpg.IsolatePackage("subscription_fetch")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	initSubDB(t)
}
