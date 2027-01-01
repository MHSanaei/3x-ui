package service

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"

	"gorm.io/gorm"
)

var errInjectedHwidDelete = errors.New("injected client_hwids delete failure")

func failHwidDeletes(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Callback().Delete().Before("gorm:delete").Register("t:hwid:fail", func(tx *gorm.DB) {
		if tx.Statement != nil && tx.Statement.Table == "client_hwids" {
			_ = tx.AddError(errInjectedHwidDelete)
		}
	}); err != nil {
		t.Fatalf("register callback: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Callback().Delete().Remove("t:hwid:fail"); err != nil {
			t.Fatalf("remove callback: %v", err)
		}
	})
}

func seedHwids(t *testing.T, db *gorm.DB, subID string, n int) {
	t.Helper()
	now := time.Now().UnixMilli()
	rows := make([]model.ClientHwid, 0, n)
	for i := range n {
		rows = append(rows, model.ClientHwid{
			SubID: subID, HwidHash: fmt.Sprintf("%s-hash-%d", subID, i),
			FirstSeen: now, LastSeen: now + int64(i),
		})
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("seed client_hwids for %q: %v", subID, err)
	}
}

func assertHwidState(t *testing.T, db *gorm.DB, email string, limit, devices int) {
	t.Helper()
	var rec model.ClientRecord
	if err := db.Where("email = ?", email).First(&rec).Error; err != nil {
		t.Fatalf("reload client: %v", err)
	}
	if rec.LimitHwid != limit {
		t.Fatalf("limit_hwid = %d, want %d", rec.LimitHwid, limit)
	}
	var n int64
	if err := db.Model(&model.ClientHwid{}).Where("sub_id = ?", rec.SubID).Count(&n).Error; err != nil {
		t.Fatalf("count client_hwids: %v", err)
	}
	if n != int64(devices) {
		t.Fatalf("client_hwids = %d, want %d", n, devices)
	}
}

func TestSetClientLimitHwidRollsBackFailedTrim(t *testing.T) {
	initClientHwidTestDB(t)
	db := database.GetDB()
	rec := seedHwidClient(t, 5)
	seedHwids(t, db, rec.SubID, 3)
	failHwidDeletes(t, db)

	err := (&ClientService{}).setClientLimitHwidByEmail(rec.Email, 1)
	if !errors.Is(err, errInjectedHwidDelete) {
		t.Fatalf("want errInjectedHwidDelete, got: %v", err)
	}
	assertHwidState(t, db, rec.Email, 5, 3)
}

func TestClientHwidTxRejectsUnserializedHandle(t *testing.T) {
	initClientHwidTestDB(t)
	db := database.GetDB()
	rec := seedHwidClient(t, 5)
	svc := &ClientService{}

	if err := svc.setClientLimitHwidByEmailTx(db, rec.Email, 1); !errors.Is(err, errClientHwidWriteNotSerialized) {
		t.Fatalf("bare handle error = %v, want errClientHwidWriteNotSerialized", err)
	}
	if err := runSerializedTx(func(tx *gorm.DB) error {
		return svc.setClientLimitHwidByEmailTx(tx, rec.Email, 1)
	}); err != nil {
		t.Fatalf("serialized update: %v", err)
	}
	assertHwidState(t, db, rec.Email, 1, 0)
}

func TestUnlimitedHwidTrackingCannotLandBehindNewLimit(t *testing.T) {
	initClientHwidTestDB(t)
	db := database.GetDB()
	rec := seedHwidClient(t, 0)
	svc := &ClientService{}
	if _, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: "device-one"}); err != nil {
		t.Fatalf("track first device: %v", err)
	}

	// The limit write and its trim stay uncommitted while the gate reads "no limit".
	written := make(chan struct{})
	release := make(chan struct{})
	limitDone := make(chan error, 1)
	go func() {
		limitDone <- runSerializedTx(func(tx *gorm.DB) error {
			err := svc.setClientLimitHwidByEmailTx(tx, rec.Email, 1)
			close(written)
			<-release
			return err
		})
	}()
	<-written

	type gate struct {
		res HwidGateResult
		err error
	}
	gateDone := make(chan gate, 1)
	go func() {
		res, err := svc.EnforceHwidForSubID(rec.SubID, HwidRequest{Hwid: "device-two"})
		gateDone <- gate{res, err}
	}()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if err := <-limitDone; err != nil {
		t.Fatalf("set limit: %v", err)
	}
	g := <-gateDone
	if g.err != nil {
		t.Fatalf("gate: %v", g.err)
	}
	if g.res.Allowed || !g.res.MaxDevicesReached || g.res.Limit != 1 {
		t.Fatalf("second device must meet the new limit: %+v", g.res)
	}
	assertHwidState(t, db, rec.Email, 1, 1)
}

func TestBulkAdjustHwidRollsBackFailedTrim(t *testing.T) {
	setupBulkDB(t)
	db := database.GetDB()
	rec := &model.ClientRecord{Email: "bulk-hwid@x", SubID: "bulk-sub", Enable: true, LimitHwid: 5}
	if err := db.Create(rec).Error; err != nil {
		t.Fatalf("seed client: %v", err)
	}
	seedHwids(t, db, rec.SubID, 3)
	failHwidDeletes(t, db)

	limit := 1
	res, _, err := (&ClientService{}).BulkAdjust(&InboundService{}, []string{rec.Email}, 0, 0, "", &limit, "")
	if err != nil {
		t.Fatalf("BulkAdjust: %v", err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != errInjectedHwidDelete.Error() {
		t.Fatalf("skipped = %+v, want injected failure", res.Skipped)
	}
	assertHwidState(t, db, rec.Email, 5, 3)
}

func TestBulkCreateWithdrawsTombstoneWhenHwidTrimFails(t *testing.T) {
	setupBulkDB(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	db := database.GetDB()
	const email = "reborn-bulk@x"
	const subID = "reborn-bulk-sub"
	tombstoneClientEmail(email)
	t.Cleanup(func() { withdrawClientTombstones(email) })
	seedHwids(t, db, subID, 3)
	failHwidDeletes(t, db)
	ib := mkInbound(t, 30441, model.VLESS, `{"clients":[]}`)

	res, _, err := (&ClientService{}).BulkCreate(&InboundService{}, []ClientCreatePayload{{
		Client: model.Client{
			Email: email, SubID: subID, ID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", Enable: true,
		},
		InboundIds: []int{ib.Id}, LimitHwid: 1,
	}})
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != errInjectedHwidDelete.Error() {
		t.Fatalf("skipped = %+v, want injected HWID failure", res.Skipped)
	}
	if isClientEmailTombstoned(email) {
		t.Fatal("live bulk-created client retained a delete tombstone")
	}
}

func TestSetClientLimitHwidIsSerializedWithSyncInbound(t *testing.T) {
	db := durablePostgresDB(t)
	if err := db.Exec("TRUNCATE client_hwids, clients RESTART IDENTITY CASCADE").Error; err != nil {
		t.Fatalf("reset tables: %v", err)
	}
	rec := seedHwidClient(t, 5)
	seedHwids(t, db, rec.SubID, 3)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)

	read := make(chan struct{})
	release := make(chan struct{})
	staleDone := make(chan error, 1)
	go func() {
		staleDone <- runSerializedTx(func(tx *gorm.DB) error {
			var stale model.ClientRecord
			if err := tx.Where("email = ?", rec.Email).First(&stale).Error; err != nil {
				return err
			}
			close(read)
			<-release
			return tx.Save(&stale).Error
		})
	}()
	<-read

	limitDone := make(chan error, 1)
	go func() { limitDone <- (&ClientService{}).setClientLimitHwidByEmail(rec.Email, 1) }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	if err := <-staleDone; err != nil {
		t.Fatalf("stale SyncInbound write: %v", err)
	}
	if err := <-limitDone; err != nil {
		t.Fatalf("set limit: %v", err)
	}
	assertHwidState(t, db, rec.Email, 1, 1)
}

// Each case starts a second writer while the first is about to add its device row.
func TestClientHwidWritersTakeTurnsPostgres(t *testing.T) {
	db := durablePostgresDB(t)
	StartTrafficWriter()
	t.Cleanup(StopTrafficWriter)
	svc := &ClientService{}
	enforce := func(hwid string) error {
		_, err := svc.EnforceHwidForSubID("sub-hwid", HwidRequest{Hwid: hwid})
		return err
	}

	for _, tc := range []struct {
		name   string
		limit  int
		seeded int
		banned bool
		second func(seeded int) error
		want   error
	}{
		{"another device", 1, 0, false, func(int) error { return enforce("device-two") }, nil},
		{"a new limit", 0, 1, false, func(int) error { return svc.setClientLimitHwidByEmail("hwid@example.com", 1) }, nil},
		{"an unblocked device", 1, 1, true, func(id int) error {
			return svc.SetClientHwidBlocked("hwid@example.com", id, false)
		}, errHwidUnblockNoFreeSlot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.Exec("TRUNCATE client_hwids, clients RESTART IDENTITY CASCADE").Error; err != nil {
				t.Fatalf("reset tables: %v", err)
			}
			rec := seedHwidClient(t, tc.limit)
			var seeded model.ClientHwid
			if tc.seeded > 0 {
				seedHwids(t, db, rec.SubID, tc.seeded)
				if err := db.First(&seeded).Error; err != nil {
					t.Fatalf("read seeded device: %v", err)
				}
			}
			if tc.banned {
				if err := svc.SetClientHwidBlocked(rec.Email, seeded.Id, true); err != nil {
					t.Fatalf("block seeded device: %v", err)
				}
			}

			adding, secondDone := make(chan struct{}), make(chan struct{})
			var once sync.Once
			if err := db.Callback().Create().Before("gorm:create").Register("t:hwid:turn", func(tx *gorm.DB) {
				if tx.Statement.Table != "client_hwids" {
					return
				}
				once.Do(func() {
					close(adding)
					select {
					case <-secondDone:
					case <-time.After(500 * time.Millisecond):
					}
				})
			}); err != nil {
				t.Fatalf("register callback: %v", err)
			}
			defer func() { _ = db.Callback().Create().Remove("t:hwid:turn") }()

			first := make(chan error, 1)
			go func() { first <- enforce("device-one") }()
			<-adding
			secondErr := tc.second(seeded.Id)
			close(secondDone)
			if err := <-first; err != nil {
				t.Fatalf("first writer: %v", err)
			}
			if !errors.Is(secondErr, tc.want) {
				t.Fatalf("second writer = %v, want %v", secondErr, tc.want)
			}
			var registered int64
			if err := db.Model(&model.ClientHwid{}).Where("blocked = ?", false).Count(&registered).Error; err != nil {
				t.Fatalf("count devices: %v", err)
			}
			if registered != 1 {
				t.Fatalf("registered devices = %d, want 1", registered)
			}
		})
	}
}

// The server has a fixed number of lock entries for all transactions together.
func TestClientHwidLocksOfOneWriteAreBoundedPostgres(t *testing.T) {
	db := durablePostgresDB(t)
	if err := db.Transaction(func(tx *gorm.DB) error {
		for i := range 3000 {
			if err := lockHwidsForSubID(tx, fmt.Sprintf("bulk-sub-%d", i)); err != nil {
				return err
			}
		}
		var held int64
		if err := tx.Raw("SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = ? AND pid = pg_backend_pid()", hwidLockClass).Scan(&held).Error; err != nil {
			return err
		}
		if held == 0 || held > 1024 {
			t.Errorf("3000 subscriptions hold %d locks, want 1 to 1024", held)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkSetClientLimitHwidSerialized(b *testing.B) {
	dbDir := b.TempDir()
	b.Setenv("XUI_DB_FOLDER", dbDir)
	dbtest.InitDB(b, filepath.Join(dbDir, "x-ui.db"))
	StartTrafficWriter()
	b.Cleanup(StopTrafficWriter)
	db := database.GetDB()
	emails := make([]string, 100)
	for i := range emails {
		emails[i] = fmt.Sprintf("bench-%03d@x", i)
		rec := &model.ClientRecord{Email: emails[i], SubID: fmt.Sprintf("bench-sub-%03d", i), Enable: true}
		if err := db.Create(rec).Error; err != nil {
			b.Fatalf("seed client: %v", err)
		}
	}
	svc := &ClientService{}
	for _, count := range []int{1, 100} {
		b.Run(fmt.Sprintf("clients_%d", count), func(b *testing.B) {
			for range b.N {
				for i := range count {
					if err := svc.setClientLimitHwidByEmail(emails[i], 2); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
