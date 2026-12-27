package job

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func openOutgoingTrafficDB(t *testing.T, used int64) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	dbtest.InitDB(t, filepath.Join(dir, "x-ui.db"))
	inbound := model.Inbound{Tag: "retry-in", Protocol: model.VLESS, Enable: true, Settings: "{}"}
	if err := database.GetDB().Create(&inbound).Error; err != nil {
		t.Fatal(err)
	}
	client := xray.ClientTraffic{Email: "retry@example", InboundId: inbound.Id, Enable: true, Up: used, Down: 2 * used}
	if err := database.GetDB().Create(&client).Error; err != nil {
		t.Fatal(err)
	}
}

func assertOutgoingTrafficTotals(t *testing.T, want int64) {
	t.Helper()
	var got xray.ClientTraffic
	if err := database.GetDB().Where("email = ?", "retry@example").First(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.Up != want || got.Down != 2*want {
		t.Fatalf("client traffic up/down = %d/%d, want %d/%d", got.Up, got.Down, want, 2*want)
	}
}

// failClientTrafficWrites makes every usage commit fail until the returned func runs.
func failClientTrafficWrites(t *testing.T) (restore func()) {
	t.Helper()
	const name = "test:outgoing_fail_client_traffic"
	raw := database.GetDB().Callback().Raw()
	if err := raw.Before("gorm:raw").Register(name, func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "UPDATE client_traffics SET up =") {
			_ = tx.AddError(errors.New("injected client traffic write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := raw.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
}

func startOutgoingTrafficJob(t *testing.T) (*trafficRetryStats, *XrayTrafficJob) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell stub for the managed process")
	}
	openOutgoingTrafficDB(t, 0)
	fake, _, backendPort := startTrafficRetryStats(t)
	_, _ = startTrafficRetryCoreFixture(t, backendPort, "core")
	job := NewXrayTrafficJob()
	job.Run()
	return fake, job
}

func TestOutgoingCoreTrafficIsCommittedOnceByTheNextPoll(t *testing.T) {
	fake, job := startOutgoingTrafficJob(t)
	fake.counter.Store(100)
	job.Run()
	assertOutgoingTrafficTotals(t, 100)

	fake.counter.Store(220)
	if err := job.CollectOutgoingCore(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The caller holds the Xray lifecycle lock, so the read must not write.
	assertOutgoingTrafficTotals(t, 100)

	restore := failClientTrafficWrites(t)
	fake.counter.Store(260)
	job.Run()
	assertOutgoingTrafficTotals(t, 100)
	restore()

	// An unconfirmed sample is retried alone; the poll after it reads what came since.
	for _, want := range []int64{220, 260, 260} {
		job.Run()
		assertOutgoingTrafficTotals(t, want)
	}
}

func TestOutgoingCoreTrafficIsNotCommittedToARestoredDatabase(t *testing.T) {
	fake, job := startOutgoingTrafficJob(t)
	restore := failClientTrafficWrites(t)
	fake.counter.Store(50)
	job.Run()
	if job.pending == nil {
		t.Fatal("the failed commit did not keep its sample")
	}
	fake.counter.Store(120)
	if err := job.CollectOutgoingCore(t.Context()); err != nil {
		t.Fatal(err)
	}
	restore()

	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	openOutgoingTrafficDB(t, 7)
	database.MarkRestored()
	job.Run()
	assertOutgoingTrafficTotals(t, 7)
	fake.counter.Store(150)
	job.Run()
	assertOutgoingTrafficTotals(t, 37)
}

// lostAckPool commits every transaction and, while armed, reports the commit as failed,
// like a connection that drops before the server's answer arrives.
type lostAckPool struct {
	*sql.DB
	armed atomic.Bool
}

type lostAckTx struct {
	*sql.Tx
	pool *lostAckPool
}

func (p *lostAckPool) GetDBConn() (*sql.DB, error) { return p.DB, nil }

func (p *lostAckPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostAckTx{Tx: tx, pool: p}, nil
}

func (tx *lostAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.pool.armed.Load() {
		return errors.New("injected lost commit acknowledgement")
	}
	return nil
}

func loseCommitAcks(t *testing.T) *lostAckPool {
	t.Helper()
	db := database.GetDB()
	conn, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	original := db.Statement.ConnPool
	pool := &lostAckPool{DB: conn}
	db.Statement.ConnPool = pool
	t.Cleanup(func() { db.Statement.ConnPool = original })
	return pool
}

func TestOutgoingCoreTrafficIsCountedOnceWhenACommitAckIsLost(t *testing.T) {
	t.Run("the poll's commit, then the core stops", func(t *testing.T) {
		fake, job := startOutgoingTrafficJob(t)
		pool := loseCommitAcks(t)
		pool.armed.Store(true)
		fake.counter.Store(50)
		job.Run()
		pool.armed.Store(false)
		if job.pending == nil {
			t.Fatal("the lost acknowledgement did not leave the sample unconfirmed")
		}
		fake.counter.Store(120)
		if err := job.CollectOutgoingCore(t.Context()); err != nil {
			t.Fatal(err)
		}
		job.Run()
		job.Run()
		assertOutgoingTrafficTotals(t, 120)
	})
	t.Run("the stopped core's commit, then a poll", func(t *testing.T) {
		fake, job := startOutgoingTrafficJob(t)
		pool := loseCommitAcks(t)
		fake.counter.Store(120)
		if err := job.CollectOutgoingCore(t.Context()); err != nil {
			t.Fatal(err)
		}
		fake.counter.Store(150)
		pool.armed.Store(true)
		job.Run()
		pool.armed.Store(false)
		assertOutgoingTrafficTotals(t, 120)
		job.Run()
		job.Run()
		assertOutgoingTrafficTotals(t, 150)
	})
}

func TestShutdownFlushInformsTheReceiverOfEverythingItCommits(t *testing.T) {
	fake, job := startOutgoingTrafficJob(t)
	var informed atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		var report informReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
		}
		for _, client := range report.Clients {
			informed.Add(client.Up)
		}
	}))
	t.Cleanup(server.Close)
	routeExternalInformTo(t, server)
	enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic", 60)

	fake.counter.Store(40)
	job.Run()
	restore := failClientTrafficWrites(t)
	fake.counter.Store(100)
	job.Run()
	restore()
	fake.counter.Store(130)
	if err := job.CollectOutgoingCore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := job.FlushStoppedTraffic(); err != nil {
		t.Fatal(err)
	}
	assertOutgoingTrafficTotals(t, 130)
	if got := informed.Load(); got != 130 {
		t.Fatalf("the receiver was told %d bytes when the flush returned, the panel counted 130", got)
	}
}

func TestOutgoingCoreTrafficReachesTheExternalInform(t *testing.T) {
	fake, job := startOutgoingTrafficJob(t)
	reports := make(chan int64, 8)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var report informReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
		}
		var up int64
		for _, client := range report.Clients {
			up += client.Up
		}
		reports <- up
	}))
	t.Cleanup(server.Close)
	routeExternalInformTo(t, server)
	enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic", 0)
	at := time.Now().Add(-time.Hour)
	job.clockFn = func() time.Time { return at }

	fake.counter.Store(120)
	if err := job.CollectOutgoingCore(t.Context()); err != nil {
		t.Fatal(err)
	}
	fake.counter.Store(200)
	job.Run()
	at = at.Add(time.Minute)
	job.Run()
	assertOutgoingTrafficTotals(t, 200)
	var informed int64
	for informed < 200 {
		select {
		case up := <-reports:
			informed += up
		case <-time.After(5 * time.Second):
			t.Fatalf("the receiver was told %d of the 200 bytes the panel counted", informed)
		}
	}
	if informed != 200 {
		t.Fatalf("the receiver was told %d bytes, the panel counted 200", informed)
	}
}

func TestOutgoingCoreThatStopsAnsweringLosesNoBaseline(t *testing.T) {
	fake, job := startOutgoingTrafficJob(t)
	fake.counter.Store(100)
	fake.mu.Lock() // QueryStats now blocks like a hung core
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := job.CollectOutgoingCore(ctx)
	elapsed := time.Since(started)
	fake.mu.Unlock()
	if err == nil {
		t.Fatal("a read the core never answered reported success")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("a hung core held the stop for %v, want the 100ms the caller allowed", elapsed)
	}
	job.Run()
	assertOutgoingTrafficTotals(t, 100)
}

func TestFlushDrainedTCPInboundCommitsOutgoingTrafficFirst(t *testing.T) {
	openOutgoingTrafficDB(t, 0)
	source := inboundmove.ParticipantRequest{
		OperationID: uuid.NewString(), CoordinatorGUID: uuid.NewString(), Epoch: 3, InboundID: 17,
		Role: inboundmove.Source, Resource: "tag:move-source", SnapshotDigest: strings.Repeat("a", 64),
	}
	if _, err := inboundmove.ReserveParticipant(t.Context(), database.GetDB(), source); err != nil {
		t.Fatal(err)
	}
	job := NewXrayTrafficJob()
	job.outgoing = []*xrayTrafficSample{{
		generation: database.RestoreGeneration(), id: "stopped-core",
		clients: []*xray.ClientTraffic{{Email: "retry@example", Up: 25, Down: 50}},
	}}
	// No core runs, so the drain itself fails; the traffic of the stopped one must not wait for it.
	if _, err := job.FlushDrainedTCPInbound(t.Context(), source, nil, "move-source", 8443, nil); err == nil ||
		!strings.Contains(err.Error(), "no current accounting baseline") {
		t.Fatalf("FlushDrainedTCPInbound error = %v, want the missing baseline", err)
	}
	assertOutgoingTrafficTotals(t, 25)
}
