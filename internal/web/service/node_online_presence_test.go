package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func TestNodePresenceFencesAndCoverage(t *testing.T) {
	for _, scenario := range []string{"fresh", "zero", "expired", "partial", "identity", "missing_guid", "detach", "move", "restart", "restore", "superseded"} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "presence.db")
			db := initNodeSnapshotDB(t, path)
			p := useOnlineTestProcess(t)
			svc := &InboundService{}
			node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "parent"}
			seedNodeRow(t, db, &node)
			createNodeInboundWithClient(t, db, node.Id, "n1-own", 42501, "shared")
			createNodeInboundWithClient(t, db, node.Id, "child-inbound", 42502, "shared")
			if err := db.Model(&model.Inbound{}).Where("tag = ?", "child-inbound").Update("origin_node_guid", "child").Error; err != nil {
				t.Fatal(err)
			}
			initial, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				"parent":  {Emails: []string{"shared", "shared", "unattached"}, Active: []string{"own"}},
				"child":   {Emails: []string{"shared"}, Active: []string{"child-inbound"}},
				"unbound": {Emails: []string{"unattached"}, Active: []string{"elsewhere"}},
			}}
			wantStatus := "fresh"
			wantEmails := []string{"shared"}
			expectRejected := false
			switch scenario {
			case "zero":
				report.Hosts = map[string]xray.NodeOnlineHost{"parent": {Emails: []string{}, Active: []string{}}}
				wantEmails = nil
			case "expired":
				report.Hosts = map[string]xray.NodeOnlineHost{"parent": {AgeMs: xray.NodeOnlineMaxAge.Milliseconds(), Emails: []string{"shared"}, Active: []string{"own"}}}
				wantStatus, wantEmails = "unknown", nil
			case "partial":
				report.Hosts["parent"] = xray.NodeOnlineHost{Emails: []string{"shared"}, Active: []string{"own", xray.PartialInboundActivityTag}}
				wantStatus = "unknown"
			case "identity":
				err = db.Model(&model.Node{}).Where("id = ?", node.Id).Update("port", 2219).Error
				expectRejected = true
			case "missing_guid":
				node.Guid = ""
				err = db.Model(&model.Node{}).Where("id = ?", node.Id).Update("guid", "").Error
				expectRejected = true
			case "detach":
				err = db.Where("1 = 1").Delete(&model.ClientInbound{}).Error
				expectRejected = true
			case "move":
				var ib model.Inbound
				if err := db.Where("tag = ?", "n1-own").First(&ib).Error; err != nil {
					t.Fatal(err)
				}
				job := model.InboundMoveJob{OperationID: "presence-move", InboundID: ib.Id, SourceNodeID: 1}
				err = db.Create(&job).Error
				expectRejected = true
			case "restart":
				p.InvalidateNodeOnlinePolls(node.Id)
				wantStatus, wantEmails = "", nil
			case "restore":
				err = database.InitDB(path)
				expectRejected = true
			case "superseded":
				if _, err := svc.BeginNodePresencePoll(t.Context(), node.Id); err != nil {
					t.Fatal(err)
				}
				wantStatus, wantEmails = "", nil
			}
			if err != nil {
				t.Fatal(err)
			}
			legacy := svc.BeginNodeOnlinePoll(node.Id)
			err = svc.PublishNodePresence(t.Context(), &node, initial, node.Guid, report, time.Now())
			if expectRejected {
				if !errors.Is(err, errStaleNodePresence) && !errors.Is(err, ErrIneligibleNodeSnapshot) {
					t.Fatalf("stale observation was not rejected: %v", err)
				}
				if got := p.GetOnlineClients(); len(got) != 0 {
					t.Fatalf("stale identities published: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if wantStatus != "" {
				svc.FailNodeOnlinePoll(legacy, "fetch")
			}
			sample := p.GetNodeOnlineObservations(time.Now())[node.Id]
			if got := p.GetOnlineClients(); (len(got) != 0 || len(wantEmails) != 0) && !reflect.DeepEqual(got, wantEmails) {
				t.Fatalf("online identities = %v, want %v", got, wantEmails)
			}
			if sample.Status != wantStatus {
				t.Fatalf("status %q, want %q (%+v)", sample.Status, wantStatus, sample)
			}
			if scenario == "fresh" {
				active := p.GetMergedActiveInboundTrees()
				if sample.Synced != 1 || sample.Total != 2 || !reflect.DeepEqual(active["parent"], []string{"n1-own"}) ||
					!reflect.DeepEqual(active["child"], []string{"child-inbound"}) {
					t.Fatalf("incorrect scoped coverage: sample=%+v active=%v", sample, active)
				}
			}
			if scenario == "zero" {
				active, present := p.GetMergedActiveInboundTrees()["parent"]
				if sample.Total != 0 || !present || active == nil || len(active) != 0 {
					t.Fatalf("missing explicit measured zero: %+v active=%#v", sample, active)
				}
			}
		})
	}
}

func TestNodePresenceSurvivesPostgresAccountingFailure(t *testing.T) {
	if os.Getenv("XUI_DB_TYPE") != database.DialectPostgres {
		t.Skip("requires PostgreSQL")
	}
	db, svc, snap, _ := sharedHomedSnapshotFixture(t, true)
	p := useOnlineTestProcess(t)
	startSerializedWriter(t)
	if err := db.Model(&model.Node{}).Where("id = ?", 1).Update("status", "online").Error; err != nil {
		t.Fatal(err)
	}
	node, err := (&NodeService{}).GetById(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`CREATE FUNCTION test_presence_conflict() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'test accounting conflict' USING ERRCODE = '40001'; END $$;
CREATE TRIGGER test_presence_conflict BEFORE INSERT OR UPDATE ON node_client_traffics
FOR EACH ROW EXECUTE FUNCTION test_presence_conflict()`).Error; err != nil {
		t.Fatal(err)
	}
	presence := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		node.Guid: {Emails: []string{"alias-client"}, Active: []string{}},
	}}
	snap.Inbounds[0].ClientStats[0].Up = 75
	var last int64
	for range 2 {
		poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		sent := time.Now().Truncate(time.Millisecond)
		if err := svc.PublishNodePresence(t.Context(), node, poll, node.Guid, presence, sent); err != nil {
			t.Fatal(err)
		}
		accounting := svc.BeginNodeOnlinePoll(node.Id)
		if _, err := svc.MergeOnlineNodeTraffic(t.Context(), node, snap, false, false, accounting, time.Now(), poll.move); !isNodeSerializationFailure(err) {
			t.Fatalf("expected real PostgreSQL 40001, got %v", err)
		}
		svc.FailNodeOnlinePoll(accounting, "merge")
		got := p.GetNodeOnlineObservations(time.Now())[node.Id]
		if got.Status != "fresh" || got.Synced != 1 || got.ObservedAt != sent.UnixMilli() || got.ObservedAt <= last {
			t.Fatalf("presence failed during accounting errors: %+v", got)
		}
		last = got.ObservedAt
	}
	assertUpDown(t, readTraffic(t, db, "alias-client"), 0, 0, "conflicted accounting rolled back")
}

func TestNodePresenceWriterFence(t *testing.T) {
	for _, editClient := range []bool{false, true} {
		t.Run(map[bool]string{false: "canceled", true: "client_changed"}[editClient], func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "writer-presence.db"))
			p := useOnlineTestProcess(t)
			startSerializedWriter(t)
			svc := &InboundService{}
			node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer"}
			seedNodeRow(t, db, &node)
			createNodeInboundWithClient(t, db, node.Id, "own", 42501, "present")
			report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				"peer": {Emails: []string{"present"}, Active: []string{"own"}},
			}}
			poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, time.Now()); err != nil {
				t.Fatal(err)
			}
			before := p.GetNodeOnlineObservations(time.Now())[node.Id]
			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			writer := make(chan error, 1)
			go func() {
				writer <- submitTrafficWriteBackground(func() error {
					close(entered)
					<-release
					return nil
				})
			}()
			waitTrafficWriterSignal(t, entered, "writer was not held")
			poll, err = svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- svc.PublishNodePresence(ctx, &node, poll, node.Guid, report, time.Now()) }()
			waitTrafficWriterQueued(t)
			if editClient {
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", "present").Update("email", "renamed").Error; err != nil {
					t.Fatal(err)
				}
				unblock()
				if err := waitTrafficWriterErr(t, result); !errors.Is(err, errStaleNodePresence) {
					t.Fatalf("changed client revision accepted: %v", err)
				}
				if online := p.GetOnlineClients(); len(online) != 0 {
					t.Fatalf("stale identity remained live: %+v", online)
				}
			} else {
				cancel()
				if err := waitTrafficWriterErr(t, result); !errors.Is(err, context.Canceled) {
					t.Fatalf("queued publication returned %v", err)
				}
				if after := p.GetNodeOnlineObservations(time.Now())[node.Id]; after != before || after.Synced != 1 {
					t.Fatalf("blocked writer discarded or refreshed the committed observation: before=%+v after=%+v", before, after)
				}
			}
			unblock()
			if err := waitTrafficWriterErr(t, writer); err != nil {
				t.Fatal(err)
			}
		})
	}
}
