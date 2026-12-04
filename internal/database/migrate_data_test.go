package database

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/testpg"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMigrateData_CompositeKeyTableLargerThanBatch(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	// Seed a pre-outbox SQLite source with >500 client_inbounds rows.
	srcPath := t.TempDir() + "/x-ui.db"
	src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, m := range migrationModels() {
		if _, pending := m.(*model.NodePendingClientDelete); pending {
			continue
		}
		if err := src.AutoMigrate(m); err != nil {
			t.Fatalf("automigrate %T: %v", m, err)
		}
	}
	const n = 600 // > batchSize (500) so the between-batches path is exercised
	links := make([]model.ClientInbound, 0, n)
	for i := 1; i <= n; i++ {
		links = append(links, model.ClientInbound{ClientId: i, InboundId: 1})
	}
	if err := src.CreateInBatches(links, 200).Error; err != nil {
		t.Fatalf("seed client_inbounds: %v", err)
	}
	if sqlDB, err := src.DB(); err == nil {
		sqlDB.Close() // flush before MigrateData reopens the file
	}

	// Make the test re-runnable: drop any tables from a previous run.
	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(srcPath, dsn); err != nil {
		t.Fatalf("MigrateData: %v", err) // fails here before the fix
	}

	var got int64
	if err := dst.Model(&model.ClientInbound{}).Count(&got).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if got != n {
		t.Fatalf("client_inbounds rows = %d, want %d", got, n)
	}
	if err := dst.Model(&model.NodePendingClientDelete{}).Count(&got).Error; err != nil || got != 0 {
		t.Fatalf("migrated pending delete rows = %d, want 0 (%v)", got, err)
	}
}

func TestMigrateData_PreservesFalseDefaultedColumns(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	srcPath := t.TempDir() + "/x-ui.db"
	src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	for _, m := range migrationModels() {
		if err := src.AutoMigrate(m); err != nil {
			t.Fatalf("automigrate %T: %v", m, err)
		}
	}

	if err := src.Create([]*model.ClientRecord{
		{Email: "on@example.com"},
		{Email: "off@example.com"},
	}).Error; err != nil {
		t.Fatalf("seed clients: %v", err)
	}
	if err := src.Model(&model.ClientRecord{}).Where("email = ?", "off@example.com").
		Update("enable", false).Error; err != nil {
		t.Fatalf("disable client: %v", err)
	}
	if err := src.Create(&model.Node{Name: "n-off", Address: "1.2.3.4", Port: 1, ApiToken: "tok"}).Error; err != nil {
		t.Fatalf("seed node: %v", err)
	}
	if err := src.Model(&model.Node{}).Where("name = ?", "n-off").
		Update("enable", false).Error; err != nil {
		t.Fatalf("disable node: %v", err)
	}
	if sqlDB, err := src.DB(); err == nil {
		sqlDB.Close()
	}

	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(srcPath, dsn); err != nil {
		t.Fatalf("MigrateData: %v", err)
	}

	var off model.ClientRecord
	if err := dst.Where("email = ?", "off@example.com").First(&off).Error; err != nil {
		t.Fatalf("load disabled client: %v", err)
	}
	if off.Enable {
		t.Fatalf("disabled client re-enabled after migration (enable=%v)", off.Enable)
	}

	var on model.ClientRecord
	if err := dst.Where("email = ?", "on@example.com").First(&on).Error; err != nil {
		t.Fatalf("load enabled client: %v", err)
	}
	if !on.Enable {
		t.Fatalf("enabled client wrongly disabled after migration")
	}

	var node model.Node
	if err := dst.Where("name = ?", "n-off").First(&node).Error; err != nil {
		t.Fatalf("load node: %v", err)
	}
	if node.Enable {
		t.Fatalf("disabled node re-enabled after migration")
	}
}

func TestMigrateData_FailedCopyLeavesDestinationUntouched(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN to a reachable Postgres to run this test")
	}

	seedSource := func(username string) string {
		t.Helper()
		srcPath := t.TempDir() + "/x-ui.db"
		src, err := gorm.Open(sqlite.Open(srcPath), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		for _, m := range migrationModels() {
			if err := src.AutoMigrate(m); err != nil {
				t.Fatalf("automigrate %T: %v", m, err)
			}
		}
		if err := src.Create(&model.User{Username: username, Password: "pw"}).Error; err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if sqlDB, err := src.DB(); err == nil {
			sqlDB.Close()
		}
		return srcPath
	}

	dst, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := dst.Migrator().DropTable(migrationModels()...); err != nil {
		t.Fatalf("drop tables: %v", err)
	}

	if err := MigrateData(seedSource("keep-me"), dsn); err != nil {
		t.Fatalf("seed destination via MigrateData: %v", err)
	}

	brokenSrc := seedSource("evil")
	breaker, err := gorm.Open(sqlite.Open(brokenSrc), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("reopen broken source: %v", err)
	}
	if err := breaker.Exec("DROP TABLE outbound_subscriptions").Error; err != nil {
		t.Fatalf("drop table from broken source: %v", err)
	}
	if sqlDB, err := breaker.DB(); err == nil {
		sqlDB.Close()
	}

	if err := MigrateData(brokenSrc, dsn); err == nil {
		t.Fatal("MigrateData succeeded on a source missing outbound_subscriptions, want error")
	}

	var keepMe, evil int64
	if err := dst.Model(&model.User{}).Where("username = ?", "keep-me").Count(&keepMe).Error; err != nil {
		t.Fatalf("count keep-me: %v", err)
	}
	if err := dst.Model(&model.User{}).Where("username = ?", "evil").Count(&evil).Error; err != nil {
		t.Fatalf("count evil: %v", err)
	}
	if keepMe != 1 {
		t.Fatalf("previous destination data lost after failed migration: keep-me count = %d, want 1", keepMe)
	}
	if evil != 0 {
		t.Fatalf("failed migration leaked partial rows: evil count = %d, want 0", evil)
	}
}

func openCopyTestDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return db
}

func TestCopyPendingClientDeletesAcceptsLegacySourceAndPreservesNewRows(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
	pending := &model.NodePendingClientDelete{NodeId: 1, Email: "pending@example.test", ClientId: 3, Generation: "queue-generation", LastAttemptAt: 17}
	if err := dst.AutoMigrate(pending); err != nil {
		t.Fatal(err)
	}
	if n, err := copyTable(src, dst, pending); err != nil || n != 0 {
		t.Fatalf("copy from source without delete queue: %d rows, %v", n, err)
	}
	if err := src.AutoMigrate(pending); err != nil {
		t.Fatal(err)
	}
	if err := src.Create(pending).Error; err != nil {
		t.Fatal(err)
	}
	if n, err := copyTable(src, dst, pending); err != nil || n != 1 {
		t.Fatalf("copy persisted delete queue: %d rows, %v", n, err)
	}
	var got model.NodePendingClientDelete
	if err := dst.Take(&got).Error; err != nil || got != *pending {
		t.Fatalf("copied delete intent = %+v, want %+v (%v)", got, pending, err)
	}
}

func TestCopyInboundMoveTablesAcceptLegacySourceAndPreserveReservations(t *testing.T) {
	src := openCopyTestDB(t, t.TempDir()+"/source.db")
	dst := openCopyTestDB(t, t.TempDir()+"/destination.db")
	inboundID, resource := 7, "tag:target"
	job := &model.InboundMoveJob{
		Epoch: 42, OperationID: "d2670194-3828-45f1-ae2d-36f73d299c03", InboundID: inboundID,
		ActiveInboundID: &inboundID, DestinationNodeID: 4, Phase: "recovery_required",
		SnapshotDigest: strings.Repeat("a", 64),
	}
	receipt := &model.InboundMoveParticipant{
		Epoch: job.Epoch, OperationID: job.OperationID, InboundID: job.InboundID,
		Role: "destination", CoordinatorGUID: "coordinator", Resource: resource,
		ActiveResource: &resource, SnapshotDigest: job.SnapshotDigest,
	}
	for _, row := range []any{job, receipt} {
		if err := dst.AutoMigrate(row); err != nil {
			t.Fatal(err)
		}
		if n, err := copyTable(src, dst, row); err != nil || n != 0 {
			t.Fatalf("copy %T from legacy source = %d, %v", row, n, err)
		}
		if err := src.AutoMigrate(row); err != nil {
			t.Fatal(err)
		}
		if err := src.Create(row).Error; err != nil {
			t.Fatal(err)
		}
		if n, err := copyTable(src, dst, row); err != nil || n != 1 {
			t.Fatalf("copy persisted %T = %d, %v", row, n, err)
		}
	}
	var gotJob model.InboundMoveJob
	if err := dst.Take(&gotJob).Error; err != nil || !reflect.DeepEqual(gotJob, *job) {
		t.Fatalf("copied job = %+v, want %+v (%v)", gotJob, *job, err)
	}
	var gotReceipt model.InboundMoveParticipant
	if err := dst.Take(&gotReceipt).Error; err != nil || !reflect.DeepEqual(gotReceipt, *receipt) {
		t.Fatalf("copied receipt = %+v, want %+v (%v)", gotReceipt, *receipt, err)
	}
}

func TestMigrateData_InboundMoveReservationsRoundTrip(t *testing.T) {
	dsn := os.Getenv("XUI_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set XUI_TEST_PG_DSN for PostgreSQL migration tests")
	}
	t.Setenv("XUI_DB_TYPE", DialectPostgres)
	t.Setenv("XUI_DB_DSN", dsn)
	cleanup, err := testpg.IsolatePackage("inbound_move_round_trip")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	dsn = os.Getenv("XUI_DB_DSN")
	require := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	srcPath := t.TempDir() + "/source.db"
	src := openCopyTestDB(t, srcPath)
	for _, mdl := range migrationModels() {
		require(src.AutoMigrate(mdl))
	}
	inboundID, resource := 7, "tag:target"
	require(src.Create(&[]model.Inbound{
		{Id: inboundID, Tag: "reserved"}, {Id: 8, Tag: "postgres-next"}, {Id: 9, Tag: "sqlite-next"},
	}).Error)
	require(src.Create(&model.Node{Id: 4, Name: "destination", Address: "192.0.2.1", Enable: true}).Error)
	digest := strings.Repeat("a", 64)
	jobs := []model.InboundMoveJob{
		{
			Epoch: 5000, OperationID: "d2670194-3828-45f1-ae2d-36f73d299c03", InboundID: inboundID,
			DestinationNodeID: 4, SnapshotDigest: digest, Phase: "cancelled",
		},
		{
			Epoch: 9000, OperationID: "9552a237-c1fd-46f2-a325-894db62ceb25", InboundID: inboundID,
			ActiveInboundID: &inboundID, DestinationNodeID: 4, SnapshotDigest: digest, Phase: "recovery_required",
		},
	}
	receipts := make([]model.InboundMoveParticipant, 0, len(jobs))
	for _, job := range jobs {
		receipts = append(receipts, model.InboundMoveParticipant{
			OperationID: job.OperationID, Role: "destination", CoordinatorGUID: "coordinator",
			InboundID: job.InboundID, Epoch: job.Epoch, Resource: resource, SnapshotDigest: job.SnapshotDigest,
		})
	}
	receipts[1].ActiveResource = &resource
	sourceResource := "tag:source"
	receipts = append(receipts, model.InboundMoveParticipant{
		OperationID: jobs[1].OperationID, Role: "source", CoordinatorGUID: "coordinator",
		InboundID: inboundID, Epoch: jobs[1].Epoch, Resource: sourceResource, ActiveResource: &sourceResource,
		SnapshotDigest: digest, SourceBatchID: "867b7af6-456a-4b32-8108-c20be77903e3",
	})
	checkpoint := model.InboundMoveCheckpoint{
		OperationID: jobs[1].OperationID, Step: "quiesce_source", Epoch: jobs[1].Epoch,
		EvidenceDigest: strings.Repeat("b", 64),
	}
	authority := model.InboundMoveAuthority{
		CoordinatorIncarnation: strings.Repeat("c", 64),
		ParticipantIncarnation: strings.Repeat("d", 64),
		CredentialDigest:       strings.Repeat("e", 64),
	}
	peer := model.InboundMovePeer{
		CoordinatorGUID: "coordinator", CoordinatorIncarnation: authority.CoordinatorIncarnation,
		ParticipantIncarnation: authority.ParticipantIncarnation, CredentialDigest: authority.CredentialDigest,
		RecoveryRequired: true,
	}
	action := model.InboundMoveParticipantAction{
		OperationID: jobs[1].OperationID, Role: "source", Epoch: jobs[1].Epoch, Step: "quiesce_source",
		RequestDigest: digest, ResultDigest: checkpoint.EvidenceDigest,
	}
	receipts[2].Authority = authority
	jobs[1].CoordinatorIncarnation = authority.CoordinatorIncarnation
	jobs[1].PendingStep = "account_source"
	jobs[1].StepDispatchUntil = 1000
	require(src.Create(&jobs).Error)
	require(src.Create(&receipts).Error)
	require(src.Create(&checkpoint).Error)
	require(src.Create(&peer).Error)
	require(src.Create(&action).Error)

	checkCopied := func(db *gorm.DB) {
		t.Helper()
		var copiedJobs []model.InboundMoveJob
		require(db.Order("id").Find(&copiedJobs).Error)
		if !reflect.DeepEqual(copiedJobs, jobs) {
			t.Fatalf("%s jobs = %+v, want %+v", db.Name(), copiedJobs, jobs)
		}
		var copiedReceipts []model.InboundMoveParticipant
		require(db.Order("epoch, role").Find(&copiedReceipts).Error)
		if !reflect.DeepEqual(copiedReceipts, receipts) {
			t.Fatalf("%s receipts = %+v, want %+v", db.Name(), copiedReceipts, receipts)
		}
		var copiedCheckpoint model.InboundMoveCheckpoint
		require(db.Take(&copiedCheckpoint).Error)
		if copiedCheckpoint != checkpoint {
			t.Fatalf("%s checkpoint = %+v, want %+v", db.Name(), copiedCheckpoint, checkpoint)
		}
		var copiedPeer model.InboundMovePeer
		require(db.Take(&copiedPeer).Error)
		if copiedPeer != peer {
			t.Fatalf("%s peer recovery record = %+v, want %+v", db.Name(), copiedPeer, peer)
		}
		var copiedAction model.InboundMoveParticipantAction
		require(db.Take(&copiedAction).Error)
		if copiedAction != action {
			t.Fatalf("%s participant action = %+v, want %+v", db.Name(), copiedAction, action)
		}
	}
	generate := func(db *gorm.DB, id int, operationID string) model.InboundMoveJob {
		t.Helper()
		next := model.InboundMoveJob{
			OperationID: operationID, InboundID: id, ActiveInboundID: &id,
			DestinationNodeID: 4, SnapshotDigest: digest, Phase: "reserved",
		}
		require(db.Create(&next).Error)
		if maxEpoch := jobs[len(jobs)-1].Epoch; next.Epoch <= maxEpoch {
			t.Fatalf("%s generated epoch = %d, want > %d", db.Name(), next.Epoch, maxEpoch)
		}
		return next
	}

	pg, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	require(err)
	pool, err := pg.DB()
	require(err)
	t.Cleanup(func() { _ = pool.Close() })
	require(pg.AutoMigrate(&model.InboundMoveJob{}))
	previous := jobs[0]
	previous.Epoch = 314
	require(pg.Create(&previous).Error)
	const fault = "test:inbound_step_sequence_restart"
	injected := errors.New("injected failure restarting inbound move sequence")
	require(pg.Callback().Raw().Before("gorm:raw").Register(fault, func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "ALTER SEQUENCE ") {
			tx.AddError(injected)
		}
	}))
	err = copyMigrationData(src, pg)
	require(pg.Callback().Raw().Remove(fault))
	if !errors.Is(err, injected) {
		t.Fatalf("migration did not report sequence repair failure: %v", err)
	}
	var retained []model.InboundMoveJob
	require(pg.Find(&retained).Error)
	if !reflect.DeepEqual(retained, []model.InboundMoveJob{previous}) {
		t.Fatalf("failed sequence repair published copied history: %+v", retained)
	}
	require(MigrateData(srcPath, dsn))
	require(MigrateData(srcPath, dsn))
	checkCopied(pg)
	jobs = append(jobs, generate(pg, 8, "507c181f-0ace-4608-a1e1-543ee106b633"))

	dstPath := t.TempDir() + "/restored.db"
	require(ExportPostgresToSQLite(dsn, dstPath))
	dst := openCopyTestDB(t, dstPath)
	checkCopied(dst)
	generate(dst, 9, "27e9a06e-4d32-45c7-9766-24519727e0e0")
}
