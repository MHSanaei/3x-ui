package service

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// Verify snapshots over the response cap split across JSON/gzip and Protobuf with exact V1 parity,
// zero-settings warm polls, and split persistence across structure edits (#7646).
func TestServingOversizedSnapshotSplitsAndMergesExactParity(t *testing.T) {
	for _, useProto := range []bool{false, true} {
		name := "json_gzip"
		if useProto {
			name = "protobuf"
		}
		t.Run(name, func(t *testing.T) {
			runServingOversizedSnapshotSplitParity(t, useProto)
		})
	}
}

func runServingOversizedSnapshotSplitParity(t *testing.T, useProto bool) {
	const (
		peerGuid = "peer-oversize-guid"
		// Production caps scaled by 1/1024: 72 MiB of settings took over a minute under -race.
		responseCap   = 64 << 10
		aggregateCap  = 128 << 10
		numInbounds   = 12 // 10 enabled + 2 disabled, ~6 KiB settings each -> ~72 KiB > responseCap
		sharedEmail   = "shared-7646@example.test"
		staleEmail    = "stale-home-7646@example.test"
		disabledEmail = "disabled-7646@example.test"
	)
	pad := strings.Repeat("x", 6<<10) // ~6 KiB per inbound settings preserves unknown fields verbatim

	peerDB := openSnapshotTestReader(t, initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "peer.db")))
	if err := peerDB.Create(&model.Setting{Key: "panelGuid", Value: peerGuid}).Error; err != nil {
		t.Fatal(err)
	}
	sharedClient := model.Client{
		Email: sharedEmail, ID: "22222222-2222-4222-8222-222222222201", SubID: "sub-shared", Enable: true, TotalGB: 10000,
	}
	staleClient := model.Client{
		Email: staleEmail, ID: "22222222-2222-4222-8222-222222222202", SubID: "sub-stale", Enable: true,
	}
	disabledClient := model.Client{
		Email: disabledEmail, ID: "22222222-2222-4222-8222-222222222203", SubID: "sub-dis", Enable: true,
	}
	records := []*model.ClientRecord{sharedClient.ToRecord(), staleClient.ToRecord(), disabledClient.ToRecord()}
	for _, rec := range records {
		if err := peerDB.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}

	makeOversizedSettings := func(tag string, clients []model.Client) string {
		rawClients, err := json.Marshal(clients)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"clients":%s,"unknownTag":%q,"opaquePad":%q}`, rawClients, tag, pad)
	}

	peerInbounds := make([]model.Inbound, numInbounds)
	for i := range numInbounds {
		tag := fmt.Sprintf("in-large-%02d", i+1)
		clients := []model.Client{sharedClient}
		if i == 0 {
			clients = append(clients, staleClient)
		}
		if i >= numInbounds-2 {
			clients = []model.Client{disabledClient}
		}
		peerInbounds[i] = model.Inbound{
			UserId:         1,
			Tag:            tag,
			Enable:         true,
			Port:           46000 + i,
			Protocol:       model.VLESS,
			Settings:       makeOversizedSettings(tag, clients),
			StreamSettings: fmt.Sprintf(`{"network":"tcp","opaqueStream":%d}`, i+1),
			Sniffing:       `{"enabled":true}`,
			Up:             int64((i + 1) * 100),
			Down:           int64((i + 1) * 200),
		}
	}
	if err := peerDB.Create(&peerInbounds).Error; err != nil {
		t.Fatal(err)
	}
	// Mark last two inbounds disabled explicitly (GORM default:true overrides false on Create).
	for i := numInbounds - 2; i < numInbounds; i++ {
		if err := peerDB.Model(&model.Inbound{}).Where("id = ?", peerInbounds[i].Id).UpdateColumn("enable", false).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, ib := range peerInbounds {
		if i < numInbounds-2 {
			if err := peerDB.Create(&model.ClientInbound{ClientId: records[0].Id, InboundId: ib.Id}).Error; err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				if err := peerDB.Create(&model.ClientInbound{ClientId: records[1].Id, InboundId: ib.Id}).Error; err != nil {
					t.Fatal(err)
				}
			}
		} else {
			if err := peerDB.Create(&model.ClientInbound{ClientId: records[2].Id, InboundId: ib.Id}).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	// Seed shared client traffic (counted once across 10 inbounds), stale home inbound_id, and disabled client traffic.
	for _, ct := range []xray.ClientTraffic{
		{InboundId: peerInbounds[0].Id, Email: sharedEmail, Enable: true, Up: 500, Down: 700, Total: 10000},
		{InboundId: 999999, Email: staleEmail, Enable: true, Up: 111, Down: 222},
		{InboundId: peerInbounds[numInbounds-1].Id, Email: disabledEmail, Enable: true, Up: 33, Down: 44},
	} {
		if err := peerDB.Create(&ct).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Build uncapped test-only expected V1 snapshot directly from peerDB for exact parity verification.
	expectedV1, err := nodeTrafficSnapshot(peerDB, 1, "", peerGuid, nodeSnapshotOptions{knownStructureRevision: "0", omitLastOnline: true})
	if err != nil {
		t.Fatalf("expected V1 snapshot: %v", err)
	}
	expectedJSONEnv, err := json.Marshal(struct {
		Success bool                           `json:"success"`
		Obj     *runtime.NodeTrafficSnapshotV1 `json:"obj"`
	}{true, expectedV1})
	if err != nil {
		t.Fatal(err)
	}
	expectedPBEnv, err := proto.Marshal(&nodepb.Envelope{
		Success: true,
		Obj:     &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: runtime.TrafficSnapshotToProto(expectedV1)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(expectedJSONEnv) <= responseCap || len(expectedPBEnv) <= responseCap {
		t.Fatalf("fixture V1 sizes json=%d pb=%d must both exceed the response cap (%d)", len(expectedJSONEnv), len(expectedPBEnv), responseCap)
	}

	var (
		sqlLog       = &snapshotReadLog{Interface: gormlogger.Discard}
		trackSQL     atomic.Bool
		manifestReqs atomic.Int64
		partReqs     atomic.Int64
		monoReqs     atomic.Int64
		peerDBGen    = database.ConnectionGeneration()
		capsHeader   = wirecodec.CapTrafficSnapshot + "," + wirecodec.CapTrafficSnapshotStructureParts
	)
	if useProto {
		capsHeader += "," + wirecodec.CapProtobuf
	}
	measuredPeerDB := peerDB.Session(&gorm.Session{Logger: sqlLog})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		readDB := peerDB
		if trackSQL.Load() {
			readDB = measuredPeerDB
		}
		w.Header().Set(wirecodec.CapsHeader, capsHeader)
		wantProto := useProto && strings.Contains(req.Header.Get("Accept"), wirecodec.MediaTypeProtobuf)
		if strings.HasSuffix(req.URL.Path, "/inbounds/catalog") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		if rawID := q.Get("structurePart"); rawID != "" {
			partReqs.Add(1)
			id, _ := strconv.Atoi(rawID)
			token := q.Get("partToken")
			ib, err := nodeTrafficSnapshotPart(readDB, peerDBGen, peerGuid, 1, id, token)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"success":false,"code":"` + wirecodec.SnapshotPartStaleCode + `","msg":"stale"}`))
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set(wirecodec.SnapshotPartTokenHeader, token)
			if wantProto {
				raw, _ := proto.Marshal(&nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_Inbound{Inbound: runtime.InboundPartToProto(ib)}})
				w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
				_, _ = w.Write(raw)
				return
			}
			raw, _ := json.Marshal(struct {
				Success bool           `json:"success"`
				Obj     *model.Inbound `json:"obj"`
			}{true, ib})
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
			_, _ = gz.Write(raw)
			_ = gz.Close()
			return
		}
		mode := q.Get("structureMode")
		if mode == "" {
			monoReqs.Add(1)
		} else {
			manifestReqs.Add(1)
		}
		snap, err := nodeTrafficSnapshotWithGen(readDB, peerDBGen, 1, q.Get("revision"), peerGuid, nodeSnapshotOptions{
			knownStructureRevision: q.Get("structureRevision"),
			omitLastOnline:         q.Get("omitLastOnline") == "1",
			structureMode:          mode,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if wantProto {
			raw, _ := proto.Marshal(&nodepb.Envelope{Success: true, Obj: &nodepb.Envelope_TrafficSnapshot{TrafficSnapshot: runtime.TrafficSnapshotToProto(snap)}})
			w.Header().Set("Content-Type", wirecodec.MediaTypeProtobuf)
			_, _ = w.Write(raw)
			return
		}
		raw, _ := json.Marshal(struct {
			Success bool                           `json:"success"`
			Obj     *runtime.NodeTrafficSnapshotV1 `json:"obj"`
		}{true, snap})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		_, _ = gz.Write(raw)
		_ = gz.Close()
	}))
	defer srv.Close()

	// Initialize master DB and node record.
	masterDB := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "master.db"))
	startSerializedWriter(t)
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	host, portStr, _ := strings.Cut(hostPort, ":")
	port, _ := strconv.Atoi(portStr)
	node := &model.Node{
		Name: "large-peer", Address: host, Scheme: "http", Port: port, BasePath: "/",
		ApiToken: "token", Enable: true, Status: "online", Guid: peerGuid,
		InboundSyncMode: "all", AllowPrivateAddress: true, TlsVerifyMode: "skip",
	}
	if err := masterDB.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	remote := runtime.NewRemote(node, nil)
	runtime.SetRemoteSizeCapsForTest(remote, responseCap, aggregateCap)
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatalf("negotiate capabilities: %v", err)
	}

	// Poll 1: monolithic V1 hits the response cap + 1 byte (size_limit) and switches to split mode.
	ctx1, diag1 := snapshotdiag.New(context.Background())
	if _, err := remote.FetchTrafficSnapshot(ctx1); runtime.SnapshotFetchFailure(err) != "size_limit" {
		t.Fatalf("Poll 1 err = %v (outcome=%q), want size_limit", err, runtime.SnapshotFetchFailure(err))
	}
	if diag1.Bytes != responseCap+1 {
		t.Fatalf("Poll 1 decoded bytes = %d, want %d (response cap + 1)", diag1.Bytes, responseCap+1)
	}

	// Poll 2: negotiated split fetch completes and matches uncapped V1 structure byte-for-byte.
	snap2, err := remote.FetchTrafficSnapshot(context.Background())
	if err != nil {
		t.Fatalf("Poll 2 split fetch: %v", err)
	}
	if len(snap2.Inbounds) != len(expectedV1.Structure.Inbounds) {
		t.Fatalf("assembled inbound count = %d, want %d", len(snap2.Inbounds), len(expectedV1.Structure.Inbounds))
	}
	for i, gotIb := range snap2.Inbounds {
		wantIb := expectedV1.Structure.Inbounds[i]
		if gotIb.Id != wantIb.Id || gotIb.Tag != wantIb.Tag || gotIb.Enable != wantIb.Enable ||
			gotIb.Settings != wantIb.Settings || gotIb.StreamSettings != wantIb.StreamSettings ||
			gotIb.Sniffing != wantIb.Sniffing || gotIb.OriginNodeGuid != wantIb.OriginNodeGuid {
			t.Fatalf("inbound[%d] parity mismatch: id=%d/%d tag=%s/%s enable=%t/%t", i, gotIb.Id, wantIb.Id, gotIb.Tag, wantIb.Tag, gotIb.Enable, wantIb.Enable)
		}
	}
	if snap2.Inbounds[numInbounds-1].Enable {
		t.Fatal("disabled inbound was not preserved as disabled")
	}

	// Merge into master DB and verify shared-client traffic counted once + disabled inbounds preserved.
	svc := &InboundService{}
	if _, err := svc.SetRemoteTraffic(node.Id, snap2, false, false); err != nil {
		t.Fatalf("SetRemoteTraffic(split cold): %v", err)
	}
	var sharedRow xray.ClientTraffic
	if err := masterDB.Where("email = ?", sharedEmail).First(&sharedRow).Error; err != nil || sharedRow.Up != 500 || sharedRow.Down != 700 {
		t.Fatalf("shared client merged traffic = (%d,%d) err=%v, want (500,700) counted once", sharedRow.Up, sharedRow.Down, err)
	}
	var staleRow xray.ClientTraffic
	if err := masterDB.Where("email = ?", staleEmail).First(&staleRow).Error; err != nil || staleRow.Up != 111 || staleRow.Down != 222 {
		t.Fatalf("stale-home client merged traffic = (%d,%d) err=%v, want (111,222)", staleRow.Up, staleRow.Down, err)
	}

	// Poll 3 (warm): counter-only update executes zero inbound Settings SQL reads and zero part RPCs.
	if err := peerDB.Model(&xray.ClientTraffic{}).Where("email = ?", sharedEmail).Updates(map[string]any{"up": 650, "down": 900}).Error; err != nil {
		t.Fatal(err)
	}
	partsBeforeWarm := partReqs.Load()
	sqlLog.statements = nil
	trackSQL.Store(true)
	snap3, err := remote.FetchTrafficSnapshot(context.Background())
	trackSQL.Store(false)
	if err != nil {
		t.Fatalf("Poll 3 warm fetch: %v", err)
	}
	if partReqs.Load() != partsBeforeWarm {
		t.Fatalf("warm poll issued %d part RPCs, want 0", partReqs.Load()-partsBeforeWarm)
	}
	for _, stmt := range sqlLog.statements {
		if strings.Contains(strings.ToLower(stmt), "select * from") && strings.Contains(strings.ToLower(stmt), "inbounds") {
			t.Fatalf("warm poll materialized full inbounds row: %s", stmt)
		}
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snap3, false, false); err != nil {
		t.Fatalf("SetRemoteTraffic(warm): %v", err)
	}
	if err := masterDB.Where("email = ?", sharedEmail).First(&sharedRow).Error; err != nil || sharedRow.Up != 650 || sharedRow.Down != 900 {
		t.Fatalf("shared client after warm delta = (%d,%d) err=%v, want (650,900)", sharedRow.Up, sharedRow.Down, err)
	}

	// Poll 4 (changed config): uses split directly with zero monolithic retry and merges exact delta.
	if err := peerDB.Model(&model.Inbound{}).Where("id = ?", peerInbounds[0].Id).Update("remark", "updated-remark").Error; err != nil {
		t.Fatal(err)
	}
	if err := peerDB.Model(&xray.ClientTraffic{}).Where("email = ?", sharedEmail).Update("up", 800).Error; err != nil {
		t.Fatal(err)
	}
	snap4, err := remote.FetchTrafficSnapshot(context.Background())
	if err != nil {
		t.Fatalf("Poll 4 changed-structure split fetch: %v", err)
	}
	if monoReqs.Load() != 1 {
		t.Fatalf("monolithic requests = %d, want 1 (never retry monolithic after switching to split)", monoReqs.Load())
	}
	if snap4.Inbounds[0].Remark != "updated-remark" {
		t.Fatalf("updated remark = %q, want updated-remark", snap4.Inbounds[0].Remark)
	}
	if _, err := svc.SetRemoteTraffic(node.Id, snap4, false, false); err != nil {
		t.Fatalf("SetRemoteTraffic(changed): %v", err)
	}
	if err := masterDB.Where("email = ?", sharedEmail).First(&sharedRow).Error; err != nil || sharedRow.Up != 800 || sharedRow.Down != 900 {
		t.Fatalf("shared client after changed delta = (%d,%d) err=%v, want (800,900)", sharedRow.Up, sharedRow.Down, err)
	}
}

// Verify manifest/part token consistency across counter-only updates, structural edits,
// delete/recreate, missing/malformed snapshot_revision, boot ID changes, and GUID changes (#7646).
func TestNodeSnapshotPartRevisionConsistencyAndFailClosed(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	svc := &InboundService{}

	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "peer-part-guid"}).Error; err != nil {
		t.Fatal(err)
	}
	ib1 := &model.Inbound{UserId: 1, Tag: "part-1", Enable: true, Port: 46101, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	ib2 := &model.Inbound{UserId: 1, Tag: "part-2", Enable: true, Port: 46102, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(ib1).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(ib2).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib2.Id).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	manifest, err := svc.GetNodeTrafficSnapshotWithMode(ctx, 1, "", "0", true, runtime.SnapshotStructureModePartsV1)
	if err != nil {
		t.Fatalf("GetNodeTrafficSnapshotWithMode: %v", err)
	}
	if manifest.Structure == nil || manifest.Structure.Inbounds != nil || len(manifest.Structure.InboundRefs) != 2 {
		t.Fatalf("unexpected manifest structure: %+v", manifest.Structure)
	}
	ref1, ref2 := manifest.Structure.InboundRefs[0], manifest.Structure.InboundRefs[1]
	if ref1.ID != ib1.Id || ref2.ID != ib2.Id {
		t.Fatalf("manifest refs order = [%d,%d], want [%d,%d]", ref1.ID, ref2.ID, ib1.Id, ib2.Id)
	}

	// Counter-only (up/down) write must NOT invalidate the part token.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib1.Id).Updates(map[string]any{"up": 999, "down": 888}).Error; err != nil {
		t.Fatal(err)
	}
	part1, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, ref1.ID, ref1.Token)
	if err != nil || part1.Id != ib1.Id || part1.Up != 0 || part1.Down != 0 || part1.OriginNodeGuid != "peer-part-guid" {
		t.Fatalf("part1 after counter-only update = %+v (%v)", part1, err)
	}
	part2, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, ref2.ID, ref2.Token)
	if err != nil || part2.Id != ib2.Id || part2.Enable {
		t.Fatalf("disabled part2 = %+v (%v), want disabled", part2, err)
	}

	// Structural edit on ib1 invalidates ref1 token cleanly with ErrSnapshotPartStale.
	if err := db.Model(&model.Inbound{}).Where("id = ?", ib1.Id).Update("remark", "changed").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, ref1.ID, ref1.Token); !errors.Is(err, ErrSnapshotPartStale) {
		t.Fatalf("stale part after edit err = %v, want ErrSnapshotPartStale", err)
	}

	// Delete and recreate inbound ID invalidates token.
	if err := db.Delete(&model.Inbound{}, ib2.Id).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, ref2.ID, ref2.Token); !errors.Is(err, ErrSnapshotPartStale) {
		t.Fatalf("deleted part err = %v, want ErrSnapshotPartStale", err)
	}

	// Peer restart (nodeSnapshotBootID change) invalidates previously issued tokens.
	manifest2, err := svc.GetNodeTrafficSnapshotWithMode(ctx, 1, "", "0", true, runtime.SnapshotStructureModePartsV1)
	if err != nil || len(manifest2.Structure.InboundRefs) != 1 {
		t.Fatalf("manifest2 = %+v (%v)", manifest2, err)
	}
	freshRef := manifest2.Structure.InboundRefs[0]
	prevBoot := nodeSnapshotBootID
	nodeSnapshotBootID = uuid.NewString()
	t.Cleanup(func() { nodeSnapshotBootID = prevBoot })
	if _, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, freshRef.ID, freshRef.Token); !errors.Is(err, ErrSnapshotPartStale) {
		t.Fatalf("boot ID change err = %v, want ErrSnapshotPartStale", err)
	}
	nodeSnapshotBootID = prevBoot

	// panelGuid change invalidates previously issued tokens.
	if err := db.Model(&model.Setting{}).Where("key = ?", "panelGuid").Update("value", "peer-part-guid-new").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, freshRef.ID, freshRef.Token); !errors.Is(err, ErrSnapshotPartStale) {
		t.Fatalf("panelGuid change err = %v, want ErrSnapshotPartStale", err)
	}

	// Missing or malformed snapshot_revision must fail closed without repairing in GET.
	if err := database.WithInboundSnapshotRevisionTriggerSuspended(db, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE inbounds SET snapshot_revision = ? WHERE id = ?", "not-hex", ib1.Id).Error
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNodeTrafficSnapshotWithMode(ctx, 1, "", "0", true, runtime.SnapshotStructureModePartsV1); !errors.Is(err, ErrSnapshotRevisionInvalid) {
		t.Fatalf("malformed revision manifest err = %v, want ErrSnapshotRevisionInvalid", err)
	}
	if _, err := svc.GetNodeTrafficSnapshotPart(ctx, 1, ib1.Id, freshRef.Token); !errors.Is(err, ErrSnapshotRevisionInvalid) {
		t.Fatalf("malformed revision part err = %v, want ErrSnapshotRevisionInvalid", err)
	}
	// Verify GET did not mutate the malformed revision column.
	var storedRev string
	if err := db.Model(&model.Inbound{}).Select("snapshot_revision").Where("id = ?", ib1.Id).Scan(&storedRev).Error; err != nil || storedRev != "not-hex" {
		t.Fatalf("GET mutated snapshot_revision to %q (%v)", storedRev, err)
	}

	// Verify exact field parity on an empty peer (retains normal empty full structure).
	if err := db.Exec("DELETE FROM inbounds").Error; err != nil {
		t.Fatal(err)
	}
	emptySnap, err := svc.GetNodeTrafficSnapshotWithMode(ctx, 1, "", "0", true, runtime.SnapshotStructureModePartsV1)
	if err != nil {
		t.Fatalf("empty peer split manifest: %v", err)
	}
	if emptySnap.Structure == nil || emptySnap.Structure.Inbounds == nil || len(emptySnap.Structure.Inbounds) != 0 || emptySnap.Structure.InboundRefs != nil {
		t.Fatalf("empty peer structure = %+v, want empty non-nil Inbounds and nil InboundRefs", emptySnap.Structure)
	}
}

// Verify DB pool reopen (ConnectionGeneration bump) invalidates issued part tokens (#7646).
func TestNodeSnapshotPartTokenInvalidatedByDBGeneration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "reopen.db")
	initNodeSnapshotDB(t, dbPath)
	db := database.GetDB()
	if err := db.Create(&model.Setting{Key: "panelGuid", Value: "peer-reopen-guid"}).Error; err != nil {
		t.Fatal(err)
	}
	ib := &model.Inbound{UserId: 1, Tag: "reopen-1", Enable: true, Port: 46201, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	if err := db.Create(ib).Error; err != nil {
		t.Fatal(err)
	}
	svc := &InboundService{}
	manifest, err := svc.GetNodeTrafficSnapshotWithMode(t.Context(), 1, "", "0", true, runtime.SnapshotStructureModePartsV1)
	if err != nil || manifest.Structure == nil || len(manifest.Structure.InboundRefs) != 1 {
		t.Fatalf("manifest before reopen = %+v (%v)", manifest, err)
	}
	ref := manifest.Structure.InboundRefs[0]

	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	if err := database.InitDB(dbPath); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNodeTrafficSnapshotPart(t.Context(), 1, ref.ID, ref.Token); !errors.Is(err, ErrSnapshotPartStale) {
		t.Fatalf("part after DB reopen err = %v, want ErrSnapshotPartStale", err)
	}
}

// Verify split snapshots through scheduled authority/fenced merge preserve counters, disabled rows,
// unknown fields, pending resets/deletes, and recover exact deltas after stale/cap/identity/cancel faults (#7646).
func TestSplitSnapshotFencedScheduledMergeRecovery(t *testing.T) {
	const (
		peerGuid     = "fenced-split-peer-guid"
		sharedEmail  = "fenced-shared@example.test"
		resetEmail   = "fenced-reset@example.test"
		deletedEmail = "fenced-deleted@example.test"
	)

	peerDB := openSnapshotTestReader(t, initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "peer.db")))
	if err := peerDB.Create(&model.Setting{Key: "panelGuid", Value: peerGuid}).Error; err != nil {
		t.Fatal(err)
	}
	sharedClient := model.Client{Email: sharedEmail, ID: "33333333-3333-4333-8333-333333333301", SubID: "sub-f1", Enable: true, TotalGB: 50000}
	resetClient := model.Client{Email: resetEmail, ID: "33333333-3333-4333-8333-333333333302", SubID: "sub-f2", Enable: true}
	deletedClient := model.Client{Email: deletedEmail, ID: "33333333-3333-4333-8333-333333333303", SubID: "sub-f3", Enable: true}
	peerRecs := []*model.ClientRecord{sharedClient.ToRecord(), resetClient.ToRecord(), deletedClient.ToRecord()}
	for _, rec := range peerRecs {
		if err := peerDB.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	mkSettings := func(tag string, clients []model.Client) string {
		raw, err := json.Marshal(clients)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`{"clients":%s,"unknownPeerField":%q}`, raw, tag)
	}
	ibA := model.Inbound{UserId: 1, Tag: "fenced-a", Enable: true, Port: 46601, Protocol: model.VLESS, Settings: mkSettings("a", []model.Client{sharedClient, resetClient, deletedClient}), Up: 10, Down: 20}
	ibB := model.Inbound{UserId: 1, Tag: "fenced-b", Enable: true, Port: 46602, Protocol: model.VLESS, Settings: mkSettings("b", []model.Client{sharedClient}), Up: 30, Down: 40}
	ibDis := model.Inbound{UserId: 1, Tag: "fenced-disabled", Enable: true, Port: 46603, Protocol: model.VLESS, Settings: mkSettings("dis", []model.Client{sharedClient})}
	ibExtra := model.Inbound{UserId: 1, Tag: "fenced-unadopted", Enable: true, Port: 46604, Protocol: model.VLESS, Settings: `{"clients":[]}`}
	for _, ib := range []*model.Inbound{&ibA, &ibB, &ibDis, &ibExtra} {
		if err := peerDB.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := peerDB.Model(&model.Inbound{}).Where("id = ?", ibDis.Id).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	for _, link := range []model.ClientInbound{
		{ClientId: peerRecs[0].Id, InboundId: ibA.Id},
		{ClientId: peerRecs[0].Id, InboundId: ibB.Id},
		{ClientId: peerRecs[0].Id, InboundId: ibDis.Id},
		{ClientId: peerRecs[1].Id, InboundId: ibA.Id},
		{ClientId: peerRecs[2].Id, InboundId: ibA.Id},
	} {
		if err := peerDB.Create(&link).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, ct := range []xray.ClientTraffic{
		{InboundId: ibA.Id, Email: sharedEmail, Enable: true, Up: 400, Down: 600, Total: 50000},
		{InboundId: ibA.Id, Email: resetEmail, Enable: true, Up: 90, Down: 80},
		{InboundId: ibA.Id, Email: deletedEmail, Enable: true, Up: 77, Down: 88},
	} {
		if err := peerDB.Create(&ct).Error; err != nil {
			t.Fatal(err)
		}
	}

	var (
		peerDBGen     = database.ConnectionGeneration()
		forceOversize atomic.Bool
		faultMode     atomic.Int32 // 0=none, 1=stale part2, 2=drop split cap on part2, 3=cancel on part2, 4=identity change on part2
		cancelPart    atomic.Pointer[context.CancelFunc]
		onIdentity    atomic.Pointer[func()]
	)
	forceOversize.Store(true)
	splitCaps := wirecodec.CapTrafficSnapshot + "," + wirecodec.CapTrafficSnapshotStructureParts

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		w.Header().Set(wirecodec.CapsHeader, splitCaps)
		if strings.HasSuffix(req.URL.Path, "/inbounds/catalog") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"success":true,"obj":[]}`))
			return
		}
		if rawID := q.Get("structurePart"); rawID != "" {
			id, _ := strconv.Atoi(rawID)
			token := q.Get("partToken")
			if id == ibB.Id {
				switch faultMode.Swap(0) {
				case 1:
					_ = peerDB.Model(&model.Inbound{}).Where("id = ?", ibB.Id).Update("remark", "stale-edit").Error
				case 2:
					w.Header().Set(wirecodec.CapsHeader, wirecodec.CapTrafficSnapshot)
				case 3:
					if fn := cancelPart.Load(); fn != nil {
						(*fn)()
						<-req.Context().Done()
						return
					}
				case 4:
					if fn := onIdentity.Load(); fn != nil {
						(*fn)()
					}
				}
			}
			ib, err := nodeTrafficSnapshotPart(peerDB, peerDBGen, peerGuid, 1, id, token)
			if err != nil {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"success":false,"code":"` + wirecodec.SnapshotPartStaleCode + `","msg":"stale"}`))
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set(wirecodec.SnapshotPartTokenHeader, token)
			raw, _ := json.Marshal(struct {
				Success bool           `json:"success"`
				Obj     *model.Inbound `json:"obj"`
			}{true, ib})
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(raw)
			return
		}
		if q.Get("structureMode") == "" && forceOversize.Swap(false) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa((64<<20)+1))
			w.WriteHeader(http.StatusOK)
			return
		}
		snap, err := nodeTrafficSnapshotWithGen(peerDB, peerDBGen, 1, q.Get("revision"), peerGuid, nodeSnapshotOptions{
			knownStructureRevision: q.Get("structureRevision"),
			omitLastOnline:         q.Get("omitLastOnline") == "1",
			structureMode:          q.Get("structureMode"),
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		raw, _ := json.Marshal(struct {
			Success bool                           `json:"success"`
			Obj     *runtime.NodeTrafficSnapshotV1 `json:"obj"`
		}{true, snap})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	// Seed master DB with enrolled node, managed inbounds (excluding ibExtra), pending reset, and pending delete.
	masterDB := initNodeSnapshotDB(t, filepath.Join(t.TempDir(), "master.db"))
	startSerializedWriter(t)
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	host, portStr, _ := strings.Cut(hostPort, ":")
	port, _ := strconv.Atoi(portStr)
	node := &model.Node{
		Name: "fenced-peer", Address: host, Scheme: "http", Port: port, BasePath: "/",
		ApiToken: "token", Enable: true, Status: "online", Guid: peerGuid,
		ConfigDirty: true, ConfigDirtyAt: 7,
		InboundSyncMode: "all", InboundsAdoptedAt: 1, AllowPrivateAddress: true, TlsVerifyMode: "skip",
	}
	if err := masterDB.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	mShared := sharedClient.ToRecord()
	mReset := resetClient.ToRecord()
	for _, rec := range []*model.ClientRecord{mShared, mReset} {
		if err := masterDB.Create(rec).Error; err != nil {
			t.Fatal(err)
		}
	}
	mIbA := &model.Inbound{UserId: 1, NodeID: &node.Id, OriginNodeGuid: peerGuid, Tag: "fenced-a", Enable: true, Port: 46601, Protocol: model.VLESS, Settings: mkSettings("a", []model.Client{sharedClient, resetClient})}
	mIbB := &model.Inbound{UserId: 1, NodeID: &node.Id, OriginNodeGuid: peerGuid, Tag: "fenced-b", Enable: true, Port: 46602, Protocol: model.VLESS, Settings: ibB.Settings}
	mIbDis := &model.Inbound{UserId: 1, NodeID: &node.Id, OriginNodeGuid: peerGuid, Tag: "fenced-disabled", Enable: true, Port: 46603, Protocol: model.VLESS, Settings: ibDis.Settings}
	for _, ib := range []*model.Inbound{mIbA, mIbB, mIbDis} {
		if err := masterDB.Create(ib).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := masterDB.Model(&model.Inbound{}).Where("id = ?", mIbDis.Id).UpdateColumn("enable", false).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.ClientInbound{ClientId: mShared.Id, InboundId: mIbA.Id},
		&model.ClientInbound{ClientId: mShared.Id, InboundId: mIbB.Id},
		&model.ClientInbound{ClientId: mShared.Id, InboundId: mIbDis.Id},
		&model.ClientInbound{ClientId: mReset.Id, InboundId: mIbA.Id},
		&xray.ClientTraffic{InboundId: mIbA.Id, Email: sharedEmail, Enable: true, Up: 100, Down: 200, Total: 50000},
		&model.NodeClientTraffic{NodeId: node.Id, Email: sharedEmail, Up: 100, Down: 200},
		&xray.ClientTraffic{InboundId: mIbA.Id, Email: resetEmail, Enable: true},
		&model.NodePendingReset{NodeId: node.Id, Email: resetEmail, QueuedAt: 1},
		&model.NodePendingClientDelete{NodeId: node.Id, Email: deletedEmail, ClientId: 99, Generation: "gen-del-1", LastAttemptAt: 1},
	} {
		if err := masterDB.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	mgr := runtime.NewManager(runtime.LocalDeps{})
	remote, err := mgr.RemoteFor(node)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.ListInboundOptions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := remote.FetchTrafficSnapshot(t.Context()); runtime.SnapshotFetchFailure(err) != "size_limit" {
		t.Fatalf("discovery err = %v, want size_limit", err)
	}

	svc := &InboundService{}
	fence := &NodeConfigFence{}
	mergeSplit := func(snap *runtime.TrafficSnapshot) {
		t.Helper()
		auth, err := fence.Capture(t.Context(), node)
		if err != nil {
			t.Fatal(err)
		}
		stamp, err := ReadNodeMovePollStamp(t.Context(), node.Id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.MergeScheduledNodeTraffic(t.Context(), node, snap, svc.BeginNodeOnlinePoll(node.Id), snap.ObservedAt, stamp, auth, false, nil); err != nil {
			t.Fatalf("MergeScheduledNodeTraffic: %v", err)
		}
	}

	// Poll 1: baseline cold split merges exact counters, preserves disabled/pending reset/delete, and never adopts ibExtra.
	snap1, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatalf("baseline split fetch: %v", err)
	}
	mergeSplit(snap1)
	assertCounters := func(wantSharedUp, wantSharedDown int64) {
		t.Helper()
		var sRow, rRow xray.ClientTraffic
		if err := masterDB.Where("email = ?", sharedEmail).First(&sRow).Error; err != nil || sRow.Up != wantSharedUp || sRow.Down != wantSharedDown {
			t.Fatalf("shared counters = (%d,%d) err=%v, want (%d,%d)", sRow.Up, sRow.Down, err, wantSharedUp, wantSharedDown)
		}
		if err := masterDB.Where("email = ?", resetEmail).First(&rRow).Error; err != nil || rRow.Up != 0 || rRow.Down != 0 {
			t.Fatalf("pending-reset client must stay frozen at (0,0), got (%d,%d) err=%v", rRow.Up, rRow.Down, err)
		}
		var delCount int64
		if err := masterDB.Model(&model.ClientRecord{}).Where("email = ?", deletedEmail).Count(&delCount).Error; err != nil || delCount != 0 {
			t.Fatalf("pending-delete client resurrected: count=%d err=%v", delCount, err)
		}
		var extraCount int64
		if err := masterDB.Model(&model.Inbound{}).Where("tag = ?", "fenced-unadopted").Count(&extraCount).Error; err != nil || extraCount != 0 {
			t.Fatalf("false adoption of unadopted inbound: count=%d err=%v", extraCount, err)
		}
		var disRow model.Inbound
		if err := masterDB.First(&disRow, mIbDis.Id).Error; err != nil || disRow.Enable || !strings.Contains(disRow.Settings, `"unknownPeerField":"dis"`) {
			t.Fatalf("disabled inbound corrupted: enable=%t settings=%s err=%v", disRow.Enable, disRow.Settings, err)
		}
	}
	assertCounters(400, 600)

	// Advance peer counters and trigger structural change; inject stale_part, capability, cancel, and identity faults.
	if err := peerDB.Model(&xray.ClientTraffic{}).Where("email = ?", sharedEmail).Updates(map[string]any{"up": 550, "down": 850}).Error; err != nil {
		t.Fatal(err)
	}
	if err := peerDB.Model(&model.Inbound{}).Where("id = ?", ibA.Id).Update("remark", "changed-1").Error; err != nil {
		t.Fatal(err)
	}

	faultMode.Store(1)
	if _, err := remote.FetchTrafficSnapshot(t.Context()); runtime.SnapshotFetchFailure(err) != "stale_part" {
		t.Fatalf("stale_part fault got %v", err)
	}
	assertCounters(400, 600)

	faultMode.Store(2)
	if _, err := remote.FetchTrafficSnapshot(t.Context()); runtime.SnapshotFetchFailure(err) != "capability" {
		t.Fatalf("capability fault got %v", err)
	}
	assertCounters(400, 600)

	cCtx, cCancel := context.WithCancel(t.Context())
	cancelPart.Store(&cCancel)
	faultMode.Store(3)
	if _, err := remote.FetchTrafficSnapshot(cCtx); runtime.SnapshotFetchFailure(err) != "canceled" {
		t.Fatalf("cancel fault got %v", err)
	}
	cancelPart.Store(nil)
	assertCounters(400, 600)

	// Trigger mid-assembly peer identity change -> returns "identity", clears cache, preserves counters.
	invFn := func() { mgr.InvalidateNodeSnapshot(node.Id) }
	onIdentity.Store(&invFn)
	faultMode.Store(4)
	if _, err := remote.FetchTrafficSnapshot(t.Context()); runtime.SnapshotFetchFailure(err) != "identity" {
		t.Fatalf("mid-assembly identity fault got %v", err)
	}
	onIdentity.Store(nil)
	assertCounters(400, 600)

	// Re-discover split mode after identity reset and verify next good split applies exact delta (+150/+250 -> 550/850).
	forceOversize.Store(true)
	if _, err := remote.FetchTrafficSnapshot(t.Context()); runtime.SnapshotFetchFailure(err) != "size_limit" {
		t.Fatalf("post-identity discovery err = %v, want size_limit", err)
	}

	// Next good split fetch applies the exact incremental delta (+150/+250 -> 550/850).
	snapRecover, err := remote.FetchTrafficSnapshot(t.Context())
	if err != nil {
		t.Fatalf("recovery split fetch: %v", err)
	}
	if snapRecover.ObservedAt.IsZero() || time.Since(snapRecover.ObservedAt) > time.Minute {
		t.Fatalf("recovery ObservedAt invalid: %v", snapRecover.ObservedAt)
	}
	mergeSplit(snapRecover)
	assertCounters(550, 850)
}
