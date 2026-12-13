package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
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
				wantStatus, wantEmails = "", nil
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
			attempt, err := svc.PublishNodePresence(t.Context(), &node, initial, node.Guid, report, time.Now())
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
			if scenario == "expired" && attempt.Outcome != xray.PresenceExpired {
				t.Fatalf("expired first sample outcome = %q", attempt.Outcome)
			}
			if wantStatus != "" || scenario == "expired" {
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
		if _, err := svc.PublishNodePresence(t.Context(), node, poll, node.Guid, presence, sent); err != nil {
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
	for _, scenario := range []string{"canceled", "deadline", "client_changed"} {
		t.Run(scenario, func(t *testing.T) {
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
			sent := time.Now().Truncate(time.Millisecond)
			attempt, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, sent)
			if err != nil || attempt.Outcome != xray.PresenceComplete || !attempt.SampleAt.Equal(sent) {
				t.Fatalf("initial presence: %+v, err=%v", attempt, err)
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
			lifetime := t.Context()
			if scenario == "deadline" {
				var stop context.CancelFunc
				lifetime, stop = context.WithTimeout(t.Context(), 1500*time.Millisecond)
				defer stop()
			}
			ctx, cancel := context.WithCancel(lifetime)
			defer cancel()
			type publishResult struct {
				attempt NodePresenceAttempt
				err     error
			}
			result := make(chan publishResult, 1)
			go func() {
				attempt, err := svc.PublishNodePresence(ctx, &node, poll, node.Guid, report, time.Now())
				result <- publishResult{attempt, err}
			}()
			waitTrafficWriterQueued(t)
			receive := func() publishResult {
				t.Helper()
				select {
				case got := <-result:
					return got
				case <-time.After(5 * time.Second):
					t.Fatal("presence did not complete")
					return publishResult{}
				}
			}
			if scenario == "client_changed" {
				if err := db.Model(&model.ClientRecord{}).Where("email = ?", "present").Update("email", "renamed").Error; err != nil {
					t.Fatal(err)
				}
				unblock()
				got := receive()
				if !errors.Is(got.err, errStaleNodePresence) || got.attempt.Phase != "recheck" || got.attempt.Outcome != "scope_changed" {
					t.Fatalf("changed client revision: %+v", got)
				}
				if online := p.GetOnlineClients(); len(online) != 0 {
					t.Fatalf("stale identity remained live: %+v", online)
				}
			} else {
				admin := &trafficWriteRequest{apply: func() error { return nil }, done: make(chan error, 1)}
				if queued, err := enqueueTrafficWrite(t.Context(), admin, writerAdmin); err != nil || !queued {
					t.Fatalf("queue admin write: %t, %v", queued, err)
				}
				expected := context.Canceled
				if scenario == "deadline" {
					expected = context.DeadlineExceeded
				} else {
					cancel()
				}
				got := receive()
				if !errors.Is(got.err, expected) || got.attempt.Phase != "writer_wait" || string(got.attempt.Outcome) != scenario ||
					got.attempt.Matched != 1 || got.attempt.WriterWait <= 0 || got.attempt.Recheck != 0 {
					t.Fatalf("fresh report was not classified as a queue omission: %+v", got)
				}
				t.Logf("outcome=%s writer_wait_ms=%d matched=%d", got.attempt.Outcome, got.attempt.WriterWait.Milliseconds(), got.attempt.Matched)
				if after := p.GetNodeOnlineObservations(time.Now())[node.Id]; after != before || after.Synced != 1 {
					t.Fatalf("blocked writer discarded or refreshed the committed observation: before=%+v after=%+v", before, after)
				}
				stale := p.GetNodeOnlineObservations(sent.Add(xray.NodeOnlineMaxAge))[node.Id]
				if stale.Status != "stale" || stale.ObservedAt != before.ObservedAt {
					t.Fatalf("unchanged sample failed to age into stale: %+v", stale)
				}
				unblock()
				if err := waitTrafficWriterErr(t, admin.done); err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			if err := waitTrafficWriterErr(t, writer); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNodePresenceFairAdmissionAndHardening(t *testing.T) {
	t.Run("fair_admission_under_backlog", func(t *testing.T) {
		db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "presence-fair.db"))
		p := useOnlineTestProcess(t)
		startSerializedWriter(t)
		svc := &InboundService{}
		node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer"}
		seedNodeRow(t, db, &node)
		createNodeInboundWithClient(t, db, node.Id, "own", 42511, "present")
		report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"peer": {Emails: []string{"present"}, Active: []string{"own"}},
		}}

		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		holder := make(chan error, 1)
		go func() {
			holder <- submitTrafficWriteBackground(func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		waitTrafficWriterSignal(t, entered, "holder did not enter writer")

		var eventsMu sync.Mutex
		var events []string
		record := func(name string) {
			eventsMu.Lock()
			events = append(events, name)
			eventsMu.Unlock()
		}
		adminChs := make([]chan error, 3)
		for i := range adminChs {
			ch := make(chan error, 1)
			adminChs[i] = ch
			label := "admin"
			req := &trafficWriteRequest{apply: func() error { record(label); return nil }, done: ch}
			if queued, err := enqueueTrafficWrite(t.Context(), req, writerAdmin); err != nil || !queued {
				t.Fatalf("queue admin: %t %v", queued, err)
			}
		}
		allowAccounting := make(chan struct{})
		releaseAccounting := sync.OnceFunc(func() { close(allowAccounting) })
		defer releaseAccounting()
		bgDone := make(chan error, 1)
		bgReq := &trafficWriteRequest{apply: func() error {
			<-allowAccounting
			record("accounting")
			return nil
		}, done: bgDone}
		if queued, err := enqueueTrafficWrite(t.Context(), bgReq, writerAccounting); err != nil || !queued {
			t.Fatalf("queue accounting: %t %v", queued, err)
		}

		poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		sent := time.Now().Truncate(time.Millisecond)
		type publishRes struct {
			attempt NodePresenceAttempt
			err     error
		}
		pubCh := make(chan publishRes, 1)
		go func() {
			attempt, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, sent)
			pubCh <- publishRes{attempt, err}
		}()
		for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < 1 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		if len(twPresenceQueue) != 1 {
			t.Fatal("presence did not enqueue on fair lane")
		}
		unblock()
		// Presence must complete via fair admission even while the earlier queued accounting write is blocked.
		var got publishRes
		select {
		case got = <-pubCh:
		case <-time.After(3 * time.Second):
			releaseAccounting()
			t.Fatal("presence waited behind earlier queued accounting write")
		}
		releaseAccounting()
		if got.err != nil || got.attempt.Outcome != xray.PresenceComplete || !got.attempt.SampleAt.Equal(sent) {
			t.Fatalf("fair admission publication = %+v, err=%v", got.attempt, got.err)
		}
		for _, ch := range append(adminChs, bgDone, holder) {
			if err := waitTrafficWriterErr(t, ch); err != nil {
				t.Fatal(err)
			}
		}
		obs := p.GetNodeOnlineObservations(time.Now())[node.Id]
		if obs.Status != "fresh" || obs.ObservedAt != sent.UnixMilli() || obs.Synced != 1 {
			t.Fatalf("published observation = %+v", obs)
		}
		eventsMu.Lock()
		gotEvents := slices.Clone(events)
		eventsMu.Unlock()
		if !slices.Contains(gotEvents, "accounting") || len(gotEvents) != 4 {
			t.Fatalf("admin or accounting writes did not complete: %v", gotEvents)
		}
	})

	for _, mutation := range []string{"panel_guid", "cloned_guid", "alias_change", "direct_sql_revision"} {
		t.Run(mutation, func(t *testing.T) {
			db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "presence-"+mutation+".db"))
			p := useOnlineTestProcess(t)
			startSerializedWriter(t)
			mgr := runtime.NewManager(runtime.LocalDeps{})
			runtime.SetManager(mgr)
			t.Cleanup(func() { runtime.SetManager(nil) })

			svc := &InboundService{}
			node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer-guid", Scheme: "http", BasePath: "/", ApiToken: "tok", AllowPrivateAddress: true}
			seedNodeRow(t, db, &node)
			createNodeInboundWithClient(t, db, node.Id, "n1-own", 42512, "present")
			var ib model.Inbound
			if err := db.Where("tag = ?", "n1-own").First(&ib).Error; err != nil {
				t.Fatal(err)
			}
			var remote *runtime.Remote
			if mutation == "alias_change" {
				var err error
				remote, err = mgr.RemoteFor(&node)
				if err != nil {
					t.Fatal(err)
				}
				remote.AdoptInboundAlias(&ib, runtime.RemoteInboundOption{Id: 7, Tag: "deployed-alias"})
			}
			report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				"peer-guid": {Emails: []string{"present"}, Active: []string{"deployed-alias"}},
			}}
			if mutation != "alias_change" {
				report.Hosts["peer-guid"] = xray.NodeOnlineHost{Emails: []string{"present"}, Active: []string{"own"}}
			}

			entered, release := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			holder := make(chan error, 1)
			go func() {
				holder <- submitTrafficWriteBackground(func() error {
					close(entered)
					<-release
					return nil
				})
			}()
			waitTrafficWriterSignal(t, entered, "holder did not acquire writer")

			poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			type publishRes struct {
				attempt NodePresenceAttempt
				err     error
			}
			pubCh := make(chan publishRes, 1)
			go func() {
				attempt, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, time.Now())
				pubCh <- publishRes{attempt, err}
			}()
			for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < 1 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			}
			if len(twPresenceQueue) != 1 {
				t.Fatal("presence did not reach writer_wait after prepare")
			}

			switch mutation {
			case "panel_guid":
				if err := db.Create(&model.Setting{Key: "panelGuid", Value: node.Guid}).Error; err != nil {
					if err := db.Model(&model.Setting{}).Where("key = ?", "panelGuid").Update("value", node.Guid).Error; err != nil {
						t.Fatal(err)
					}
				}
			case "cloned_guid":
				clone := model.Node{Id: 2, Name: "clone-peer", Address: "127.0.0.2", Port: 2096, Enable: true, Status: "online", Guid: node.Guid}
				seedNodeRow(t, db, &clone)
			case "alias_change":
				remote.ForgetInbound("n1-own")
			case "direct_sql_revision":
				if err := db.Exec("UPDATE inbound_membership_revisions SET revision = 'invalid-token' WHERE inbound_id = ?", ib.Id).Error; err != nil {
					t.Fatal(err)
				}
			}
			unblock()
			got := <-pubCh
			if err := waitTrafficWriterErr(t, holder); err != nil {
				t.Fatal(err)
			}
			if !errors.Is(got.err, errStaleNodePresence) || got.attempt.Phase != "recheck" || got.attempt.Outcome != "scope_changed" {
				t.Fatalf("%s was not rejected in recheck: attempt=%+v err=%v", mutation, got.attempt, got.err)
			}
			if live := p.GetOnlineClients(); len(live) != 0 {
				t.Fatalf("%s leaked live identities: %v", mutation, live)
			}
		})
	}

	t.Run("rollback_and_invalid_utf8_and_in_flight_expiry", func(t *testing.T) {
		db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "presence-hardening.db"))
		p := useOnlineTestProcess(t)
		startSerializedWriter(t)
		svc := &InboundService{}
		node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer"}
		seedNodeRow(t, db, &node)
		createNodeInboundWithClient(t, db, node.Id, "n1-own", 42513, "present")

		// A rolled-back mutation must not invalidate a fresh poll.
		poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		errRollback := errors.New("intentional rollback")
		if err := db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&model.ClientRecord{}).Where("email = ?", "present").Update("email", "temp-renamed").Error; err != nil {
				return err
			}
			return errRollback
		}); !errors.Is(err, errRollback) {
			t.Fatalf("rollback tx = %v", err)
		}
		// NUL / invalid UTF-8 entries must not break PostgreSQL while preserving raw reported total.
		sent := time.Now().Truncate(time.Millisecond)
		report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"peer": {Emails: []string{"present", "bad\x00email", "\xff\xfe"}, Active: []string{"own"}},
		}}
		attempt, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, sent)
		if err != nil || attempt.Outcome != xray.PresenceComplete {
			t.Fatalf("publish after rollback + invalid UTF-8 = %+v, err=%v", attempt, err)
		}
		baseline := p.GetNodeOnlineObservations(time.Now())[node.Id]
		if baseline.Status != "fresh" || baseline.Synced != 1 || baseline.Total != 3 || baseline.ObservedAt != sent.UnixMilli() {
			t.Fatalf("baseline observation = %+v", baseline)
		}

		for _, partial := range []bool{false, true} {
			oldPoll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
			if err != nil {
				t.Fatal(err)
			}
			host := xray.NodeOnlineHost{AgeMs: xray.NodeOnlineMaxAge.Milliseconds(), Emails: []string{}, Active: []string{}}
			if partial {
				host.Active = nil
			}
			old := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				"peer": host, "unauthorized-younger-host": {Emails: []string{"foreign"}, Active: []string{"foreign"}},
			}}
			attempt, err := svc.PublishNodePresence(t.Context(), &node, oldPoll, node.Guid, old, time.Now())
			if err != nil || attempt.Outcome != xray.PresenceExpired {
				t.Fatalf("expiry before preparation: attempt=%+v err=%v", attempt, err)
			}
			if after := p.GetNodeOnlineObservations(time.Now())[node.Id]; after != baseline {
				t.Fatalf("already expired report mutated prior observation: got=%+v want=%+v", after, baseline)
			}
			if live := p.GetOnlineClients(); !slices.Equal(live, []string{"present"}) || p.GetNodeOnlineTotals()[node.Id] != 3 {
				t.Fatalf("expired report changed live clients/totals: %v %v", live, p.GetNodeOnlineTotals())
			}
		}

		// A sample crossing 15s during writer_wait must return PresenceExpired without overwriting baseline.
		entered, release := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		holder := make(chan error, 1)
		go func() {
			holder <- submitTrafficWriteBackground(func() error {
				close(entered)
				<-release
				return nil
			})
		}()
		waitTrafficWriterSignal(t, entered, "holder did not acquire writer")

		nearPoll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		nearReport := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"peer": {AgeMs: xray.NodeOnlineMaxAge.Milliseconds() - 60, Emails: []string{}, Active: []string{}},
		}}
		type publishRes struct {
			attempt NodePresenceAttempt
			err     error
		}
		expCh := make(chan publishRes, 1)
		go func() {
			a, e := svc.PublishNodePresence(t.Context(), &node, nearPoll, node.Guid, nearReport, time.Now())
			expCh <- publishRes{a, e}
		}()
		for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < 1 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		time.Sleep(80 * time.Millisecond)
		unblock()
		exp := <-expCh
		if err := waitTrafficWriterErr(t, holder); err != nil {
			t.Fatal(err)
		}
		if exp.err != nil || exp.attempt.Outcome != xray.PresenceExpired {
			t.Fatalf("in-flight expiry = %+v, err=%v", exp.attempt, exp.err)
		}
		if after := p.GetNodeOnlineObservations(time.Now())[node.Id]; after != baseline {
			t.Fatalf("in-flight expired report mutated prior observation: got=%+v want=%+v", after, baseline)
		}
		if live := p.GetOnlineClients(); !slices.Equal(live, []string{"present"}) {
			t.Fatalf("in-flight expired report mutated live tree: %v", live)
		}
	})
}

func TestNodePresenceReplacementDoesNotDropItsFirstQueuedPoll(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "presence-new-process.db"))
	old := useOnlineTestProcess(t)
	startSerializedWriter(t)
	node := model.Node{Id: 1, Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "peer"}
	seedNodeRow(t, db, &node)
	createNodeInboundWithClient(t, db, node.Id, "n1-own", 42519, "present")
	svc := &InboundService{}
	for range 100 {
		old.BeginNodeOnlinePresencePoll(node.Id)
	}
	first, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWrite(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, entered, "holder did not acquire writer")

	type result struct {
		attempt NodePresenceAttempt
		err     error
	}
	publish := func(poll NodePresencePoll) <-chan result {
		done := make(chan result, 1)
		go func() {
			report := &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
				"peer": {Emails: []string{"present"}, Active: []string{"own"}},
			}}
			a, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, time.Now())
			done <- result{a, err}
		}()
		return done
	}
	waitQueued := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < want && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		}
		if got := len(twPresenceQueue); got != want {
			t.Fatalf("queued presence=%d, want %d", got, want)
		}
	}
	older := publish(first)
	waitQueued(1)
	replacement := useOnlineTestProcess(t)
	next, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	newer := publish(next)
	waitQueued(2)
	unblock()
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	if got := <-older; got.err != nil || got.attempt.Outcome != xray.PresenceProcessChanged {
		t.Fatalf("old process outcome = %+v", got)
	}
	if got := <-newer; got.err != nil || got.attempt.Outcome != xray.PresenceComplete {
		t.Fatalf("replacement process outcome = %+v", got)
	}
	if live := replacement.GetOnlineClients(); !slices.Equal(live, []string{"present"}) {
		t.Fatalf("replacement process lost the first publication: %v", live)
	}
}

func TestNodePresenceExpiredOwnPreservesAuthorizedRelay(t *testing.T) {
	db := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "presence-relay-expiry.db"))
	p := useOnlineTestProcess(t)
	startSerializedWriter(t)
	svc := &InboundService{}
	node := model.Node{Id: 1, Name: "parent-relay", Address: "127.0.0.1", Port: 2096, Enable: true, Status: "online", Guid: "parent"}
	seedNodeRow(t, db, &node)
	createNodeInboundWithClient(t, db, node.Id, "n1-own", 42521, "own-user")
	createNodeInboundWithClient(t, db, node.Id, "child-inbound", 42522, "child-user")
	if err := db.Model(&model.Inbound{}).Where("tag = ?", "child-inbound").Update("origin_node_guid", "child").Error; err != nil {
		t.Fatal(err)
	}

	publish := func(report *xray.NodeOnlineReport, sent time.Time) NodePresenceAttempt {
		t.Helper()
		poll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		attempt, err := svc.PublishNodePresence(t.Context(), &node, poll, node.Guid, report, sent)
		if err != nil {
			t.Fatalf("PublishNodePresence: %v (%+v)", err, attempt)
		}
		return attempt
	}

	// 1. Establish fresh baseline for own + authorized descendant.
	baseSent := time.Now().Truncate(time.Millisecond)
	baseAttempt := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"parent": {Emails: []string{"own-user", "unattached"}, Active: []string{"own"}},
		"child":  {AgeMs: 1000, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
	}}, baseSent)
	if baseAttempt.Outcome != xray.PresenceComplete {
		t.Fatalf("baseline outcome = %s", baseAttempt.Outcome)
	}
	baseline := p.GetNodeOnlineObservations(time.Now())[node.Id]
	if baseline.Status != "fresh" || baseline.ObservedAt != baseSent.UnixMilli() || baseline.Total != 2 {
		t.Fatalf("baseline observation = %+v", baseline)
	}

	// 2. Expired complete own + unauthorized younger host must not mutate baseline or leak unauthorized origin.
	unauth := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"parent":  {AgeMs: xray.NodeOnlineMaxAge.Milliseconds(), Emails: []string{"own-user"}, Active: []string{"own"}},
		"unbound": {AgeMs: 0, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
	}}, time.Now())
	if unauth.Outcome != xray.PresenceExpired {
		t.Fatalf("expired own + unauthorized host outcome = %s, want %s", unauth.Outcome, xray.PresenceExpired)
	}
	if after := p.GetNodeOnlineObservations(time.Now())[node.Id]; after != baseline {
		t.Fatalf("expired own + unauthorized host mutated baseline: got=%+v want=%+v", after, baseline)
	}
	if total := p.GetNodeOnlineTotals()[node.Id]; total != 2 {
		t.Fatalf("expired own + unauthorized host mutated own total: %d", total)
	}
	if forwarded := p.NodeOnlineReport("master", time.Now(), 30_000); len(forwarded.Hosts["unbound"].Emails) != 0 {
		t.Fatalf("unauthorized host leaked into relay report: %+v", forwarded)
	}

	// 3. Expired complete own before prepare + fresh authorized descendant keeps only descendant live.
	preExp := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"parent":  {AgeMs: xray.NodeOnlineMaxAge.Milliseconds(), Emails: []string{"own-user"}, Active: []string{"own"}},
		"child":   {AgeMs: 2000, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
		"unbound": {AgeMs: 0, Emails: []string{"own-user"}, Active: []string{"own"}},
	}}, time.Now())
	if preExp.Outcome != xray.PresenceExpired {
		t.Fatalf("expired complete own + fresh child outcome = %s, want %s", preExp.Outcome, xray.PresenceExpired)
	}
	if live := p.GetOnlineClients(); !slices.Equal(live, []string{"child-user"}) {
		t.Fatalf("live clients after pre-prepare own expiry = %v, want [child-user]", live)
	}
	if act := p.GetMergedActiveInboundTrees(); len(act) != 1 || !slices.Equal(act["child"], []string{"child-inbound"}) {
		t.Fatalf("active trees after pre-prepare own expiry = %+v", act)
	}
	if _, leaked := p.GetNodeOnlineTotals()[node.Id]; leaked {
		t.Fatalf("stale own total stayed live with fresh child: %+v", p.GetNodeOnlineTotals())
	}
	if view := p.GetNodeOnlineObservations(time.Now())[node.Id]; view.Status != "stale" || view.Failure != "unavailable" || view.ObservedAt != baseline.ObservedAt || view.Total != baseline.Total {
		t.Fatalf("display observation after pre-prepare own expiry = %+v", view)
	}
	relayed := p.NodeOnlineReport("master", time.Now(), 30_000)
	if _, leakedParent := relayed.Hosts["parent"]; leakedParent {
		t.Fatalf("expired parent leaked into relayed report: %+v", relayed)
	}
	if _, leakedUnbound := relayed.Hosts["unbound"]; leakedUnbound {
		t.Fatalf("unauthorized origin leaked into relayed report: %+v", relayed)
	}
	if childHost, ok := relayed.Hosts["child"]; !ok || childHost.AgeMs < 2000 || !slices.Equal(childHost.Emails, []string{"child-user"}) {
		t.Fatalf("authorized child relay missing or refreshed: %+v", relayed)
	}

	// 4. Expired complete own while queued + fresh authorized child preserves child without own data.
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	holder := make(chan error, 1)
	go func() {
		holder <- submitTrafficWriteBackground(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, entered, "holder did not acquire writer")

	queuedPoll, err := svc.BeginNodePresencePoll(t.Context(), node.Id)
	if err != nil {
		t.Fatal(err)
	}
	type pubRes struct {
		attempt NodePresenceAttempt
		err     error
	}
	queuedCh := make(chan pubRes, 1)
	go func() {
		a, e := svc.PublishNodePresence(t.Context(), &node, queuedPoll, node.Guid, &xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
			"parent": {AgeMs: xray.NodeOnlineMaxAge.Milliseconds() - 60, Emails: []string{"own-user"}, Active: []string{"own"}},
			"child":  {AgeMs: 1000, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
		}}, time.Now())
		queuedCh <- pubRes{a, e}
	}()
	for deadline := time.Now().Add(3 * time.Second); len(twPresenceQueue) < 1 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	time.Sleep(80 * time.Millisecond)
	unblock()
	qRes := <-queuedCh
	if err := waitTrafficWriterErr(t, holder); err != nil {
		t.Fatal(err)
	}
	if qRes.err != nil || qRes.attempt.Outcome != xray.PresenceExpired {
		t.Fatalf("queued own expiry + fresh child = %+v, err=%v", qRes.attempt, qRes.err)
	}
	if live := p.GetOnlineClients(); !slices.Equal(live, []string{"child-user"}) {
		t.Fatalf("live clients after queued own expiry = %v, want [child-user]", live)
	}
	if _, leaked := p.GetNodeOnlineTotals()[node.Id]; leaked {
		t.Fatalf("stale own total stayed live after queued expiry: %+v", p.GetNodeOnlineTotals())
	}

	// 5. Missing own + fresh child -> unavailable; partial own + fresh child -> partial; true empty -> complete zero.
	missing := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"child": {AgeMs: 500, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
	}}, time.Now())
	if missing.Outcome != xray.PresenceUnavailable {
		t.Fatalf("missing own + fresh child = %s, want %s", missing.Outcome, xray.PresenceUnavailable)
	}
	if _, leaked := p.GetNodeOnlineTotals()[node.Id]; leaked {
		t.Fatal("missing own leaked live own total")
	}

	partial := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"parent": {Emails: []string{"own-user"}, Active: []string{"own", xray.PartialInboundActivityTag}},
		"child":  {AgeMs: 500, Emails: []string{"child-user"}, Active: []string{"child-inbound"}},
	}}, time.Now())
	if partial.Outcome != xray.PresencePartial {
		t.Fatalf("partial own + fresh child = %s, want %s", partial.Outcome, xray.PresencePartial)
	}

	emptySent := time.Now().Truncate(time.Millisecond)
	empty := publish(&xray.NodeOnlineReport{Hosts: map[string]xray.NodeOnlineHost{
		"parent": {Emails: []string{}, Active: []string{}},
	}}, emptySent)
	if empty.Outcome != xray.PresenceComplete {
		t.Fatalf("true empty own = %s, want %s", empty.Outcome, xray.PresenceComplete)
	}
	if view := p.GetNodeOnlineObservations(time.Now())[node.Id]; view.Status != "fresh" || view.Total != 0 || view.ObservedAt != emptySent.UnixMilli() {
		t.Fatalf("true empty observation = %+v", view)
	}
	if act, ok := p.GetMergedActiveInboundTrees()["parent"]; !ok || act == nil || len(act) != 0 {
		t.Fatalf("true empty active slice lost: %#v (ok=%t)", act, ok)
	}
}
