package sub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestLargeSharedSubscriptionFetchRotates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		available int
		want      []int64
	}{
		{"idle", service.SubscriptionFetchLimit, []int64{256, 257}},
		{"backpressure", 128, []int64{128, 256, 257}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initSubFetchDB(t)
			db := database.GetDB()
			const subID = "large-shared"
			clients := make([]model.ClientRecord, service.SubscriptionFetchLimit+1)
			traffic := make([]xray.ClientTraffic, len(clients))
			links := make([]model.ClientExternalLink, len(clients))
			for i := range clients {
				email := fmt.Sprintf("shared-%03d@example.com", i)
				clients[i] = model.ClientRecord{Email: email, SubID: subID, Enable: true}
				traffic[i] = xray.ClientTraffic{Email: email, Enable: true}
			}
			if err := db.CreateInBatches(&clients, 100).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.CreateInBatches(&traffic, 100).Error; err != nil {
				t.Fatal(err)
			}
			for i, client := range clients {
				links[i] = model.ClientExternalLink{
					ClientId: client.Id, Kind: model.ExternalLinkKindLink,
					Value: fmt.Sprintf("vless://11111111-1111-4111-8111-111111%06d@example.com:443?type=tcp#shared", i),
				}
			}
			if err := db.CreateInBatches(&links, 100).Error; err != nil {
				t.Fatal(err)
			}

			controller := &SUBController{subService: NewSubService("")}
			t.Cleanup(service.StopTrafficWriter)
			for i, want := range tc.want {
				request := controller.subService.ForRequest("panel.example")
				request.fetchObservation = controller.fetchCursors.observe(subID)
				rendered, _, _, _, err := request.getSubs(subID)
				if err != nil || len(rendered) != len(clients) {
					t.Fatalf("rendered %d links for %d clients: %v", len(rendered), len(clients), err)
				}
				obs := request.fetchObservation
				if len(obs.identities) != service.SubscriptionFetchLimit || obs.omitted != 1 {
					t.Fatalf("window selected %d identities and deferred %d", len(obs.identities), obs.omitted)
				}

				service.StartTrafficWriter()
				release := func() {}
				if tc.available != service.SubscriptionFetchLimit {
					release = blockSubscriptionFetchWriter(t, db, obs.generation, service.SubscriptionFetchLimit-tc.available)
				}
				ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
				ctx.Request = httptest.NewRequest(http.MethodGet, "/sub/"+subID, nil)
				ctx.Status(http.StatusOK)
				controller.recordSubscriptionFetch(ctx, obs)
				release()
				service.StopTrafficWriter()

				var count int64
				if err := db.Model(&xray.ClientTraffic{}).Where("last_sub_fetch > 0").Count(&count).Error; err != nil {
					t.Fatal(err)
				}
				if count != want {
					t.Fatalf("after fetch %d recorded %d clients, want %d", i+1, count, want)
				}
			}
		})
	}
}

// Occupy real queue capacity while a first timestamp batch waits at the SQL boundary.
func blockSubscriptionFetchWriter(t *testing.T, db *gorm.DB, generation uint64, occupied int) func() {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	const hook = "test:hold_subscription_timestamp_flush"
	var first sync.Once
	err := db.Callback().Row().Before("gorm:row").Register(hook, func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "WITH observations") {
			first.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unblock)
	testIdentity := func(id int) service.SubscriptionFetchIdentity {
		return service.SubscriptionFetchIdentity{ClientID: id, Email: "pressure@example.com", SubID: "pressure", Revision: "fixture"}
	}
	service.QueueSubscriptionFetch(t.Context(), generation, []service.SubscriptionFetchIdentity{testIdentity(10000)}, 1, 0)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timestamp writer did not reach the blocked batch")
	}
	pressure := make([]service.SubscriptionFetchIdentity, occupied)
	for i := range pressure {
		pressure[i] = testIdentity(10001 + i)
	}
	if last := service.QueueSubscriptionFetch(t.Context(), generation, pressure, 1, 0); last != pressure[len(pressure)-1].ClientID {
		t.Fatalf("could not fill the test backlog, last admitted ID %d", last)
	}
	return func() {
		unblock()
		service.StopTrafficWriter()
		if err := db.Callback().Row().Remove(hook); err != nil {
			t.Fatal(err)
		}
	}
}
