package job

import (
	"fmt"
	"testing"
	"time"

	"github.com/op/go-logging"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// The tick that renews a client while the core API is out of reach is the only one that knows the core
// still lacks it: a job dropping the request left the renewed client without a connection.
func TestNodeSyncRequestsTheRestartItsMaintenanceNeeds(t *testing.T) {
	xuilogger.InitLogger(logging.ERROR)
	initNodeConfigSyncTestDB(t)
	service.StartTrafficWriter()
	t.Cleanup(service.StopTrafficWriter)
	previous := runtime.GetManager()
	runtime.SetManager(runtime.NewManager(runtime.LocalDeps{APIPort: func() int { return 0 }, SetNeedRestart: func() {}}))
	t.Cleanup(func() { runtime.SetManager(previous) })

	db := database.GetDB()
	const email, uuid = "renewed@x", "5f3a2c1e-7b44-4d0e-9a55-0000000000aa"
	ended := time.Now().Add(-time.Second).UnixMilli()
	ib := &model.Inbound{
		UserId: 1, Tag: "local", Enable: true, Port: 42001, Protocol: model.VLESS,
		Settings: fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"enable":false,"expiryTime":%d,"reset":30}],"decryption":"none"}`, uuid, email, ended),
	}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&service.ClientService{}).SyncInbound(db, ib.Id, []model.Client{{ID: uuid, Email: email, ExpiryTime: ended, Reset: 30}}); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		db.Model(&model.ClientRecord{}).Where("email = ?", email).UpdateColumn("updated_at", ended+500).Error,
		db.Where("email = ?", email).Delete(&xray.ClientTraffic{}).Error,
		db.Create(&xray.ClientTraffic{InboundId: ib.Id, Email: email, ExpiryTime: ended, Reset: 30}).Error,
		db.Model(&xray.ClientTraffic{}).Where("email = ?", email).Update("enable", false).Error,
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	xrayService := &service.XrayService{}
	xrayService.IsNeedRestartAndSetFalse()
	t.Cleanup(func() { xrayService.IsNeedRestartAndSetFalse() })

	NewNodeTrafficSyncJob().maintainTraffic([]*model.Node{{Id: 1, Enable: true}})

	var renewed xray.ClientTraffic
	if err := db.Where("email = ?", email).Take(&renewed).Error; err != nil {
		t.Fatal(err)
	}
	if !renewed.Enable || renewed.ExpiryTime <= ended {
		t.Fatalf("setup: the client was not renewed: %+v", renewed)
	}
	if !xrayService.IsNeedRestartAndSetFalse() {
		t.Fatal("the core was never asked to load the renewed client")
	}
}
