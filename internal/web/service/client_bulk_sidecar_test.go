package service

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// sidecarRuntime keeps the settings of every inbound that was applied as a whole.
type sidecarRuntime struct {
	recordingBatchRuntime
	appliedMu sync.Mutex
	applied   []string
}

func (r *sidecarRuntime) UpdateInbound(_ context.Context, _, next *model.Inbound) error {
	r.appliedMu.Lock()
	defer r.appliedMu.Unlock()
	r.applied = append(r.applied, next.Settings)
	return nil
}

// MTProto, AmneziaWG and TUIC serve outside Xray: until their inbound is applied again, a client that was
// taken off it goes on being served.
func TestBulkRemovalReachesTheSidecarAtOnce(t *testing.T) {
	const gone, stays = "gone@sidecar", "stays@sidecar"
	removals := map[string]func(inboundID int) error{
		"detach": func(inboundID int) error {
			_, _, err := (&ClientService{}).BulkDetach(&InboundService{}, []string{gone}, []int{inboundID})
			return err
		},
		"delete": func(int) error {
			_, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{gone}, false)
			return err
		},
	}
	for name, remove := range removals {
		for i, proto := range []model.Protocol{model.MTProto, model.AmneziaWG, model.TUIC} {
			t.Run(name+" "+string(proto), func(t *testing.T) {
				setupBulkDB(t)
				rt := &sidecarRuntime{}
				useTestRuntimeManager(t).SetLocalRuntimeOverride(rt)
				clients := make([]model.Client, 0, 2)
				for j, email := range []string{gone, stays} {
					priv, pub := wgTestKeypair(t, byte(0x41+j))
					clients = append(clients, model.Client{
						Email: email, SubID: "sub-" + email, Enable: true, ID: fmt.Sprintf("11111111-1111-1111-1111-11111111111%d", j),
						Password: "p", Secret: model.GenerateFakeTLSSecret("example.com"), PrivateKey: priv, PublicKey: pub,
						AllowedIPs: []string{fmt.Sprintf("10.8.1.%d/32", j+2)},
					})
				}
				ib := mkInbound(t, 52201+i, proto, clientsSettings(t, clients))
				if err := (&ClientService{}).SyncInbound(nil, ib.Id, clients); err != nil {
					t.Fatal(err)
				}
				for _, c := range clients {
					mkTraffic(t, ib.Id, c.Email, 1, 1, 0, 0, true)
				}
				if err := remove(ib.Id); err != nil {
					t.Fatal(err)
				}
				if len(rt.applied) != 1 || strings.Contains(rt.applied[0], gone) || !strings.Contains(rt.applied[0], stays) {
					t.Fatalf("applied %d times with %v, want once without %s", len(rt.applied), rt.applied, gone)
				}
			})
		}
	}
}

func TestBulkDetachReadsDoNotGrowWithTheClients(t *testing.T) {
	setupBulkDB(t)
	svc := &ClientService{}
	const count = 12
	clients := make([]model.Client, 0, count)
	emails := make([]string, 0, count)
	for i := range count {
		clients = append(clients, model.Client{Email: fmt.Sprintf("many%d@detach", i), SubID: fmt.Sprintf("sub-many%d", i), ID: fmt.Sprintf("11111111-1111-1111-1111-1111111111%02d", i), Enable: true})
		emails = append(emails, clients[i].Email)
	}
	ib := mkInbound(t, 52211, model.VLESS, clientsSettings(t, clients))
	if err := svc.SyncInbound(nil, ib.Id, clients); err != nil {
		t.Fatal(err)
	}
	db := database.GetDB()
	reads := 0
	if err := db.Callback().Query().After("gorm:query").Register("count_detach_reads", func(tx *gorm.DB) {
		if table := tx.Statement.Table; table == "clients" || table == "client_inbounds" || table == "client_traffics" {
			reads++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove("count_detach_reads") })
	res, _, err := svc.BulkDetach(&InboundService{}, append([]string{"nobody@detach"}, emails...), []int{ib.Id})
	if err != nil || len(res.Detached) != count || len(res.Errors) != 1 || !strings.Contains(res.Errors[0], "nobody@detach") {
		t.Fatalf("BulkDetach = %+v, %v", res, err)
	}
	if reads >= count {
		t.Fatalf("%d reads to detach %d clients, want a number that does not grow with them", reads, count)
	}
}
