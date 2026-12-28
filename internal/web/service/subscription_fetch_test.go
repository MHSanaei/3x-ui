package service

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func fetchTestIdentities(t *testing.T, db *gorm.DB, subID string) []SubscriptionFetchIdentity {
	t.Helper()
	var ids []SubscriptionFetchIdentity
	if err := db.Table("clients").Select("id AS client_id, email, sub_id, snapshot_revision AS revision").
		Where("sub_id = ?", subID).Order("id").Scan(&ids).Error; err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestSubscriptionFetchDelayedIdentityAndDrain(t *testing.T) {
	for _, name := range []string{"reassign", "recreate", "shared membership", "cancel", "restore", "expiry"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "timestamps.db")
			t.Setenv("XUI_DB_FOLDER", filepath.Dir(path))
			db := initNodeSnapshotDB(t, path)
			startSerializedWriter(t)
			const subID = "shared-timestamp"
			inbound := model.Inbound{Tag: "subscription-source"}
			if err := db.Create(&inbound).Error; err != nil {
				t.Fatal(err)
			}
			makeClient := func(email, sub string, id int) model.ClientRecord {
				t.Helper()
				row := model.ClientRecord{Id: id, Email: email, SubID: sub}
				if err := db.Create(&row).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Create(&model.ClientInbound{ClientId: row.Id, InboundId: inbound.Id}).Error; err != nil {
					t.Fatal(err)
				}
				return row
			}
			first := makeClient("first", subID, 0)
			second := makeClient("second", subID, 0)
			third := makeClient("third", "other", 0)
			for _, client := range []model.ClientRecord{first, second, third} {
				if err := db.Create(&xray.ClientTraffic{Email: client.Email}).Error; err != nil {
					t.Fatal(err)
				}
			}
			ids := fetchTestIdentities(t, db, subID)
			if len(ids) != 2 || ids[0].Revision == "" || ids[1].Revision == "" {
				t.Fatal("fixture has no fenced shared identities")
			}
			for i := range ids {
				ids[i].InboundID = inbound.Id
			}
			generation := database.ConnectionGeneration()
			enter, release := make(chan struct{}), make(chan struct{})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			owner := make(chan error, 1)
			go func() {
				owner <- submitTrafficWriteBackground(func() error {
					close(enter)
					<-release
					return nil
				})
			}()
			waitTrafficWriterSignal(t, enter, "writer did not block")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stamp := time.Now().UnixMilli()
			firstWant, secondWant := stamp+1, stamp+1
			if name == "cancel" {
				cancel()
				firstWant, secondWant = 0, 0
			}
			QueueSubscriptionFetch(ctx, generation, ids, stamp, 0)
			QueueSubscriptionFetch(ctx, generation, ids, stamp+1, 0)
			QueueSubscriptionFetch(ctx, generation, ids, stamp-1, 0)
			cancel()
			var restored chan error
			var restoreDrained chan struct{}
			switch name {
			case "reassign":
				if err := db.Model(&first).Update("sub_id", "retired").Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&third).Update("sub_id", subID).Error; err != nil {
					t.Fatal(err)
				}
				firstWant = 0
			case "recreate":
				if err := db.Where("client_id = ?", first.Id).Delete(&model.ClientInbound{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Delete(&first).Error; err != nil {
					t.Fatal(err)
				}
				makeClient(first.Email, subID, first.Id)
				firstWant = 0
			case "shared membership":
				if err := db.Where("client_id = ? AND inbound_id = ?", first.Id, inbound.Id).Delete(&model.ClientInbound{}).Error; err != nil {
					t.Fatal(err)
				}
				if err := db.Model(&third).Update("sub_id", subID).Error; err != nil {
					t.Fatal(err)
				}
				firstWant = 0
			case "restore":
				restored = make(chan error, 1)
				restoreDrained = make(chan struct{})
				deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
				defer stop()
				go func() {
					lease, releaseRestore, err := beginDatabaseRestore()
					close(restoreDrained)
					if err == nil {
						err = errors.Join(lease.InitDB(path, nil), releaseRestore())
					}
					restored <- err
				}()
				for {
					databaseWork.Lock()
					paused := databaseWork.drained != nil
					databaseWork.Unlock()
					if paused {
						break
					}
					if deadline.Err() != nil {
						t.Fatal("restore admission did not close")
					}
					runtime.Gosched()
				}
				QueueSubscriptionFetch(t.Context(), generation, ids, stamp+2, 0)
			case "expiry":
				twMu.Lock()
				queue := twAdmission.fetches
				queue.expirePending(time.Now().Add(subscriptionFetchMaxAge))
				twMu.Unlock()
				firstWant, secondWant = 0, 0
			}
			close(release)
			if err := waitTrafficWriterErr(t, owner); err != nil {
				t.Fatal(err)
			}
			if restored != nil {
				waitTrafficWriterSignal(t, restoreDrained, "subscription work did not drain for restore")
				// Reopening and migrating the disposable database is outside the writer drain.
				if err := <-restored; err != nil {
					t.Fatal(err)
				}
				db = database.GetDB()
				if database.ConnectionGeneration() == generation {
					t.Fatal("restore did not replace the pool")
				}
				QueueSubscriptionFetch(t.Context(), generation, ids, stamp+3, 0)
			}
			StopTrafficWriter()
			for email, expected := range map[string]int64{"first": firstWant, "second": secondWant, "third": 0} {
				if got := readTraffic(t, db, email).LastSubFetch; got != expected {
					t.Errorf("%s timestamp=%d, want %d", email, got, expected)
				}
			}
		})
	}
}

func TestSubscriptionFetchQueueStaysBounded(t *testing.T) {
	startSerializedWriter(t)
	entered, release, owner := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	defer close(release)
	go func() {
		owner <- submitTrafficWrite(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	waitTrafficWriterSignal(t, entered, "writer did not block")
	identities := make([]SubscriptionFetchIdentity, SubscriptionFetchLimit+1)
	for i := range identities {
		identities[i] = SubscriptionFetchIdentity{ClientID: i + 1, Email: "test", SubID: "test", Revision: "fenced"}
	}
	generation := database.ConnectionGeneration()
	QueueSubscriptionFetch(t.Context(), generation, identities, 100, 0)
	QueueSubscriptionFetch(t.Context(), generation, identities[:1], 300, 0)
	QueueSubscriptionFetch(t.Context(), generation, identities[:1], 200, 0)
	twMu.Lock()
	queue := twAdmission.fetches
	count, newest, stats := len(queue.pending), queue.pending[identities[0]].at, queue.stats
	queue.expirePending(time.Now().Add(subscriptionFetchMaxAge))
	twMu.Unlock()
	if count != SubscriptionFetchLimit || newest != 300 || stats.maxBacklog != SubscriptionFetchLimit ||
		stats.coalesced != 2 || stats.dropped != 1 || stats.admitted != uint64(SubscriptionFetchLimit+2) {
		t.Fatalf("unexpected bounded backlog: size=%d newest=%d stats=%+v", count, newest, stats)
	}
}
