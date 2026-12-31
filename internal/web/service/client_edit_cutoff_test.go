package service

import (
	"context"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// slowPushRuntime runs meanwhile while the edit waits for the node.
type slowPushRuntime struct {
	fakeNodeRuntime
	meanwhile func()
}

func (r *slowPushRuntime) UpdateUser(ctx context.Context, ib *model.Inbound, oldEmail string, c model.Client) (runtime.ClientApplyResult, error) {
	if r.meanwhile != nil {
		r.meanwhile()
	}
	return r.fakeNodeRuntime.UpdateUser(ctx, ib, oldEmail, c)
}

// A client reaches its quota while an edit of its comment waits for a node. A reset finds the clients to bring back
// by their record, which therefore has to say off like everything else.
func TestQuotaReachedDuringAnEditStands(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)
	mgr := useTestRuntimeManager(t)
	db := database.GetDB()
	slow := &slowPushRuntime{}
	ids := append(fanoutNodeInbounds(t, mgr, slow, 1, 47400), mkInbound(t, 47450, model.VLESS, `{"clients":[]}`).Id)
	client := model.Client{Email: "erin", ID: "abababab-1111-2222-3333-444444444444", SubID: "sub-erin", Enable: true, TotalGB: 1000}
	if _, err := (&ClientService{}).Create(&InboundService{}, &ClientCreatePayload{Client: client, InboundIds: ids}); err != nil {
		t.Fatal(err)
	}
	states := func() []bool {
		var row xray.ClientTraffic
		if err := db.Take(&row, "email = ?", "erin").Error; err != nil {
			t.Fatal(err)
		}
		return []bool{
			lookupClientRecord(t, "erin").Enable, row.Enable,
			inboundClientByEmail(t, ids[0], "erin").Enable, inboundClientByEmail(t, ids[1], "erin").Enable,
		}
	}
	counted := make(chan error, 1)
	slow.meanwhile = func() {
		slow.meanwhile = nil
		go func() {
			_, _, err := (&InboundService{}).AddTraffic(nil, []*xray.ClientTraffic{{Email: "erin", Up: 1100}})
			counted <- err
		}()
		for deadline := time.Now().Add(10 * time.Second); states()[1]; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Error("the quota did not cut the client off")
				return
			}
		}
	}
	client.Comment = "paid"
	if _, err := (&ClientService{}).Update(&InboundService{}, lookupClientRecord(t, "erin").Id, client, 0); err != nil {
		t.Fatal(err)
	}
	if err := <-counted; err != nil {
		t.Fatal(err)
	}
	for i, on := range states() {
		if on {
			t.Errorf("%s says on for a client over its quota", []string{"the record", "the usage row", "the node's inbound", "the local inbound"}[i])
		}
	}
	if got := lookupClientRecord(t, "erin").Comment; got != "paid" {
		t.Errorf("the edit stored the comment %q", got)
	}
	if _, _, err := (&ClientService{}).BulkResetTrafficWithRestart(&InboundService{}, []string{"erin"}); err != nil {
		t.Fatal(err)
	}
	for i, on := range states() {
		if !on {
			t.Errorf("after the reset %s says off", []string{"the record", "the usage row", "the node's inbound", "the local inbound"}[i])
		}
	}
}
