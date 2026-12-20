package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/config"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

type nodeIPLockReportKey struct{}

type nodeIPLockEvent struct {
	PID int
	SQL string
	Err error
}

func nodeIPTestBackend(tx *gorm.DB) nodeIPLockEvent {
	event := nodeIPLockEvent{SQL: tx.Statement.SQL.String()}
	event.Err = tx.Session(&gorm.Session{NewDB: true}).Raw("SELECT pg_backend_pid()").Scan(&event.PID).Error
	return event
}

func waitNodeIPTestValue[T any](t *testing.T, ctx context.Context, ready <-chan T, stage string) T {
	t.Helper()
	select {
	case value := <-ready:
		return value
	case <-ctx.Done():
		t.Fatalf("%s: %v", stage, ctx.Err())
		var zero T
		return zero
	}
}

func nodeIPBlocker(db *gorm.DB, waiter, blocker int) (bool, error) {
	var blocked bool
	err := db.Raw("SELECT ? = ANY(pg_blocking_pids(?))", blocker, waiter).Scan(&blocked).Error
	return blocked, err
}

func waitNodeIPBlocked(t *testing.T, ctx context.Context, db *gorm.DB, waiter, blocker int) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		blocked, err := nodeIPBlocker(db.WithContext(ctx), waiter, blocker)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("backend %d never waited on %d: %v", waiter, blocker, ctx.Err())
		case <-ticker.C:
		}
	}
}

func seedNodeIPLockFixture(t *testing.T, name string, port int, emails ...string) (model.Node, []model.Client) {
	t.Helper()
	db := database.GetDB()
	node := model.Node{
		Name: name, Guid: name, Scheme: "http", Address: "127.0.0.1", Port: port,
		BasePath: "/", AllowPrivateAddress: true, ApiToken: "test", Enable: true, Status: "online",
	}
	if err := db.Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	clients := make([]model.Client, 0, len(emails))
	for i, email := range emails {
		clients = append(clients, model.Client{
			Email: email, SubID: email, Enable: true,
			ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", port*10+i),
		})
	}
	inbound := model.Inbound{
		NodeID: &node.Id, UserId: 1, Port: port, Tag: name,
		Protocol: model.VLESS, Enable: true, Settings: clientsSettings(t, clients),
	}
	if err := db.Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&ClientService{}).SyncInbound(db, inbound.Id, clients); err != nil {
		t.Fatal(err)
	}
	return node, clients
}

func TestPostgresNodeIPReporterClientLockOrder(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}
	for _, operation := range []string{"delete", "rename", "bulk_delete", "bulk_after_detach", "bulk_report_first"} {
		t.Run(operation, func(t *testing.T) { testNodeIPReporterClientLockOrder(t, operation) })
	}
}

func testNodeIPReporterClientLockOrder(t *testing.T, operation string) {
	t.Helper()
	setupClientIpTestDB(t)
	resetTrafficWriterForTest(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	db := database.GetDB()
	const target, secondTarget, survivor = "a-target@example.test", "b-target@example.test", "z-survivor@example.test"
	const healthyEmail = "healthy@example.test"
	nodeEmails := []string{target, survivor}
	removed := []string{target}
	if strings.HasPrefix(operation, "bulk_") {
		nodeEmails = append(nodeEmails, secondTarget)
		removed = append(removed, secondTarget)
	}
	node, clients := seedNodeIPLockFixture(t, "contended-edge", 23081, nodeEmails...)
	healthy, _ := seedNodeIPLockFixture(t, "healthy-edge", 23082, healthyEmail)
	inbounds, clientService := &InboundService{}, &ClientService{}
	record, err := clientService.GetRecordByEmail(nil, target)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	before := model.ClientIpEntry{IP: "192.0.2.10", Timestamp: now - 20}
	refreshed := model.ClientIpEntry{IP: before.IP, Timestamp: now - 2}
	fresh := model.ClientIpEntry{IP: "192.0.2.20", Timestamp: now - 1}
	seedEmails := append([]string{healthyEmail}, nodeEmails...)
	slices.Reverse(seedEmails)
	for _, email := range seedEmails {
		if err := db.Create(&model.InboundClientIps{ClientEmail: email, Ips: marshalIps(t, before)}).Error; err != nil {
			t.Fatal(err)
		}
	}
	payload := marshalIps(t, refreshed, fresh)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	reportCtx := context.WithValue(ctx, nodeIPLockReportKey{}, true)
	mutationLocked := make(chan nodeIPLockEvent, 1)
	mutationWriting := make(chan nodeIPLockEvent, 1)
	reportWriting := make(chan nodeIPLockEvent, 1)
	reportLocked := make(chan struct{})
	resumeReport := make(chan struct{})
	releaseReport := sync.OnceFunc(func() { close(resumeReport) })
	resumeMutation := make(chan struct{})
	releaseMutation := sync.OnceFunc(func() { close(resumeMutation) })
	var mutationStarted, reportStarted bool
	mutationDone, reportDone := make(chan struct{}), make(chan struct{})
	var mutationErr, reportErr error
	defer func() {
		releaseMutation()
		releaseReport()
		if mutationStarted {
			<-mutationDone
		}
		if reportStarted {
			<-reportDone
		}
	}()
	blockMutation := func(tx *gorm.DB) {
		if tx.Statement.Table != "inbound_client_ips" || tx.RowsAffected == 0 || tx.Error != nil ||
			tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil {
			return
		}
		select {
		case mutationLocked <- nodeIPTestBackend(tx):
			<-resumeMutation
		default:
		}
	}
	const cb = "test:node_ip_lock_order"
	var hookedMutation bool
	mutationHook := func(tx *gorm.DB) {
		if tx.Statement.Table == "inbound_client_ips" && !hookedMutation {
			hookedMutation = true
			blockMutation(tx)
		}
	}
	if operation == "rename" {
		if err := db.Callback().Update().After("gorm:update").Register(cb+"-mutation", mutationHook); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Update().Remove(cb + "-mutation") })
	} else {
		if err := db.Callback().Delete().After("gorm:delete").Register(cb+"-mutation", mutationHook); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Delete().Remove(cb + "-mutation") })
	}
	parkCandidate := sync.OnceFunc(func() {
		if operation == "bulk_delete" {
			<-resumeReport
		}
	})
	if err := db.Callback().Query().Before("gorm:query").Register(cb+"-lock", func(tx *gorm.DB) {
		if _, locking := tx.Statement.Clauses["FOR"]; tx.Statement.Table != "inbound_client_ips" || !locking {
			return
		}
		if tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil {
			select {
			case reportWriting <- nodeIPTestBackend(tx):
			default:
			}
			parkCandidate()
		} else if operation == "bulk_report_first" {
			select {
			case mutationWriting <- nodeIPTestBackend(tx):
			default:
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cb + "-lock") })
	holdReport := sync.OnceFunc(func() { close(reportLocked); <-resumeReport })
	if err := db.Callback().Update().After("gorm:update").Register(cb+"-report", func(tx *gorm.DB) {
		if operation == "bulk_report_first" && tx.Statement.Table == "inbound_client_ips" && tx.RowsAffected == 1 &&
			tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil {
			holdReport()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cb + "-report") })

	startMutation := func() {
		mutationStarted = true
		go func() {
			defer close(mutationDone)
			switch operation {
			case "delete":
				_, mutationErr = clientService.Delete(inbounds, record.Id, false)
			case "rename":
				updated := clients[0]
				updated.Email = "renamed@example.test"
				_, mutationErr = clientService.Update(inbounds, record.Id, updated, 0)
			default:
				result, _, err := clientService.BulkDelete(inbounds, []string{secondTarget, target}, false)
				mutationErr = err
				if err == nil && (result.Deleted != len(removed) || len(result.Skipped) != 0) {
					mutationErr = fmt.Errorf("bulk delete did not commit: %+v", result)
				}
			}
		}()
	}
	payloadRows := make([]model.InboundClientIps, 0, len(nodeEmails))
	for _, email := range nodeEmails {
		payloadRows = append(payloadRows, model.InboundClientIps{ClientEmail: email, Ips: payload})
	}
	startReport := func() {
		reportStarted = true
		go func() {
			defer close(reportDone)
			reportErr = inbounds.MergePolledNodeClientIps(reportCtx, &node, payloadRows)
		}()
	}
	var mutation, report nodeIPLockEvent
	switch operation {
	case "bulk_report_first":
		startReport()
		report = waitNodeIPTestValue(t, ctx, reportWriting, "report begins locking flat IP rows")
		waitNodeIPTestValue(t, ctx, reportLocked, "report holds obsolete flat IP row")
		startMutation()
		mutation = waitNodeIPTestValue(t, ctx, mutationWriting, "bulk delete attempts to lock flat IP rows")
		if report.Err != nil || mutation.Err != nil {
			t.Fatalf("lock probes: report=%v mutation=%v", report.Err, mutation.Err)
		}
		waitNodeIPBlocked(t, ctx, db, mutation.PID, report.PID)
	default:
		if operation == "bulk_delete" {
			startReport()
			report = waitNodeIPTestValue(t, ctx, reportWriting, "report preselected live memberships")
		}
		startMutation()
		mutation = waitNodeIPTestValue(t, ctx, mutationLocked, "mutation holds flat IP row")
		if operation != "bulk_delete" {
			startReport()
			report = waitNodeIPTestValue(t, ctx, reportWriting, "report attempts flat IP write")
		}
		if report.Err != nil || mutation.Err != nil {
			t.Fatalf("lock probes: report=%v mutation=%v", report.Err, mutation.Err)
		}
		releaseReport()
		if operation == "bulk_after_detach" {
			waitNodeIPTestValue(t, ctx, reportDone, "post-detach report must complete while obsolete rows stay locked")
		} else {
			waitNodeIPBlocked(t, ctx, db, report.PID, mutation.PID)
		}
	}

	healthyCtx, stopHealthy := context.WithTimeout(ctx, 2*time.Second)
	err = inbounds.MergePolledNodeClientIps(healthyCtx, &healthy, []model.InboundClientIps{{ClientEmail: healthyEmail, Ips: payload}})
	stopHealthy()
	if err != nil {
		t.Fatalf("independent reporter stalled: %v", err)
	}
	releaseMutation()
	releaseReport()
	logNodeIPWaitCycle(t, ctx, db, mutation, report, mutationDone, reportDone)

	for name, err := range map[string]error{"mutation": mutationErr, "report": reportErr} {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
			t.Errorf("%s SQLSTATE %s: %s\n%s", name, pgErr.Code, pgErr.Detail, pgErr.Where)
		} else if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if t.Failed() {
		return
	}
	var records int64
	if err := db.Model(&model.ClientRecord{}).Where("email IN ?", removed).Count(&records).Error; err != nil {
		t.Fatal(err)
	}
	for _, email := range removed {
		if _, exists := readClientIps(t, email); exists || records != 0 {
			t.Fatalf("obsolete email %s survived: IP row=%t, client records=%d", email, exists, records)
		}
	}
	if operation != "rename" {
		var pending int64
		if err := db.Model(&model.NodePendingClientDelete{}).Where("node_id = ? AND email IN ?", node.Id, removed).
			Count(&pending).Error; err != nil || pending != int64(len(removed)) {
			t.Fatalf("permanent-delete outbox count = %d, want %d: %v", pending, len(removed), err)
		}
	}
	if operation == "rename" {
		got, exists := readClientIps(t, "renamed@example.test")
		if !exists || !maps.Equal(got, map[string]int64{before.IP: before.Timestamp}) {
			t.Fatalf("rename should move only the committed history: %v", got)
		}
	}
	_, _, dirty, generation, err := (&NodeService{}).NodeSyncState(node.Id)
	if err != nil || !dirty || generation <= node.ConfigDirtyAt {
		t.Fatalf("dirty generation after %s: dirty=%t generation=%d err=%v", operation, dirty, generation, err)
	}
	want := map[string]int64{refreshed.IP: refreshed.Timestamp, fresh.IP: fresh.Timestamp}
	for _, email := range []string{survivor, healthyEmail} {
		if got, _ := readClientIps(t, email); !maps.Equal(got, want) {
			t.Errorf("%s: IP union = %v, want %v", email, got, want)
		}
	}
}

func logNodeIPWaitCycle(t *testing.T, ctx context.Context, db *gorm.DB, mutation, report nodeIPLockEvent, mutationDone, reportDone <-chan struct{}) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-mutationDone:
			waitNodeIPTestValue(t, ctx, reportDone, "report completion")
			return
		case <-reportDone:
			waitNodeIPTestValue(t, ctx, mutationDone, "mutation completion")
			return
		case <-ticker.C:
			cycle, err := nodeIPBlocker(db.WithContext(ctx), mutation.PID, report.PID)
			if err != nil {
				t.Fatal(err)
			}
			if !cycle {
				continue
			}
			var queries []struct {
				PID       int `gorm:"column:pid"`
				Query     string
				WaitEvent string
			}
			if err := db.WithContext(ctx).Raw(
				"SELECT pid, query, wait_event FROM pg_stat_activity WHERE pid IN (?, ?) ORDER BY pid",
				mutation.PID, report.PID,
			).Scan(&queries).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("mutual PostgreSQL blockers: %+v; first mutation: %s", queries, mutation.SQL)
			var ungranted []struct {
				PID  int `gorm:"column:pid"`
				Mode string
				Type string
			}
			if err := db.WithContext(ctx).Raw(
				"SELECT pid, mode, locktype AS type FROM pg_locks WHERE pid IN (?, ?) AND NOT granted ORDER BY pid",
				mutation.PID, report.PID,
			).Scan(&ungranted).Error; err != nil {
				t.Fatal(err)
			}
			t.Logf("ungranted PostgreSQL locks: %+v", ungranted)
			waitNodeIPTestValue(t, ctx, mutationDone, "deadlock victim releases mutation")
			waitNodeIPTestValue(t, ctx, reportDone, "deadlock victim releases report")
			return
		case <-ctx.Done():
			t.Fatalf("waiting for database transactions: %v", ctx.Err())
		}
	}
}

func TestPostgresFlatIPReporterLifecycleCommit(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}
	for _, change := range []string{"disable", "delete", "endpoint", "guid"} {
		t.Run(change, func(t *testing.T) { testFlatIPReporterLifecycleCommit(t, change) })
	}
}

func TestPostgresFlatIPReportFencesRecreatedMembership(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL row locks")
	}
	setupClientIpTestDB(t)
	startSerializedWriter(t)
	db := database.GetDB()
	const target, survivor = "ip-reused@example.test", "ip-survivor@example.test"
	node, _ := seedNodeIPLockFixture(t, "ip-reuse-edge", 23085, target, survivor)
	useTestRuntimeManager(t).SetRuntimeOverride(node.Id, &fakeNodeRuntime{})
	svc, inbounds := &ClientService{}, &InboundService{}
	old, err := svc.GetRecordByEmail(nil, target)
	if err != nil {
		t.Fatal(err)
	}
	var inbound model.Inbound
	if err := db.Where("node_id = ?", node.Id).Take(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	entry := model.ClientIpEntry{IP: "192.0.2.60", Timestamp: time.Now().Unix()}
	payload := marshalIps(t, entry)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	preselected, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	park := sync.OnceFunc(func() { close(preselected); <-resume })
	const hook = "test:preselected_flat_ip_incarnation"
	callback := db.Callback().Query()
	if err := callback.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil && strings.Contains(tx.Statement.SQL.String(), "ci.incarnation") {
			park()
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = callback.Remove(hook) })
	rows := []model.InboundClientIps{{ClientEmail: target, Ips: payload}, {ClientEmail: survivor, Ips: payload}}
	done := make(chan struct{})
	var reportErr error
	go func() {
		defer close(done)
		reportErr = inbounds.MergePolledNodeClientIps(context.WithValue(ctx, nodeIPLockReportKey{}, true), &node, rows)
	}()
	defer func() { unblock(); <-done }()
	waitNodeIPTestValue(t, ctx, preselected, "report bound old identities without a flat IP row")
	if result, _, err := svc.BulkDelete(inbounds, []string{target}, false); err != nil || result.Deleted != 1 {
		t.Fatalf("bulk delete = %+v, %v", result, err)
	}
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := tx.Create(old).Error; err != nil {
			return err
		}
		return tx.Create(&model.ClientInbound{ClientId: old.Id, InboundId: inbound.Id}).Error
	}); err != nil {
		t.Fatal(err)
	}
	unblock()
	waitNodeIPTestValue(t, ctx, done, "stale report completes")
	if reportErr != nil {
		t.Fatal(reportErr)
	}
	if got, exists := readClientIps(t, target); exists {
		t.Fatalf("stale report created a flat IP row for the replacement: %v", got)
	}
	if got, _ := readClientIps(t, survivor); !maps.Equal(got, map[string]int64{entry.IP: entry.Timestamp}) {
		t.Fatalf("valid missing row was lost: %v", got)
	}
	if err := inbounds.MergePolledNodeClientIps(ctx, &node, rows); err != nil {
		t.Fatal(err)
	}
	if got, _ := readClientIps(t, target); !maps.Equal(got, map[string]int64{entry.IP: entry.Timestamp}) {
		t.Fatalf("fresh report did not create replacement's IP row: %v", got)
	}
}

func testFlatIPReporterLifecycleCommit(t *testing.T, change string) {
	t.Helper()
	setupClientIpTestDB(t)
	db := database.GetDB()
	const first, second = "a@example.test", "z@example.test"
	node, _ := seedNodeIPLockFixture(t, "replaced-edge", 23083, first, second)
	now := time.Now().Unix()
	old := model.ClientIpEntry{IP: "192.0.2.1", Timestamp: now - 10}
	fresh := model.ClientIpEntry{IP: "192.0.2.2", Timestamp: now - 1}
	var rows []model.InboundClientIps
	for _, email := range []string{first, second} {
		rows = append(rows, model.InboundClientIps{ClientEmail: email, Ips: marshalIps(t, old)})
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.NodeClientIp{NodeGuid: node.Guid, Email: first, Ips: rows[0].Ips}).Error; err != nil {
		t.Fatal(err)
	}
	payload := marshalIps(t, fresh)
	for i := range rows {
		rows[i].Ips = payload
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	reportCtx := context.WithValue(ctx, nodeIPLockReportKey{}, true)
	staged, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	writes := 0
	const cb = "test:flat_ip_lifecycle_commit"
	if err := db.Callback().Update().After("gorm:update").Register(cb, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbound_client_ips" && tx.Statement.Context.Value(nodeIPLockReportKey{}) != nil && tx.RowsAffected == 1 {
			writes++
			if writes == len(rows) {
				close(staged)
				<-resume
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Update().Remove(cb) })
	inbounds, nodes := &InboundService{}, &NodeService{}
	reportDone := make(chan error, 1)
	var reportExited bool
	defer func() {
		unblock()
		if !reportExited {
			<-reportDone
		}
	}()
	go func() { reportDone <- inbounds.MergePolledNodeClientIps(reportCtx, &node, rows) }()
	waitNodeIPTestValue(t, ctx, staged, "flat report staged both rows")

	mutationDone := make(chan error, 1)
	go func() {
		switch change {
		case "disable":
			mutationDone <- nodes.SetEnable(node.Id, false)
		case "delete":
			var row model.Inbound
			if err := db.WithContext(ctx).Where("node_id = ?", node.Id).Take(&row).Error; err != nil {
				mutationDone <- err
				return
			}
			if _, err := inbounds.DelInbound(row.Id); err != nil {
				mutationDone <- err
				return
			}
			mutationDone <- nodes.Delete(node.Id)
		case "endpoint":
			replacement := node
			replacement.ApiToken = ""
			replacement.Port++
			mutationDone <- nodes.Update(node.Id, &replacement)
		case "guid":
			mutationDone <- nodes.UpdateHeartbeat(node.Id, HeartbeatPatch{Guid: "new-guid", Status: "online", LastHeartbeat: now})
		}
	}()
	var mutationExited bool
	defer func() {
		unblock()
		if !mutationExited {
			<-mutationDone
		}
	}()
	mutationCtx, stopMutation := context.WithTimeout(ctx, 3*time.Second)
	defer stopMutation()
	err := waitNodeIPTestValue(t, mutationCtx, mutationDone, "lifecycle update completes while flat rows are staged")
	mutationExited = true
	if err != nil {
		t.Fatal(err)
	}
	unblock()
	err = waitNodeIPTestValue(t, ctx, reportDone, "obsolete report rolls back")
	reportExited = true
	if !errors.Is(err, ErrIneligibleNodeIPReport) {
		t.Fatalf("report error = %v, want ineligible reporter", err)
	}
	for _, email := range []string{first, second} {
		got, _ := readClientIps(t, email)
		if !maps.Equal(got, map[string]int64{old.IP: old.Timestamp}) {
			t.Errorf("%s committed some of the obsolete report: %v", email, got)
		}
	}
	if change == "delete" {
		var count int64
		if err := db.Model(&model.NodeClientIp{}).Where("node_guid = ?", node.Guid).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("deleted reporter left %d attribution rows: %v", count, err)
		}
	}
}

func TestPostgresPolledAttributionSurvivesConcurrentPrune(t *testing.T) {
	if config.GetDBKind() != database.DialectPostgres {
		t.Skip("requires PostgreSQL")
	}
	setupClientIpTestDB(t)
	db := database.GetDB()
	const email = "a@example.test"
	node, _ := seedNodeIPLockFixture(t, "prune-edge", 23084, email)
	now := time.Now().Unix()
	stale := model.ClientIpEntry{IP: "192.0.2.1", Timestamp: now - clientIpStaleAfterSeconds - 60}
	renewed := model.ClientIpEntry{IP: stale.IP, Timestamp: now - 1}
	fresh := model.ClientIpEntry{IP: "192.0.2.2", Timestamp: now}
	if err := db.Create(&model.NodeClientIp{NodeGuid: node.Guid, Email: email, Ips: marshalIps(t, stale)}).Error; err != nil {
		t.Fatal(err)
	}
	read, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	var readStale atomic.Bool
	const cb = "test:park_attribution_prune"
	if err := db.Callback().Query().After("gorm:query").Register(cb, func(tx *gorm.DB) {
		if tx.Statement.Table == "node_client_ips" && readStale.CompareAndSwap(false, true) {
			close(read)
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Query().Remove(cb) })
	inbounds := &InboundService{}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	pruneDone := make(chan error, 1)
	go func() { pruneDone <- inbounds.PruneStaleClientIps() }()
	var pruneExited bool
	defer func() {
		unblock()
		if !pruneExited {
			<-pruneDone
		}
	}()
	waitNodeIPTestValue(t, ctx, read, "pruner has stale attribution snapshot")
	want := []model.ClientIpEntry{renewed, fresh}
	if err := inbounds.MergePolledClientIpsByGuid(ctx, &node, map[string]map[string][]model.ClientIpEntry{
		node.Guid: {email: slices.Clone(want)},
	}); err != nil {
		t.Fatal(err)
	}
	unblock()
	err := waitNodeIPTestValue(t, ctx, pruneDone, "stale pruner completes")
	pruneExited = true
	if err != nil {
		t.Fatal(err)
	}
	trees, err := inbounds.GetClientIpsByGuid()
	if err != nil {
		t.Fatal(err)
	}
	if got := trees[node.Guid][email]; !slices.Equal(got, want) {
		t.Fatalf("pruner lost refreshed attribution: %v, want %v", got, want)
	}
}
