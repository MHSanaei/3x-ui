package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestGetNodePendingDeletesDiagnostics(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &NodeService{}

	mkNode := func(name string, enable bool, status string) model.Node {
		n := model.Node{
			Name: name, Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
			ApiToken: "secret-token-" + name, Enable: enable, Status: status, AllowPrivateAddress: true,
		}
		if err := db.Create(&n).Error; err != nil {
			t.Fatalf("create node %s: %v", name, err)
		}
		if !enable {
			if err := db.Model(&n).Update("enable", false).Error; err != nil {
				t.Fatalf("disable node %s: %v", name, err)
			}
		}
		return n
	}

	nodeA := mkNode("node-a", true, "online")
	nodeB := mkNode("node-b", false, "offline")
	nodeEmpty := mkNode("node-empty", true, "offline")

	// Seed 211 tickets on nodeA and 271 tickets on nodeB (482 total) with ZERO master client rows.
	baseQueuedMs := int64(1700000000000)
	baseAttemptNs := time.UnixMilli(1700000060000).UnixNano()
	zeroRecord := 0
	posRecord := 42

	seedBatch := make([]model.NodePendingClientDelete, 0, 482)
	wantNodeA := make([]string, 0, 211)
	longASCIICursor := "a-049-" + strings.Repeat("a", 560) + "@example.test"
	longUTF8Cursor := "a-099-" + strings.Repeat("ت", 280) + "@example.test"
	for i := range 211 {
		email := fmt.Sprintf("a-%03d@example.test", i)
		state := "receiver_identity_mismatch"
		queued := baseQueuedMs + int64(i)*1000
		attempt := baseAttemptNs + int64(i)*int64(time.Second)
		var rem *int
		switch i {
		case 0:
			email = "Alice-Case@example.test"
			state = ""
			rem = &posRecord
		case 1:
			email = "alice-case@example.test"
			state = "original_identity_unavailable"
			queued = 0
			attempt = 0
			rem = &zeroRecord
		case 2:
			email = "ÉCase-A@example.test"
			state = "bound_peer_required"
		case 3:
			email = "écase-a@example.test"
			state = "unexpected_custom_state_secret"
		case 49:
			email = longASCIICursor
		case 99:
			email = longUTF8Cursor
		}
		wantNodeA = append(wantNodeA, email)
		seedBatch = append(seedBatch, model.NodePendingClientDelete{
			NodeId:        nodeA.Id,
			Email:         email,
			ClientId:      1000 + i,
			Generation:    fmt.Sprintf("gen-a-%d", i),
			Identity:      strings.Repeat("f", 64),
			RemoteRecord:  rem,
			RemoteVersion: "secret-remote-version",
			QueuedAt:      queued,
			LastAttemptAt: attempt,
			RecoveryState: state,
		})
	}
	for i := range 271 {
		seedBatch = append(seedBatch, model.NodePendingClientDelete{
			NodeId:        nodeB.Id,
			Email:         fmt.Sprintf("b-%03d@example.test", i),
			ClientId:      2000 + i,
			Generation:    fmt.Sprintf("gen-b-%d", i),
			Identity:      strings.Repeat("e", 64),
			QueuedAt:      baseQueuedMs + 5000 + int64(i)*1000,
			LastAttemptAt: baseAttemptNs + 10*int64(time.Second) + int64(i)*int64(time.Second),
			RecoveryState: "receiver_identity_mismatch",
		})
	}
	if err := db.Transaction(func(tx *gorm.DB) error {
		for i := range seedBatch {
			if err := tx.Create(&seedBatch[i]).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed 482 pending deletes: %v", err)
	}

	// Track both Query and Row callbacks (trackAddOrphanReads pattern) to prove exact SELECT counts,
	// explicit projection/limit/table scope, and zero writes across every query path.
	var selectSQLs []string
	var writes int
	const cbName = "test:pending_deletes_readonly"
	unquote := strings.NewReplacer("\"", "", "`", "")
	countSelect := func(tx *gorm.DB) {
		rawSQL := strings.TrimSpace(tx.Statement.SQL.String())
		upper := strings.ToUpper(unquote.Replace(rawSQL))
		if !strings.HasPrefix(upper, "SELECT ") {
			return
		}
		selectSQLs = append(selectSQLs, upper)
		if strings.Contains(upper, "SELECT *") {
			t.Errorf("pending-delete diagnostics used SELECT *: %s", rawSQL)
		}
		if !strings.Contains(upper, "FROM NODES") && !strings.Contains(upper, "FROM NODE_PENDING_CLIENT_DELETES") {
			t.Errorf("unexpected table in pending-delete diagnostics: %s", rawSQL)
		}
		for _, forbiddenTable := range []string{"FROM CLIENTS", "FROM INBOUNDS", "FROM CLIENT_INBOUNDS", "FROM SETTINGS"} {
			if strings.Contains(upper, forbiddenTable) {
				t.Errorf("unexpected table scan in pending-delete diagnostics: %s", rawSQL)
			}
		}
	}
	countWrite := func(tx *gorm.DB) {
		writes++
		t.Errorf("read-only diagnostics executed write SQL: %s", tx.Statement.SQL.String())
	}
	if err := db.Callback().Query().After("gorm:query").Register(cbName, countSelect); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().After("gorm:row").Register(cbName, countSelect); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Create().After("gorm:create").Register(cbName, countWrite); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Update().After("gorm:update").Register(cbName, countWrite); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Delete().After("gorm:delete").Register(cbName, countWrite); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Query().Remove(cbName); err != nil {
			t.Error(err)
		}
		if err := db.Callback().Row().Remove(cbName); err != nil {
			t.Error(err)
		}
		_ = db.Callback().Create().Remove(cbName)
		_ = db.Callback().Update().Remove(cbName)
		_ = db.Callback().Delete().Remove(cbName)
	})

	// Walk all 5 pages of node A (default limit 50 -> 50, 50, 50, 50, 11).
	seenA := make([]string, 0, 211)
	byEmailA := make(map[string]NodePendingDeleteItem, 211)
	cursor := ""
	pages := 0
	var summaryA *NodePendingDeletesSummary
	for {
		selectSQLs = nil
		includeSummary := pages == 0
		page, err := svc.GetNodePendingDeletes(t.Context(), nodeA.Id, NodePendingDeletesParams{
			AfterEmail:     cursor,
			IncludeSummary: includeSummary,
		})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		wantSelects := 2
		if includeSummary {
			wantSelects = 3
		}
		if len(selectSQLs) != wantSelects {
			t.Fatalf("page %d executed %d SELECTs, want exactly %d: %v", pages+1, len(selectSQLs), wantSelects, selectSQLs)
		}
		pageSQL := selectSQLs[1]
		if !strings.Contains(pageSQL, "FROM NODE_PENDING_CLIENT_DELETES") ||
			!strings.Contains(pageSQL, "LIMIT") ||
			!strings.Contains(pageSQL, "ORDER BY EMAIL ASC") ||
			!strings.Contains(pageSQL, "EMAIL, RECOVERY_STATE, QUEUED_AT, LAST_ATTEMPT_AT, REMOTE_RECORD") {
			t.Fatalf("page %d SQL missing expected projection/order/limit: %s", pages+1, pageSQL)
		}
		if includeSummary {
			summaryA = page.Summary
		} else if page.Summary != nil {
			t.Fatalf("page %d unexpectedly included summary", pages+1)
		}
		// Ensure serialized JSON never exposes secrets, raw recovery_state text, or binding tokens.
		rawJSON, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{
			strings.Repeat("f", 16), "secret-remote-version", "secret-token-",
			"unexpected_custom_state_secret", `"remoteRecord"`, `"remoteVersion"`, `"generation"`, `"clientId"`,
		} {
			if strings.Contains(string(rawJSON), forbidden) {
				t.Fatalf("diagnostics JSON leaked forbidden token %q: %s", forbidden, rawJSON)
			}
		}
		for _, item := range page.Items {
			seenA = append(seenA, item.Email)
			byEmailA[item.Email] = item
		}
		pages++
		if !page.HasMore {
			break
		}
		if page.NextCursor == "" {
			t.Fatal("HasMore=true with empty NextCursor")
		}
		cursor = page.NextCursor
	}
	if pages != 5 || len(seenA) != 211 || len(byEmailA) != 211 {
		t.Fatalf("nodeA pagination = pages:%d seen:%d unique:%d, want 5 / 211 / 211", pages, len(seenA), len(byEmailA))
	}
	for _, want := range wantNodeA {
		if _, ok := byEmailA[want]; !ok {
			t.Fatalf("missing seeded email %q from paginated walk", want)
		}
	}
	if summaryA == nil || summaryA.TotalPending != 211 || summaryA.Quarantined != 210 ||
		summaryA.CountsByReason.Ordinary != 1 ||
		summaryA.CountsByReason.OriginalIdentityUnavailable != 1 ||
		summaryA.CountsByReason.BoundPeerRequired != 1 ||
		summaryA.CountsByReason.Other != 1 ||
		summaryA.CountsByReason.ReceiverIdentityMismatch != 207 {
		t.Fatalf("unexpected nodeA summary: %+v", summaryA)
	}
	if summaryA.OldestQueuedAt == nil || *summaryA.OldestQueuedAt != baseQueuedMs {
		t.Fatalf("nodeA OldestQueuedAt = %v, want %d", summaryA.OldestQueuedAt, baseQueuedMs)
	}
	// Row 1 has last_attempt_at=0 (never attempted => immediately eligible => nil summary NextRetryAfterAt).
	if summaryA.NextRetryAfterAt != nil {
		t.Fatalf("nodeA NextRetryAfterAt = %v, want nil (never-attempted ticket is immediately eligible)", *summaryA.NextRetryAfterAt)
	}

	// Verify exact item-level mapping: stages, ns->ms conversion, zero times, fixed reason categories.
	if item := byEmailA["Alice-Case@example.test"]; item.Reason != NodePendingDeleteReasonOrdinary ||
		item.BindingStage != NodePendingDeleteStageBound ||
		item.LastAttemptAt == nil || *item.LastAttemptAt != 1700000060000 ||
		item.NextRetryAfterAt == nil || *item.NextRetryAfterAt != 1700000060000+nodeClientDeleteRetryDelay.Milliseconds() {
		t.Fatalf("ordinary bound item = %+v", item)
	}
	if item := byEmailA["alice-case@example.test"]; item.Reason != NodePendingDeleteReasonOriginalIdentityUnavailable ||
		item.BindingStage != NodePendingDeleteStageVerificationOnly ||
		item.QueuedAt != nil || item.LastAttemptAt != nil || item.NextRetryAfterAt != nil {
		t.Fatalf("legacy zero-time verification-only item = %+v", item)
	}
	if item := byEmailA["écase-a@example.test"]; item.Reason != NodePendingDeleteReasonOther ||
		item.BindingStage != NodePendingDeleteStageUnbound ||
		item.NextRetryAfterAt == nil || *item.NextRetryAfterAt != 1700000063000+nodeClientDeleteProbeDelay.Milliseconds() {
		t.Fatalf("unknown-state item = %+v", item)
	}

	// Verify disabled+offline node B (271 tickets, max limit 100 -> 100, 100, 71) and non-nil nominal next retry.
	pageB1, err := svc.GetNodePendingDeletes(t.Context(), nodeB.Id, NodePendingDeletesParams{Limit: 100, IncludeSummary: true})
	if err != nil {
		t.Fatalf("nodeB page 1: %v", err)
	}
	if len(pageB1.Items) != 100 || !pageB1.HasMore || pageB1.Summary == nil || pageB1.Summary.TotalPending != 271 {
		t.Fatalf("nodeB page 1 = len:%d hasMore:%t summary:%+v", len(pageB1.Items), pageB1.HasMore, pageB1.Summary)
	}
	wantNextB := int64(1700000070000) + nodeClientDeleteProbeDelay.Milliseconds()
	if pageB1.Summary.NextRetryAfterAt == nil || *pageB1.Summary.NextRetryAfterAt != wantNextB {
		t.Fatalf("nodeB NextRetryAfterAt = %v, want %d", pageB1.Summary.NextRetryAfterAt, wantNextB)
	}

	// Verify empty offline node returns empty page and nil timestamps.
	emptyPage, err := svc.GetNodePendingDeletes(t.Context(), nodeEmpty.Id, NodePendingDeletesParams{IncludeSummary: true})
	if err != nil {
		t.Fatalf("empty node: %v", err)
	}
	if len(emptyPage.Items) != 0 || emptyPage.HasMore || emptyPage.NextCursor != "" ||
		emptyPage.Summary == nil || emptyPage.Summary.TotalPending != 0 ||
		emptyPage.Summary.OldestQueuedAt != nil || emptyPage.Summary.NextRetryAfterAt != nil {
		t.Fatalf("unexpected empty node page: %+v", emptyPage)
	}

	// Verify mutation between pages does not break keyset pagination (temporarily remove write guard).
	_ = db.Callback().Delete().Remove(cbName)
	if err := db.Where("node_id = ? AND email = ?", nodeB.Id, pageB1.NextCursor).Delete(&model.NodePendingClientDelete{}).Error; err != nil {
		t.Fatal(err)
	}
	pageB2, err := svc.GetNodePendingDeletes(t.Context(), nodeB.Id, NodePendingDeletesParams{AfterEmail: pageB1.NextCursor, Limit: 100})
	if err != nil || len(pageB2.Items) != 100 || pageB2.Items[0].Email <= pageB1.NextCursor {
		t.Fatalf("page B2 after cursor row deletion = (len:%d err:%v)", len(pageB2.Items), err)
	}

	// Verify >512-byte ASCII and multibyte UTF-8 boundary cursors round-trip cleanly without duplicates or skips.
	for _, tc := range []struct {
		name      string
		prevEmail string
		longEmail string
		nextEmail string
	}{
		{"ascii_gt_512", "a-048@example.test", longASCIICursor, "a-050@example.test"},
		{"utf8_gt_512", "a-098@example.test", longUTF8Cursor, "a-100@example.test"},
	} {
		if len(tc.longEmail) <= 512 {
			t.Fatalf("%s test email length = %d, want > 512", tc.name, len(tc.longEmail))
		}
		selectSQLs = nil
		p1, err := svc.GetNodePendingDeletes(t.Context(), nodeA.Id, NodePendingDeletesParams{
			AfterEmail: tc.prevEmail,
			Limit:      1,
		})
		if err != nil || len(p1.Items) != 1 || p1.Items[0].Email != tc.longEmail || !p1.HasMore || p1.NextCursor != tc.longEmail {
			t.Fatalf("%s boundary page 1 = (items:%+v hasMore:%t cursorLen:%d err:%v)", tc.name, p1.Items, p1.HasMore, len(p1.NextCursor), err)
		}
		if len(selectSQLs) != 2 {
			t.Fatalf("%s page 1 SELECT count = %d, want 2", tc.name, len(selectSQLs))
		}
		selectSQLs = nil
		p2, err := svc.GetNodePendingDeletes(t.Context(), nodeA.Id, NodePendingDeletesParams{
			AfterEmail: p1.NextCursor,
			Limit:      1,
		})
		if err != nil || len(p2.Items) != 1 || p2.Items[0].Email != tc.nextEmail {
			t.Fatalf("%s boundary page 2 after %d-byte cursor = (items:%+v err:%v)", tc.name, len(p1.NextCursor), p2.Items, err)
		}
		if len(selectSQLs) != 2 {
			t.Fatalf("%s page 2 SELECT count = %d, want 2", tc.name, len(selectSQLs))
		}
	}

	// Verify validation bounds (no arbitrary 512-byte cursor cap; NUL and out-of-range limits rejected).
	if _, err := svc.GetNodePendingDeletes(t.Context(), 0, NodePendingDeletesParams{}); !errors.Is(err, ErrInvalidNodeID) {
		t.Fatalf("nodeID=0 err = %v, want ErrInvalidNodeID", err)
	}
	if _, err := svc.GetNodePendingDeletes(t.Context(), 999999, NodePendingDeletesParams{}); !errors.Is(err, ErrNodeNotFound) {
		t.Fatalf("absent nodeID err = %v, want ErrNodeNotFound", err)
	}
	for _, bad := range []NodePendingDeletesParams{
		{Limit: -1},
		{Limit: nodePendingDeleteMaxLimit + 1},
		{AfterEmail: "bad\x00cursor"},
	} {
		if _, err := svc.GetNodePendingDeletes(t.Context(), nodeA.Id, bad); !errors.Is(err, ErrInvalidPendingDeletesQuery) {
			t.Fatalf("bad params %+v err = %v, want ErrInvalidPendingDeletesQuery", bad, err)
		}
	}

	// Verify SQLite query plan uses the existing (node_id, email) primary key without full scan.
	if db.Name() == database.DialectSQLite {
		var planRows []struct {
			Detail string `gorm:"column:detail"`
		}
		if err := db.Raw("EXPLAIN QUERY PLAN SELECT email, recovery_state, queued_at, last_attempt_at, remote_record FROM node_pending_client_deletes WHERE node_id = ? AND email > ? ORDER BY email ASC LIMIT 51",
			nodeA.Id, "a-000@example.test").Scan(&planRows).Error; err != nil {
			t.Fatal(err)
		}
		joined := ""
		for _, p := range planRows {
			joined += p.Detail + " "
		}
		upper := strings.ToUpper(joined)
		if !strings.Contains(upper, "SEARCH") ||
			(!strings.Contains(upper, "SQLITE_AUTOINDEX_NODE_PENDING_CLIENT_DELETES_1") && !strings.Contains(upper, "PRIMARY KEY")) ||
			!strings.Contains(upper, "NODE_ID=? AND EMAIL>?") ||
			strings.Contains(upper, "TEMP B-TREE") {
			t.Fatalf("expected SQLite composite primary-key index seek without temp sort, got: %s", joined)
		}
	}
	if writes != 0 {
		t.Fatalf("read-only diagnostics performed %d writes", writes)
	}
}

func TestGetNodePendingDeletesDoesNotLogCursorInDebugSQL(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()
	svc := &NodeService{}

	node := model.Node{
		Name: "debug-sql-canary", Scheme: "http", Address: "127.0.0.1", Port: 2053, BasePath: "/",
		ApiToken: "secret-node-token", Enable: true, Status: "online", AllowPrivateAddress: true,
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodePendingClientDelete{
		NodeId:        node.Id,
		Email:         "z-after-canary@example.test",
		Generation:    "gen-canary",
		Identity:      strings.Repeat("a", 64),
		QueuedAt:      1700000000000,
		RecoveryState: "receiver_identity_mismatch",
	}).Error; err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	origLogger := db.Logger
	db.Logger = gormlogger.New(
		log.New(&logBuf, "", 0),
		gormlogger.Config{
			SlowThreshold:             time.Second,
			LogLevel:                  gormlogger.Info,
			IgnoreRecordNotFoundError: true,
			ParameterizedQueries:      true,
			Colorful:                  false,
		},
	)
	t.Cleanup(func() { db.Logger = origLogger })

	const canary = "canary-sql-7848-secret@example.test"
	page, err := svc.GetNodePendingDeletes(t.Context(), node.Id, NodePendingDeletesParams{
		AfterEmail:     canary,
		Limit:          10,
		IncludeSummary: true,
	})
	if err != nil || len(page.Items) != 1 || page.Items[0].Email != "z-after-canary@example.test" {
		t.Fatalf("canary diagnostics read = (page:%+v err:%v)", page, err)
	}

	// Also exercise an error path (canceled context) while Debug SQL logging is active.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.GetNodePendingDeletes(canceledCtx, node.Id, NodePendingDeletesParams{
		AfterEmail: canary,
		Limit:      10,
	}); err == nil {
		t.Fatal("expected canceled context error")
	}

	logged := logBuf.String()
	if !strings.Contains(strings.ToUpper(logged), "NODE_PENDING_CLIENT_DELETES") {
		t.Fatalf("expected Debug SQL logger to record parameterized query, got: %q", logged)
	}
	if strings.Contains(logged, canary) || strings.Contains(logged, "canary-sql-7848-secret") {
		t.Fatalf("Debug SQL log leaked cursor canary %q:\n%s", canary, logged)
	}
}

func TestQuarantinedNodeClientDeleteDowngradeGuard(t *testing.T) {
	setupClientNodeOrderDB(t)
	db := database.GetDB()

	var legacyPostCalls, guardedDelCalls atomic.Int32
	var advertiseBound atomic.Bool
	advertiseBound.Store(false)

	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if advertiseBound.Load() {
			w.Header().Set(wirecodec.CapsHeader, wirecodec.CapBoundClientDelete)
		}
		reply := map[string]any{"success": true}
		switch {
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/clients/del"):
			legacyPostCalls.Add(1)
		case r.Method == http.MethodDelete && r.URL.Path == "/panel/api/clients/del":
			guardedDelCalls.Add(1)
			reply["obj"] = map[string]string{"deleteOutcome": "verified_absent"}
		case r.URL.Path == "/panel/api/clients/get":
			reply["obj"] = map[string]any{"deleteRecordId": 0}
		default:
			reply["obj"] = []any{}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer peer.Close()

	node := reconcileTestNode(t, peer, "downgrade-guard", "all", nil)

	// 1. Modern receiver_identity_mismatch ticket on downgraded peer must NOT fall back to DeleteLegacyClient.
	mismatchRow := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "modern-mismatch@example.test", Generation: "gen-mismatch",
		Identity: strings.Repeat("a", 64), QueuedAt: 1700000000000, RecoveryState: "receiver_identity_mismatch",
	}
	// 2. Unknown non-empty RecoveryState must also fail closed and preserve its exact state.
	unknownRow := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "unknown-state@example.test", Generation: "gen-unknown",
		Identity: strings.Repeat("b", 64), QueuedAt: 1700000000000, RecoveryState: "future_quarantine_reason",
	}
	// 3. Migrated row already quarantined as original_identity_unavailable retains ErrMigratedDeleteNeedsBoundPeer compatibility.
	migratedRow := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "migrated-quarantined@example.test", Generation: "gen-migrated",
		Identity: "", QueuedAt: 0, RecoveryState: "original_identity_unavailable",
	}
	for _, r := range []model.NodePendingClientDelete{mismatchRow, unknownRow, migratedRow} {
		if err := db.Create(&r).Error; err != nil {
			t.Fatal(err)
		}
	}

	// Pass a stale loaded copy with empty RecoveryState to prove authoritative DB projection is consulted.
	staleMismatchCopy := mismatchRow
	staleMismatchCopy.RecoveryState = ""
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), staleMismatchCopy); !errors.Is(err, runtime.ErrQuarantinedDeleteNeedsBoundPeer) {
		t.Fatalf("stale mismatch copy on downgraded peer = %v, want ErrQuarantinedDeleteNeedsBoundPeer", err)
	}
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), unknownRow); !errors.Is(err, runtime.ErrQuarantinedDeleteNeedsBoundPeer) {
		t.Fatalf("unknown state on downgraded peer = %v, want ErrQuarantinedDeleteNeedsBoundPeer", err)
	}
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), migratedRow); !errors.Is(err, runtime.ErrMigratedDeleteNeedsBoundPeer) {
		t.Fatalf("migrated quarantined row on downgraded peer = %v, want ErrMigratedDeleteNeedsBoundPeer", err)
	}
	if legacyPostCalls.Load() != 0 {
		t.Fatalf("quarantined tickets triggered %d legacy POST deletes, want 0", legacyPostCalls.Load())
	}

	// Verify recovery_state and generation stayed untouched on all three rows.
	for _, want := range []model.NodePendingClientDelete{mismatchRow, unknownRow, migratedRow} {
		var cur model.NodePendingClientDelete
		if err := sameNodeClientDelete(db, want).Take(&cur).Error; err != nil || cur.RecoveryState != want.RecoveryState || cur.Identity != want.Identity {
			t.Fatalf("row %s mutated after downgrade refusal: got=%+v err=%v", want.Email, cur, err)
		}
	}

	// 4. Saved zero (verification-only) and positive bindings keep using guarded HTTP DELETE even if peer drops cap.
	zeroRec, posRec := 0, 55
	for _, tc := range []struct {
		email string
		rec   *int
		ver   string
	}{
		{"saved-zero@example.test", &zeroRec, ""},
		{"saved-pos@example.test", &posRec, strings.Repeat("c", 64)},
	} {
		row := model.NodePendingClientDelete{
			NodeId: node.Id, Email: tc.email, Generation: "gen-" + tc.email,
			Identity: strings.Repeat("d", 64), QueuedAt: 1700000000000,
			RemoteRecord: tc.rec, RemoteVersion: tc.ver,
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), row); err != nil {
			t.Fatalf("saved binding %s failed: %v", tc.email, err)
		}
	}
	if legacyPostCalls.Load() != 0 || guardedDelCalls.Load() != 2 {
		t.Fatalf("saved bindings used legacy=%d guarded=%d, want 0 and 2", legacyPostCalls.Load(), guardedDelCalls.Load())
	}

	// 5. Ordinary never-quarantined legacy ticket still uses DeleteLegacyClient for legacy compatibility.
	ordinaryRow := model.NodePendingClientDelete{
		NodeId: node.Id, Email: "ordinary-legacy@example.test", Generation: "gen-ord",
		Identity: strings.Repeat("e", 64), QueuedAt: 1700000000000, RecoveryState: "",
	}
	if err := db.Create(&ordinaryRow).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), ordinaryRow); err != nil {
		t.Fatalf("ordinary legacy ticket failed: %v", err)
	}
	if legacyPostCalls.Load() != 1 {
		t.Fatalf("ordinary legacy ticket legacyPostCalls=%d, want 1", legacyPostCalls.Load())
	}

	// 6. Desired same-node attachment still supersedes a quarantined row even while peer is downgraded.
	ib := nodeInbound(t, node.Id, 53701, nil)
	attachedRec := model.ClientRecord{Email: unknownRow.Email, UUID: "11111111-2222-3333-4444-555555555555", SubID: "sub-reattach", CreatedAt: 1700000000000}
	if err := db.Create(&attachedRec).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: attachedRec.Id, InboundId: ib.Id}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), unknownRow); err != nil {
		t.Fatalf("desired same-node attachment supersession failed: %v", err)
	}
	var gone model.NodePendingClientDelete
	if err := sameNodeClientDelete(db, unknownRow).Take(&gone).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("superseded row still present: %+v err=%v", gone, err)
	}

	// 7. Once receiver upgrades back to CapBoundClientDelete, normal verified retry settles mismatchRow.
	advertiseBound.Store(true)
	if _, _, err := applyNodeClientDelete(t.Context(), runtime.NewRemote(node, nil), mismatchRow); err != nil {
		t.Fatalf("upgraded verified retry failed: %v", err)
	}
	if err := sameNodeClientDelete(db, mismatchRow).Take(&gone).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("verified mismatch row still present after upgrade: %+v err=%v", gone, err)
	}
	if legacyPostCalls.Load() != 1 || guardedDelCalls.Load() != 3 {
		t.Fatalf("final call counts legacy=%d guarded=%d, want 1 and 3", legacyPostCalls.Load(), guardedDelCalls.Load())
	}

	// 8. Sanitized ClientDeleteFailure string for ErrQuarantinedDeleteNeedsBoundPeer contains no secrets/paths.
	if msg := runtime.ClientDeleteFailure(runtime.ErrQuarantinedDeleteNeedsBoundPeer); msg != runtime.ErrQuarantinedDeleteNeedsBoundPeer.Error() {
		t.Fatalf("ClientDeleteFailure = %q", msg)
	}
}
