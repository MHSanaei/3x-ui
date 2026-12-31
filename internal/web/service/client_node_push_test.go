package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// TestResetTrafficAcrossNodesPushesConcurrently covers the panel's per-client
// traffic reset, which propagated to nodes one round-trip after another.
func TestResetTrafficAcrossNodesPushesConcurrently(t *testing.T) {
	setupBulkDB(t)
	startSerializedWriter(t)

	const nodes = inboundFanoutConcurrency + 1
	const email = "reset@x"
	bar := newApplyBarrier(inboundFanoutConcurrency)
	seedClientAcrossNodes(t, bar, nodes, 46801, email, "88888888-1111-2222-3333-444444444444")

	bar.arm()
	if _, err := (&ClientService{}).ResetTrafficByEmail(&InboundService{}, email); err != nil {
		t.Fatalf("ResetTrafficByEmail across %d node inbounds: %v", nodes, err)
	}
	if got := bar.maxPar.Load(); got != inboundFanoutConcurrency {
		t.Fatalf("peak node pushes in flight = %d, want overlap at the %d cap (barrier timed out: %v)",
			got, inboundFanoutConcurrency, bar.expired.Load())
	}
}

// TestNodePushGivesUpBeforeTheRemoteTimeout pins that an edit gives up on a node
// that hangs on the push at the deadline, leaving it dirty for the reconcile.
func TestNodePushGivesUpBeforeTheRemoteTimeout(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupBulkDB(t)
	startSerializedWriter(t)
	useTestRuntimeManager(t)
	db := database.GetDB()

	const uuid = "77777777-1111-2222-3333-444444444444"
	f := newFakeNodeHTTP(t)
	ib := realNodeInbound(t, f, 53100, []model.Client{{Email: "hung@x", ID: uuid, SubID: "sub-hung", Enable: true}})
	rec := lookupClientRecord(t, "hung@x")
	f.setHold(true)

	start := time.Now()
	if _, err := (&ClientService{}).Update(&InboundService{}, rec.Id, model.Client{
		Email: "hung@x", ID: uuid, SubID: "sub-hung", Enable: true, Comment: "edited",
	}, 0); err != nil {
		t.Fatalf("Update against a hung node: %v", err)
	}
	elapsed := time.Since(start)
	// Both bounds: no push at all would also finish fast and leave the node dirty.
	if got := f.hitCount("/clients/update/"); got != 1 {
		t.Fatalf("clients/update requests reaching the hung node = %d, want exactly 1", got)
	}
	if elapsed < nodeClientPushTimeout-200*time.Millisecond {
		t.Fatalf("edit returned after %v, before the %v push deadline: the push was never awaited", elapsed, nodeClientPushTimeout)
	}
	if elapsed >= 2*nodeClientPushTimeout {
		t.Fatalf("edit took %v against a hung node: it waited out the remote timeout instead of the %v push deadline", elapsed, nodeClientPushTimeout)
	}

	var node model.Node
	if err := db.Where("id = ?", *ib.NodeID).First(&node).Error; err != nil {
		t.Fatalf("read node: %v", err)
	}
	if !node.ConfigDirty {
		t.Fatal("the node whose push timed out must stay dirty, or nothing ever converges it")
	}
}

// TestBulkDeleteStopsPushingToAHungNode pins the batch circuit-break: once one
// push times out, the rest of the batch defers to the reconcile as well.
func TestBulkDeleteStopsPushingToAHungNode(t *testing.T) {
	shortenTimeout(t, &nodeClientPushTimeout, time.Second)
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)

	f := newFakeNodeHTTP(t)
	ib := realNodeInbound(t, f, 53200, []model.Client{
		{Email: "b1@x", ID: "66666666-1111-2222-3333-444444444441", SubID: "sub-b1", Enable: true},
		{Email: "b2@x", ID: "66666666-1111-2222-3333-444444444442", SubID: "sub-b2", Enable: true},
		{Email: "b3@x", ID: "66666666-1111-2222-3333-444444444443", SubID: "sub-b3", Enable: true},
	})
	f.setHold(true)

	start := time.Now()
	if _, _, err := (&ClientService{}).BulkDelete(&InboundService{}, []string{"b1@x", "b2@x", "b3@x"}, false); err != nil {
		t.Fatalf("BulkDelete against a hung node: %v", err)
	}
	elapsed := time.Since(start)
	if got := f.hitCount("/clients/del/"); got != 1 {
		t.Fatalf("clients/del requests sent to the hung node = %d, want 1: the batch kept paying a deadline per client", got)
	}
	if elapsed >= 2*nodeClientPushTimeout {
		t.Fatalf("deleting 3 clients took %v against a hung node, want a single %v deadline, not one per client", elapsed, nodeClientPushTimeout)
	}
	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(filepath.Join(os.Getenv("XUI_DB_FOLDER"), "x-ui.db")); err != nil {
		t.Fatal(err)
	}
	f.setHold(false)
	var node model.Node
	if err := database.GetDB().First(&node, *ib.NodeID).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&InboundService{}).ReconcileNode(t.Context(), runtime.NewRemote(&node, nil), &node); err != nil {
		t.Fatal(err)
	}
	if got := f.hitCount("/clients/del/"); got != 4 {
		t.Fatalf("delete requests including replay after reopening = %d, want 4 (one timed out, then all three retried)", got)
	}
}

func TestClientBatchesContinueAfterDownstreamPendingAck(t *testing.T) {
	tests := []struct {
		name string
		path string
		run  func(*testing.T, *ClientService, *InboundService, *model.Inbound, []string) error
	}{
		{"full delete", "/clients/del/", func(_ *testing.T, svc *ClientService, inbounds *InboundService, _ *model.Inbound, emails []string) error {
			_, _, err := svc.BulkDelete(inbounds, emails, false)
			return err
		}},
		{"disable", "/clients/update/", func(_ *testing.T, svc *ClientService, inbounds *InboundService, _ *model.Inbound, emails []string) error {
			_, _, err := svc.BulkSetEnable(inbounds, emails, false)
			return err
		}},
		{"adjust", "/clients/update/", func(_ *testing.T, svc *ClientService, inbounds *InboundService, _ *model.Inbound, emails []string) error {
			_, _, err := svc.BulkAdjust(inbounds, emails, 1, 0, "", nil, "")
			return err
		}},
		{"detach", "/detach", func(t *testing.T, svc *ClientService, inbounds *InboundService, ib *model.Inbound, emails []string) error {
			records := make([]*model.ClientRecord, 0, len(emails))
			for _, email := range emails {
				record := lookupClientRecord(t, email)
				records = append(records, &record)
			}
			_, err := svc.delInboundClients(inbounds, ib.Id, records, true)
			return err
		}},
		{"add", "/clients/add", func(t *testing.T, svc *ClientService, inbounds *InboundService, original *model.Inbound, _ []string) error {
			target := *original
			target.Settings = clientsSettings(t, makeNodeClients(3))
			_, err := svc.AddInboundClient(inbounds, &target)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupBulkDB(t)
			startSerializedWriter(t)
			useTestRuntimeManager(t)
			fake := newFakeNodeHTTP(t)
			fake.mu.Lock()
			fake.pendingClientAcks = 1
			fake.mu.Unlock()

			const batchSize = 3
			clients := makeNodeClients(batchSize)
			emails := make([]string, 0, batchSize)
			for i := range clients {
				clients[i].Email = "seed-" + clients[i].Email
				clients[i].SubID = clients[i].Email
				clients[i].ExpiryTime = time.Now().Add(24 * time.Hour).UnixMilli()
				emails = append(emails, clients[i].Email)
			}
			inbound := realNodeInbound(t, fake, 53300, clients)
			for _, client := range clients {
				mkTraffic(t, inbound.Id, client.Email, 0, 0, 0, client.ExpiryTime, true)
			}

			svc := (ClientService{}).TrackNodeApplies()
			if err := tt.run(t, &svc, &InboundService{}, inbound, emails); err != nil {
				t.Fatal(err)
			}
			if got := fake.hitCount(tt.path); got != batchSize {
				t.Errorf("node received %d requests, want %d after acknowledging downstream pending", got, batchSize)
			}
			result := svc.NodeApplyResponse()
			want := ClientNodeApplyOutcome{NodeID: *inbound.NodeID, Status: "pending", Reason: "downstream_pending"}
			if result == nil || !result.NodePending || len(result.NodeResults) != 1 || result.NodeResults[0] != want {
				t.Errorf("%s report = %+v, want one downstream pending outcome", tt.name, result)
			}
		})
	}
}

func TestNodeClientCapacityPreservesPermanentDelete(t *testing.T) {
	// Long enough for the held adds to still fill every slot when the next one arrives.
	shortenTimeout(t, &nodeClientPushTimeout, 2*time.Second)
	setupClientNodeOrderDB(t)
	useTestRuntimeManager(t)
	node := newFakeNodeHTTP(t)
	const email = "durable-under-load@example.test"
	target := realNodeInbound(t, node, 53400, []model.Client{{Email: email, ID: "a820e1e7-7bc8-4cc3-a5e4-cd8805271ea7", Enable: true}})
	nodeID := *target.NodeID
	inboundSvc := &InboundService{}
	adds := make([]*model.Inbound, 0, inboundFanoutConcurrency+1)
	for i := range inboundFanoutConcurrency + 1 {
		ib := nodeInbound(t, nodeID, 53401+i, nil)
		node.mu.Lock()
		node.tags[ib.Tag] = 200 + i
		node.mu.Unlock()
		adds = append(adds, &model.Inbound{
			Id: ib.Id, Protocol: ib.Protocol,
			Settings: clientsSettings(t, []model.Client{{
				Email: fmt.Sprintf("load-%d@example.test", i),
				ID:    fmt.Sprintf("66666666-1111-2222-3333-%012d", i+1), Enable: true,
			}}),
		})
	}
	node.setHold(true)
	errs := make(chan error, inboundFanoutConcurrency)
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	for _, add := range adds[:inboundFanoutConcurrency] {
		wg.Go(func() {
			_, err := (&ClientService{}).AddInboundClient(inboundSvc, add)
			errs <- err
		})
	}
	deadline := time.Now().Add(2 * time.Second)
	for node.hitCount("/clients/add") < inboundFanoutConcurrency {
		if time.Now().After(deadline) {
			t.Fatal("parallel RPCs did not occupy all live slots")
		}
		time.Sleep(5 * time.Millisecond)
	}
	clientSvc := (ClientService{}).TrackNodeApplies()
	if _, err := clientSvc.AddInboundClient(inboundSvc, adds[inboundFanoutConcurrency]); err != nil {
		t.Fatal(err)
	}
	report := clientSvc.NodeApplyResponse()
	if report == nil || len(report.NodeResults) != 1 || report.NodeResults[0].Reason != "busy" ||
		node.hitCount("/clients/add") != inboundFanoutConcurrency {
		t.Fatalf("saturated delta must save without taking a live slot: %+v", report)
	}

	earlier := reserveNodeConfigTurn(nodeID, target.Id, nodeClientDelta)
	defer earlier.release()
	record := lookupClientRecord(t, email)
	deleteSvc := (ClientService{}).TrackNodeApplies()
	if _, err := deleteSvc.Delete(inboundSvc, record.Id, false); err != nil {
		t.Fatal(err)
	}
	report = deleteSvc.NodeApplyResponse()
	if report == nil || len(report.NodeResults) != 1 || report.NodeResults[0].Reason != "timeout" ||
		node.hitCount("/clients/del/") != 0 {
		t.Fatalf("exclusive delete must defer when its queue wait expires: %+v", report)
	}
	earlier.release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	node.setHold(false)
	var row model.Node
	if err := database.GetDB().First(&row, nodeID).Error; err != nil {
		t.Fatal(err)
	}
	if err := inboundSvc.ReconcileNode(t.Context(), runtime.NewRemote(&row, nil), &row); err != nil {
		t.Fatal(err)
	}
	if got := node.hitCount("/clients/del/"); got != 1 {
		t.Fatalf("reconcile sent %d permanent deletes after saturation, want one", got)
	}
}

func TestAddInboundClientTransmitsStampedAndReusedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name     string
		caps     string
		rawEntry string
		queued   bool
	}{
		{
			name:     "direct-json-absent-fields",
			caps:     wirecodec.CapBoundClientDelete,
			rawEntry: `{"id":"11111111-1111-1111-1111-111111111111","email":"direct-json@example.test","enable":true}`,
		},
		{
			name:     "direct-proto-zero-and-whitespace",
			caps:     wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf,
			rawEntry: `{"id":"22222222-2222-2222-2222-222222222222","email":"direct-proto@example.test","enable":true,"created_at":0,"subId":"   "}`,
		},
		{
			name:     "direct-json-null-timestamp",
			caps:     wirecodec.CapBoundClientDelete,
			rawEntry: `{"id":"33333333-3333-3333-3333-333333333333","email":"direct-null@example.test","enable":true,"created_at":null,"subId":""}`,
		},
		{
			name:     "queued-proto-absent-fields",
			caps:     wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf,
			rawEntry: `{"id":"44444444-4444-4444-4444-444444444444","email":"queued-proto@example.test","enable":true}`,
			queued:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			var mu sync.Mutex
			var captured []ClientCreatePayload
			var protoHits int
			tags := map[string]int{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(wirecodec.CapsHeader, tc.caps)
				if strings.HasSuffix(r.URL.Path, "/inbounds/catalog") || strings.HasSuffix(r.URL.Path, "/inbounds/list") {
					mu.Lock()
					list := make([]map[string]any, 0, len(tags))
					for tag, id := range tags {
						list = append(list, map[string]any{"id": id, "tag": tag})
					}
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": list})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/clients/add") {
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					var payload ClientCreatePayload
					if wirecodec.IsProtobufMediaType(r.Header.Get("Content-Type")) {
						var pbReq nodepb.ClientCreateRequest
						if err := proto.Unmarshal(raw, &pbReq); err != nil {
							http.Error(w, err.Error(), http.StatusBadRequest)
							return
						}
						c, _, _ := runtime.ClientFromProto(pbReq.Client)
						payload = ClientCreatePayload{Client: c}
						mu.Lock()
						protoHits++
						mu.Unlock()
					} else if err := json.Unmarshal(raw, &payload); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					mu.Lock()
					captured = append(captured, payload)
					mu.Unlock()
				}
				_, _ = w.Write([]byte(`{"success":true}`))
			}))
			t.Cleanup(srv.Close)

			node := reconcileTestNode(t, srv, "stamp-"+tc.name, "all", nil)
			rt := runtime.NewRemote(node, nil)
			mgr.SetRuntimeOverride(node.Id, rt)
			dupSeed := model.Client{Email: "dup-seed@example.test", ID: uuid.NewString(), SubID: "dup-sub", Enable: true, CreatedAt: 1690000000000}
			ib := nodeInbound(t, node.Id, 53501, []model.Client{dupSeed})
			tags[ib.Tag] = 301

			clientSvc, inboundSvc := &ClientService{}, &InboundService{}
			if tc.queued {
				var queued queuedClientCreate
				add := &model.Inbound{Id: ib.Id, Protocol: ib.Protocol, Settings: `{"clients":[` + tc.rawEntry + `]}`}
				if _, err := clientSvc.addInboundClient(inboundSvc, add, false, &queued, nil); err != nil {
					t.Fatalf("queued addInboundClient: %v", err)
				}
				if _, err := clientSvc.pushClientCreates(t.Context(), []queuedClientCreate{queued}); err != nil {
					t.Fatalf("pushClientCreates: %v", err)
				}
			} else {
				// Prepend an already-present client to confirm dedup stays aligned with stamped payloads.
				dupJSON, err := json.Marshal(dupSeed)
				if err != nil {
					t.Fatal(err)
				}
				add := &model.Inbound{Id: ib.Id, Protocol: ib.Protocol, Settings: `{"clients":[` + string(dupJSON) + `,` + tc.rawEntry + `]}`}
				if _, err := clientSvc.AddInboundClient(inboundSvc, add); err != nil {
					t.Fatalf("AddInboundClient: %v", err)
				}
			}

			var parsed struct {
				Email string `json:"email"`
			}
			if err := json.Unmarshal([]byte(tc.rawEntry), &parsed); err != nil {
				t.Fatal(err)
			}
			rec := lookupClientRecord(t, parsed.Email)
			if rec.CreatedAt <= 0 || strings.TrimSpace(rec.SubID) == "" {
				t.Fatalf("master record missing stamped identity: createdAt=%d subId=%q", rec.CreatedAt, rec.SubID)
			}
			saved, ok := settingsClient(t, ib.Id, parsed.Email)
			if !ok {
				t.Fatal("client missing from inbound settings")
			}
			mu.Lock()
			got := append([]ClientCreatePayload(nil), captured...)
			hits := protoHits
			mu.Unlock()
			if strings.Contains(tc.caps, wirecodec.CapProtobuf) && hits == 0 {
				t.Fatal("expected protobuf wire request")
			}
			if len(got) != 1 {
				t.Fatalf("captured %d remote adds, want 1", len(got))
			}
			wire := got[0].Client
			if wire.Email != rec.Email || wire.CreatedAt != rec.CreatedAt || wire.SubID != rec.SubID {
				t.Fatalf("transmitted identity = (%q, %d, %q), want committed (%q, %d, %q)",
					wire.Email, wire.CreatedAt, wire.SubID, rec.Email, rec.CreatedAt, rec.SubID)
			}
			if saved.CreatedAt != rec.CreatedAt || saved.SubID != rec.SubID {
				t.Fatalf("settings identity = (%d, %q), want (%d, %q)", saved.CreatedAt, saved.SubID, rec.CreatedAt, rec.SubID)
			}
		})
	}

	// Re-adding an existing client through direct and queued addInboundClient must reuse
	// canonical Email and earlier CreatedAt in Settings, ClientRecord, wire payload, and delivered FP.
	for _, queued := range []bool{false, true} {
		name := "reused-existing-direct"
		if queued {
			name = "reused-existing-queued"
		}
		t.Run(name, func(t *testing.T) {
			setupClientNodeOrderDB(t)
			mgr := useTestRuntimeManager(t)
			var mu sync.Mutex
			var captured []ClientCreatePayload
			tags := map[string]int{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete+","+wirecodec.CapProtobuf)
				if strings.HasSuffix(r.URL.Path, "/inbounds/catalog") || strings.HasSuffix(r.URL.Path, "/inbounds/list") {
					mu.Lock()
					list := make([]map[string]any, 0, len(tags))
					for tag, id := range tags {
						list = append(list, map[string]any{"id": id, "tag": tag})
					}
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "obj": list})
					return
				}
				if strings.HasSuffix(r.URL.Path, "/clients/add") {
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					var pbReq nodepb.ClientCreateRequest
					if err := proto.Unmarshal(raw, &pbReq); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					c, _, _ := runtime.ClientFromProto(pbReq.Client)
					mu.Lock()
					captured = append(captured, ClientCreatePayload{Client: c})
					mu.Unlock()
				}
				_, _ = w.Write([]byte(`{"success":true}`))
			}))
			t.Cleanup(srv.Close)

			node := reconcileTestNode(t, srv, "reuse-"+name, "all", nil)
			rt := runtime.NewRemote(node, nil)
			mgr.SetRuntimeOverride(node.Id, rt)
			localIb := mkInbound(t, 53511, model.VLESS, `{"clients":[]}`)
			remoteIb := nodeInbound(t, node.Id, 53512, nil)
			tags[remoteIb.Tag] = 401

			const (
				canonicalEmail = "ReusedAdd@example.test"
				subID          = "reused-add-sub"
				earlierTs      = int64(1700000000000)
			)
			clientSvc, inboundSvc := &ClientService{}, &InboundService{}
			if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{
				Client:     model.Client{Email: canonicalEmail, ID: uuid.NewString(), SubID: subID, Enable: true, CreatedAt: earlierTs},
				InboundIds: []int{localIb.Id},
			}); err != nil {
				t.Fatal(err)
			}

			// Seed initial delivered fingerprint so advancePushedInbound verifies the exact final Settings.
			if err := setInboundDeliveredFingerprintTx(database.GetDB(), remoteIb.Id, node.Id, runtime.InboundWireFingerprint(remoteIb, node.Id)); err != nil {
				t.Fatal(err)
			}
			rt.RecordAdoptedInbound(remoteIb)

			raw := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"subId":%q,"enable":true}]}`,
				lookupClientRecord(t, canonicalEmail).UUID, strings.ToLower(canonicalEmail), subID)
			add := &model.Inbound{Id: remoteIb.Id, Protocol: remoteIb.Protocol, Settings: raw}
			if queued {
				var q queuedClientCreate
				if _, err := clientSvc.addInboundClient(inboundSvc, add, false, &q, nil); err != nil {
					t.Fatal(err)
				}
				if _, err := clientSvc.pushClientCreates(t.Context(), []queuedClientCreate{q}); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := clientSvc.AddInboundClient(inboundSvc, add); err != nil {
					t.Fatal(err)
				}
			}

			updatedIb, err := inboundSvc.GetInbound(remoteIb.Id)
			if err != nil {
				t.Fatal(err)
			}
			saved, ok := settingsClient(t, remoteIb.Id, canonicalEmail)
			if !ok || saved.CreatedAt != earlierTs {
				t.Fatalf("remote settings = (%v, %d), want (%q, %d)", ok, saved.CreatedAt, canonicalEmail, earlierTs)
			}
			wantFP := runtime.InboundWireFingerprint(updatedIb, node.Id)
			if updatedIb.NodeDeliveredFp != wantFP {
				t.Fatalf("NodeDeliveredFp = %q, want final committed FP %q", updatedIb.NodeDeliveredFp, wantFP)
			}
			mu.Lock()
			got := append([]ClientCreatePayload(nil), captured...)
			mu.Unlock()
			if len(got) != 1 || got[0].Client.Email != canonicalEmail || got[0].Client.CreatedAt != earlierTs || got[0].Client.SubID != subID {
				t.Fatalf("transmitted reused client = %+v, want (%q, %d, %q)", got, canonicalEmail, earlierTs, subID)
			}
		})
	}
}

func TestAddInboundClientAuthoritativeSlowPathResolution(t *testing.T) {
	// 1. Prepared Settings timestamp differs from raw request across absent row,
	// matching-SubID newer replacement, future existing row, negative raw value,
	// and direct/queued JSON+Protobuf delivery with bound delete verification.
	const nowTs = int64(3000000000000)
	futureTs := time.Now().Add(24 * time.Hour).UnixMilli()
	cases := []struct {
		name           string
		seedExisting   bool
		existingEmail  string
		existingSubID  string
		existingTs     int64
		preparedTs     int64
		rawRequested   int64
		reqEmail       string
		reqSubID       string
		wantEmail      string
		wantCreatedAt  int64
		expectBoundDel bool
	}{
		{
			name:           "absent_row_omitted_uses_now",
			preparedTs:     1000000000000,
			rawRequested:   0,
			reqEmail:       "absent-omit@example.test",
			reqSubID:       "sub-absent-omit",
			wantEmail:      "absent-omit@example.test",
			wantCreatedAt:  resolveCreateClientCreatedAt(0, 0, nowTs, false),
			expectBoundDel: true,
		},
		{
			name:           "absent_row_explicit_positive_kept",
			preparedTs:     1000000000000,
			rawRequested:   4000000000000,
			reqEmail:       "absent-pos@example.test",
			reqSubID:       "sub-absent-pos",
			wantEmail:      "absent-pos@example.test",
			wantCreatedAt:  resolveCreateClientCreatedAt(0, 4000000000000, nowTs, false),
			expectBoundDel: true,
		},
		{
			name:           "absent_row_negative_preserved_fail_closed",
			preparedTs:     1000000000000,
			rawRequested:   -5,
			reqEmail:       "absent-neg@example.test",
			reqSubID:       "sub-absent-neg",
			wantEmail:      "absent-neg@example.test",
			wantCreatedAt:  resolveCreateClientCreatedAt(0, -5, nowTs, false),
			expectBoundDel: false,
		},
		{
			name:           "replaced_newer_matching_subid_with_nonzero_request",
			seedExisting:   true,
			existingEmail:  "ReplacedRow@example.test",
			existingSubID:  "sub-replaced-row",
			existingTs:     2000000000000,
			preparedTs:     1000000000000,
			rawRequested:   4000000000000,
			reqEmail:       "replacedrow@example.test",
			reqSubID:       "sub-replaced-row",
			wantEmail:      "ReplacedRow@example.test",
			wantCreatedAt:  resolveCreateClientCreatedAt(2000000000000, 4000000000000, nowTs, true),
			expectBoundDel: true,
		},
		{
			name:           "future_existing_row_omitted_request",
			seedExisting:   true,
			existingEmail:  "FutureSlow@example.test",
			existingSubID:  "sub-future-slow",
			existingTs:     futureTs,
			preparedTs:     1000000000000,
			rawRequested:   0,
			reqEmail:       "futureslow@example.test",
			reqSubID:       "sub-future-slow",
			wantEmail:      "FutureSlow@example.test",
			wantCreatedAt:  resolveCreateClientCreatedAt(futureTs, 0, nowTs, true),
			expectBoundDel: true,
		},
	}

	for _, queued := range []bool{false, true} {
		mode := "direct"
		caps := wirecodec.CapBoundClientDelete
		if queued {
			mode = "queued"
			caps = wirecodec.CapBoundClientDelete + "," + wirecodec.CapProtobuf
		}
		for _, tc := range cases {
			t.Run(mode+"_"+tc.name, func(t *testing.T) {
				setupClientNodeOrderDB(t)
				mgr := useTestRuntimeManager(t)
				sim, srv := newBoundPeerSimulator(t, caps)
				node := reconcileTestNode(t, srv, "slow-"+mode+"-"+tc.name, "all", nil)
				rt := runtime.NewRemote(node, nil)
				mgr.SetRuntimeOverride(node.Id, rt)

				clientSvc, inboundSvc := &ClientService{}, &InboundService{}
				clientUUID := uuid.NewString()
				if tc.seedExisting {
					localSeed := mkInbound(t, 53601, model.VLESS, `{"clients":[]}`)
					if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{
						Client:     model.Client{Email: tc.existingEmail, ID: clientUUID, SubID: tc.existingSubID, Enable: true, CreatedAt: tc.existingTs},
						InboundIds: []int{localSeed.Id},
					}); err != nil {
						t.Fatal(err)
					}
				}

				remoteIb := nodeInbound(t, node.Id, 53602, nil)
				sim.tags[remoteIb.Tag] = 701
				if err := setInboundDeliveredFingerprintTx(database.GetDB(), remoteIb.Id, node.Id, runtime.InboundWireFingerprint(remoteIb, node.Id)); err != nil {
					t.Fatal(err)
				}
				rt.RecordAdoptedInbound(remoteIb)

				raw := fmt.Sprintf(`{"clients":[{"id":%q,"email":%q,"subId":%q,"enable":true,"created_at":%d}]}`,
					clientUUID, tc.reqEmail, tc.reqSubID, tc.preparedTs)
				add := &model.Inbound{Id: remoteIb.Id, Protocol: remoteIb.Protocol, Settings: raw}
				if queued {
					var q queuedClientCreate
					if _, err := clientSvc.addInboundClientWithCreated(inboundSvc, add, false, &q, nil, []int64{tc.rawRequested}, nowTs); err != nil {
						t.Fatalf("queued addInboundClientWithCreated: %v", err)
					}
					if _, err := clientSvc.pushClientCreates(t.Context(), []queuedClientCreate{q}); err != nil {
						t.Fatalf("pushClientCreates: %v", err)
					}
				} else {
					if _, err := clientSvc.addInboundClientWithCreated(inboundSvc, add, false, nil, nil, []int64{tc.rawRequested}, nowTs); err != nil {
						t.Fatalf("direct addInboundClientWithCreated: %v", err)
					}
				}

				saved, ok := settingsClient(t, remoteIb.Id, tc.wantEmail)
				if !ok || saved.Email != tc.wantEmail || saved.CreatedAt != tc.wantCreatedAt {
					t.Fatalf("settings = (%q, %d, ok=%t), want (%q, %d)", saved.Email, saved.CreatedAt, ok, tc.wantEmail, tc.wantCreatedAt)
				}
				rec := lookupClientRecord(t, tc.wantEmail)
				if rec.Email != tc.wantEmail || rec.CreatedAt != tc.wantCreatedAt {
					t.Fatalf("record = (%q, %d), want (%q, %d)", rec.Email, rec.CreatedAt, tc.wantEmail, tc.wantCreatedAt)
				}
				updatedIb, err := inboundSvc.GetInbound(remoteIb.Id)
				if err != nil {
					t.Fatal(err)
				}
				if wantFP := runtime.InboundWireFingerprint(updatedIb, node.Id); updatedIb.NodeDeliveredFp != wantFP {
					t.Fatalf("NodeDeliveredFp = %q, want %q", updatedIb.NodeDeliveredFp, wantFP)
				}

				sim.mu.Lock()
				var sent ClientCreatePayload
				if len(sim.adds) > 0 {
					sent = sim.adds[len(sim.adds)-1]
				}
				peerRec := sim.records[strings.ToLower(tc.wantEmail)]
				sim.mu.Unlock()
				if sent.Client.Email != tc.wantEmail || sent.Client.CreatedAt != tc.wantCreatedAt {
					t.Fatalf("wire = (%q, %d), want (%q, %d)", sent.Client.Email, sent.Client.CreatedAt, tc.wantEmail, tc.wantCreatedAt)
				}
				if !tc.expectBoundDel {
					if rec.ClientDeleteIdentity() != "" {
						t.Fatalf("negative CreatedAt produced non-empty identity %q", rec.ClientDeleteIdentity())
					}
					return
				}
				if peerRec == nil || peerRec.CreatedAt != tc.wantCreatedAt || peerRec.ClientDeleteIdentity() != rec.ClientDeleteIdentity() {
					t.Fatalf("peer record = %+v, want CreatedAt=%d digest=%s", peerRec, tc.wantCreatedAt, rec.ClientDeleteIdentity())
				}
				if err := database.GetDB().Model(&model.Node{}).Where("id = ?", node.Id).Update("status", "offline").Error; err != nil {
					t.Fatal(err)
				}
				if _, err := clientSvc.Delete(inboundSvc, rec.Id, false); err != nil {
					t.Fatalf("Delete: %v", err)
				}
				if err := database.GetDB().Model(&model.Node{}).Where("id = ?", node.Id).Update("status", "online").Error; err != nil {
					t.Fatal(err)
				}
				if err := deliverNodeClientDeletes(t.Context(), node.Id, rt, nodeMoveFences{}); err != nil {
					t.Fatalf("deliverNodeClientDeletes: %v", err)
				}
				sim.mu.Lock()
				mismatches := sim.bindMismatch
				remaining := sim.records[strings.ToLower(tc.wantEmail)]
				sim.mu.Unlock()
				if mismatches != 0 || remaining != nil {
					t.Fatalf("bound delete did not settle: mismatches=%d remaining=%+v", mismatches, remaining)
				}
			})
		}
	}

	// 2. Mixed batch with one existing row, one absent row, and one already-on-inbound duplicate
	// proves per-row !ok entries still normalize and rawCreated stays aligned after dedup.
	t.Run("mixed_batch_per_row_absent_and_dedup_alignment", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		mgr := useTestRuntimeManager(t)
		sim, srv := newBoundPeerSimulator(t, wirecodec.CapBoundClientDelete+","+wirecodec.CapProtobuf)
		node := reconcileTestNode(t, srv, "slow-mixed-batch", "all", nil)
		rt := runtime.NewRemote(node, nil)
		mgr.SetRuntimeOverride(node.Id, rt)

		clientSvc, inboundSvc := &ClientService{}, &InboundService{}
		localSeed := mkInbound(t, 53611, model.VLESS, `{"clients":[]}`)
		existingUUID := uuid.NewString()
		if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: "KeepExist@example.test", ID: existingUUID, SubID: "sub-keep-exist", Enable: true, CreatedAt: 1500000000000},
			InboundIds: []int{localSeed.Id},
		}); err != nil {
			t.Fatal(err)
		}
		dupSeed := model.Client{Email: "dup-present@example.test", ID: uuid.NewString(), SubID: "sub-dup-present", Enable: true, CreatedAt: 1400000000000}
		remoteIb := nodeInbound(t, node.Id, 53612, []model.Client{dupSeed})
		sim.tags[remoteIb.Tag] = 702

		batchClients := []model.Client{
			dupSeed,
			{Email: "keepexist@example.test", ID: existingUUID, SubID: "sub-keep-exist", Enable: true, CreatedAt: 9000000000000},
			{Email: "gone-before-tx@example.test", ID: uuid.NewString(), SubID: "sub-gone-tx", Enable: true, CreatedAt: 1000000000000},
		}
		add := &model.Inbound{Id: remoteIb.Id, Protocol: remoteIb.Protocol, Settings: clientsSettings(t, batchClients)}
		if _, err := clientSvc.addInboundClientWithCreated(inboundSvc, add, false, nil, nil, []int64{dupSeed.CreatedAt, 0, 4000000000000}, nowTs); err != nil {
			t.Fatalf("mixed batch addInboundClientWithCreated: %v", err)
		}

		cKeep, okKeep := settingsClient(t, remoteIb.Id, "KeepExist@example.test")
		cGone, okGone := settingsClient(t, remoteIb.Id, "gone-before-tx@example.test")
		if !okKeep || cKeep.Email != "KeepExist@example.test" || cKeep.CreatedAt != 1500000000000 {
			t.Fatalf("existing batch client = (%+v, ok=%t), want canonical @ 1500000000000", cKeep, okKeep)
		}
		if !okGone || cGone.CreatedAt != 4000000000000 {
			t.Fatalf("absent batch client = (%+v, ok=%t), want raw requested 4000000000000", cGone, okGone)
		}
		if recGone := lookupClientRecord(t, "gone-before-tx@example.test"); recGone.CreatedAt != 4000000000000 {
			t.Fatalf("absent client record CreatedAt = %d, want 4000000000000", recGone.CreatedAt)
		}
		sim.mu.Lock()
		adds := append([]ClientCreatePayload(nil), sim.adds...)
		sim.mu.Unlock()
		if len(adds) != 2 || adds[0].Client.Email != "KeepExist@example.test" || adds[0].Client.CreatedAt != 1500000000000 ||
			adds[1].Client.Email != "gone-before-tx@example.test" || adds[1].Client.CreatedAt != 4000000000000 {
			t.Fatalf("wire batch payloads = %+v", adds)
		}
	})

	// 3. Mismatched SubID and Ambiguous DB rows are rejected inside addInboundClientWithCreated before write.
	t.Run("mismatch_and_ambiguity_rejected", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		db := database.GetDB()
		clientSvc, inboundSvc := &ClientService{}, &InboundService{}
		ib := mkInbound(t, 53621, model.VLESS, `{"clients":[]}`)
		for _, rec := range []model.ClientRecord{
			{Email: "mismatch@example.test", UUID: uuid.NewString(), SubID: "sub-real", CreatedAt: 1500000000000},
			{Email: "ÉAmbig", UUID: uuid.NewString(), SubID: "sub-ambig", CreatedAt: 1500000000000},
			{Email: "éambig", UUID: uuid.NewString(), SubID: "sub-ambig", CreatedAt: 1600000000000},
		} {
			if err := db.Create(&rec).Error; err != nil {
				t.Fatal(err)
			}
		}
		for _, tc := range []struct {
			email string
			subID string
		}{
			{"mismatch@example.test", "sub-wrong"},
			{"ÉAmbig", "sub-ambig"},
		} {
			add := &model.Inbound{Id: ib.Id, Settings: clientsSettings(t, []model.Client{
				{Email: tc.email, ID: uuid.NewString(), SubID: tc.subID, Enable: true, CreatedAt: 1000000000000},
			})}
			if _, err := clientSvc.addInboundClientWithCreated(inboundSvc, add, false, nil, nil, []int64{0}, nowTs); err == nil || !strings.Contains(err.Error(), "Duplicate email") {
				t.Fatalf("addInboundClientWithCreated(%s) err = %v, want Duplicate email", tc.email, err)
			}
			if _, present := settingsClient(t, ib.Id, tc.email); present {
				t.Fatalf("rejected client %s leaked into inbound settings", tc.email)
			}
		}
	})

	// 4. Deterministic writer interleaving (zero sleeps): permanent delete between CreateWithContext
	// preflight and mixed batched+slow fan-out converges BOTH paths onto the same fresh request now.
	t.Run("deterministic_delete_between_preflight_and_mixed_fanout", func(t *testing.T) {
		setupClientNodeOrderDB(t)
		mgr := useTestRuntimeManager(t)
		mgr.SetLocalRuntimeOverride(&recordingBatchRuntime{})
		sim, srv := newBoundPeerSimulator(t, wirecodec.CapBoundClientDelete+","+wirecodec.CapProtobuf)
		node := reconcileTestNode(t, srv, "interleave-peer", "all", nil)
		rt := runtime.NewRemote(node, nil)
		mgr.SetRuntimeOverride(node.Id, rt)

		clientSvc, inboundSvc := &ClientService{}, &InboundService{}
		priorIb := mkInbound(t, 53631, model.VLESS, `{"clients":[]}`)
		localIb := mkInbound(t, 53632, model.VLESS, `{"clients":[]}`)
		remoteWG := &model.Inbound{
			UserId: 1, Tag: fmt.Sprintf("node-%d-wg-53633", node.Id), Enable: true,
			Port: 53633, Protocol: model.WireGuard, NodeID: &node.Id, OriginNodeGuid: "reported",
			Settings: `{"clients":[]}`, StreamSettings: `{}`, Sniffing: `{}`,
		}
		if err := database.GetDB().Create(remoteWG).Error; err != nil {
			t.Fatal(err)
		}
		sim.tags[remoteWG.Tag] = 703

		const (
			email   = "InterleaveDelete@example.test"
			subID   = "sub-interleave-del"
			oldTs   = int64(1700000000000)
			origUID = "99999999-1111-2222-3333-444444444444"
		)
		if _, err := clientSvc.Create(inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: email, ID: origUID, SubID: subID, Enable: true, CreatedAt: oldTs},
			InboundIds: []int{priorIb.Id},
		}); err != nil {
			t.Fatal(err)
		}
		seedRec := lookupClientRecord(t, email)

		// Delete the seeded client right after CreateWithContext preflight reads existing,
		// before createMixedInboundBatches enters either createBatchedNonTunnel or addInboundClientWithCreated.
		db := database.GetDB()
		const hook = "test:delete-between-preflight-and-mixed-fanout"
		var once sync.Once
		if err := db.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
			ib, ok := tx.Statement.Dest.(*model.Inbound)
			if ok && tx.Error == nil && ib.Id == remoteWG.Id && ib.Settings == "" {
				once.Do(func() {
					_, delErr := clientSvc.Delete(inboundSvc, seedRec.Id, false)
					_ = tx.AddError(delErr)
				})
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(hook) })

		if _, err := clientSvc.CreateWithContext(t.Context(), inboundSvc, &ClientCreatePayload{
			Client:     model.Client{Email: email, SubID: subID, Enable: true},
			InboundIds: []int{localIb.Id, remoteWG.Id},
		}); err != nil {
			t.Fatalf("interleaved mixed CreateWithContext: %v", err)
		}

		cLocal, okL := settingsClient(t, localIb.Id, email)
		cWG, okW := settingsClient(t, remoteWG.Id, email)
		rec := lookupClientRecord(t, email)
		if !okL || !okW {
			t.Fatalf("missing client after interleaved fanout: local=%t wg=%t", okL, okW)
		}
		if cLocal.CreatedAt <= oldTs || cWG.CreatedAt != cLocal.CreatedAt || rec.CreatedAt != cLocal.CreatedAt {
			t.Fatalf("fast/slow paths diverged or kept deleted timestamp %d: local=%d wg=%d rec=%d",
				oldTs, cLocal.CreatedAt, cWG.CreatedAt, rec.CreatedAt)
		}
		sim.mu.Lock()
		peerRec := sim.records[strings.ToLower(email)]
		sim.mu.Unlock()
		if peerRec == nil || peerRec.CreatedAt != rec.CreatedAt || peerRec.ClientDeleteIdentity() != rec.ClientDeleteIdentity() {
			t.Fatalf("remote peer diverged after interleaved delete: peer=%+v master=%+v", peerRec, rec)
		}

		// Permanent deletion must bind and settle cleanly on the remote peer.
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("status", "offline").Error; err != nil {
			t.Fatal(err)
		}
		if _, err := clientSvc.Delete(inboundSvc, rec.Id, false); err != nil {
			t.Fatalf("final Delete: %v", err)
		}
		if err := db.Model(&model.Node{}).Where("id = ?", node.Id).Update("status", "online").Error; err != nil {
			t.Fatal(err)
		}
		if err := deliverNodeClientDeletes(t.Context(), node.Id, rt, nodeMoveFences{}); err != nil {
			t.Fatalf("deliverNodeClientDeletes: %v", err)
		}
		sim.mu.Lock()
		mismatches := sim.bindMismatch
		remaining := sim.records[strings.ToLower(email)]
		sim.mu.Unlock()
		if mismatches != 0 || remaining != nil {
			t.Fatalf("interleaved bound delete did not settle: mismatches=%d remaining=%+v", mismatches, remaining)
		}
	})
}
