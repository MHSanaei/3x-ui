package job

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/op/go-logging"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	xuilogger "github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// 3x-ui logger must be initialised once before any code path that can
// log a warning. otherwise log.Warningf panics on a nil logger.
var loggerInitOnce sync.Once

// setupIntegrationDB closes its temporary SQLite database before directory cleanup.

func setupIntegrationDB(t *testing.T) {
	t.Helper()

	loggerInitOnce.Do(func() {
		xuilogger.InitLogger(logging.ERROR)
	})

	dbDir := t.TempDir()
	logDir := t.TempDir()

	t.Setenv("XUI_DB_FOLDER", dbDir)
	t.Setenv("XUI_DB_TYPE", "sqlite")
	t.Setenv("XUI_DB_DSN", "")
	t.Setenv("XUI_LOG_FOLDER", logDir)

	// updateInboundClientIps calls log.SetOutput on the package global,
	// which would leak to other tests in the same binary.
	origLogWriter := log.Writer()
	origLogFlags := log.Flags()
	t.Cleanup(func() {
		log.SetOutput(origLogWriter)
		log.SetFlags(origLogFlags)
	})

	dbtest.InitDB(t, filepath.Join(dbDir, "x-ui.db"))
}

// enforceIpLimitForTest runs the same two steps processObserved does: select
// inside the transaction, publish only once it would have committed.
func (j *CheckClientIpJob) enforceIpLimitForTest(t *testing.T, row *model.InboundClientIps, inbound *model.Inbound, email string, limit int, live []model.ClientIpEntry, observedAreLive bool) (banned bool, published []model.ClientIpEntry) {
	t.Helper()
	candidates, keptLive := j.updateInboundClientIps(database.GetDB(), row, inbound, email, limit, 0, live, true, observedAreLive)
	actionable := j.selectAdvancedSinceLastBan(email, candidates)
	done := j.publishBans([]pendingBan{{inbound: inbound, email: email, candidates: candidates, keptLive: keptLive}})
	if len(done) == 0 {
		return false, nil
	}
	return true, actionable
}

// seed an inbound whose settings json has a single client with the
// given email and ip limit.
func seedInboundWithClient(t *testing.T, tag, email string, limitIp int) {
	t.Helper()
	seedInboundOnlyWithClient(t, tag, email, limitIp)
}

func seedInboundOnlyWithClient(t *testing.T, tag, email string, limitIp int) *model.Inbound {
	t.Helper()
	settings := map[string]any{
		"clients": []map[string]any{
			{
				"email":   email,
				"limitIp": limitIp,
				"enable":  true,
			},
		},
	}
	settingsJSON, err := json.Marshal(settings)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	inbound := &model.Inbound{
		Tag:      tag,
		Enable:   true,
		Protocol: model.VLESS,
		Port:     4321,
		Settings: string(settingsJSON),
	}
	if err := database.GetDB().Create(inbound).Error; err != nil {
		t.Fatalf("seed inbound: %v", err)
	}
	return inbound
}

func seedLinkedInboundWithClient(t *testing.T, tag, email string, limitIp int) *model.Inbound {
	t.Helper()
	inbound := seedInboundOnlyWithClient(t, tag, email, limitIp)
	client := &model.ClientRecord{Email: email, LimitIP: limitIp}
	if err := database.GetDB().Create(client).Error; err != nil {
		t.Fatalf("seed client record: %v", err)
	}
	link := &model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}
	if err := database.GetDB().Create(link).Error; err != nil {
		t.Fatalf("seed client inbound link: %v", err)
	}
	return inbound
}

// seed an InboundClientIps row with the given blob.
func seedClientIps(t *testing.T, email string, ips []model.ClientIpEntry) *model.InboundClientIps {
	t.Helper()
	blob, err := model.MarshalClientIpEntries(ips)
	if err != nil {
		t.Fatalf("marshal ips: %v", err)
	}
	row := &model.InboundClientIps{
		ClientEmail: email,
		Ips:         blob,
	}
	if err := database.GetDB().Create(row).Error; err != nil {
		t.Fatalf("seed InboundClientIps: %v", err)
	}
	return row
}

// read the persisted blob and parse it back.
func readClientIps(t *testing.T, email string) []model.ClientIpEntry {
	t.Helper()
	row := &model.InboundClientIps{}
	if err := database.GetDB().Where("client_email = ?", email).First(row).Error; err != nil {
		t.Fatalf("read InboundClientIps for %s: %v", email, err)
	}
	if row.Ips == "" {
		return nil
	}
	var out []model.ClientIpEntry
	if err := json.Unmarshal([]byte(row.Ips), &out); err != nil {
		t.Fatalf("unmarshal Ips blob %q: %v", row.Ips, err)
	}
	return out
}

// make a lookup map so asserts don't depend on slice order.
func ipSet(entries []model.ClientIpEntry) map[string]int64 {
	out := make(map[string]int64, len(entries))
	for _, e := range entries {
		out[e.IP] = e.Timestamp
	}
	return out
}

// With the access-log fallback removed, an unavailable online-stats API (xray
// down, as in this unit test) must make Run a clean no-op: no fail2ban probe, no
// ban log, and no inbound_client_ips rows — never a crash or partial work.
func TestRun_NoOpWhenOnlineApiUnavailable(t *testing.T) {
	setupIntegrationDB(t)
	t.Setenv("XUI_ENABLE_FAIL2BAN", "true")
	marker := fakeFail2BanClient(t)

	const email = "no-api-user"
	seedInboundWithClient(t, "inbound-no-api", email, 1)

	NewCheckClientIpJob().Run()

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fail2ban-client should not have been probed when the online API is unavailable, stat error: %v", err)
	}
	if info, err := os.Stat(readIpLimitLogPath()); err == nil && info.Size() > 0 {
		body, _ := os.ReadFile(readIpLimitLogPath())
		t.Fatalf("3xipl.log should be empty when Run no-ops, got:\n%s", body)
	}
	var count int64
	if err := database.GetDB().Model(&model.InboundClientIps{}).Where("client_email = ?", email).Count(&count).Error; err != nil {
		t.Fatalf("count InboundClientIps: %v", err)
	}
	if count != 0 {
		t.Fatalf("no IP-limit rows should be persisted when Run no-ops, got %d", count)
	}
}

// #4091 repro: client has limit=3, db still holds 3 idle ips from a
// few minutes ago, only one live ip is actually connecting. pre-fix:
// live ip got banned every tick and never appeared in the panel.
// post-fix: no ban, live ip persisted, historical ips still visible.
func TestUpdateInboundClientIps_LiveIpNotBannedByStillFreshHistoricals(t *testing.T) {
	setupIntegrationDB(t)

	const email = "pr4091-repro"
	seedInboundWithClient(t, "inbound-pr4091", email, 3)

	now := time.Now().Unix()
	// idle but still within the 30min staleness window.
	row := seedClientIps(t, email, []model.ClientIpEntry{
		{IP: "10.0.0.1", Timestamp: now - 20*60},
		{IP: "10.0.0.2", Timestamp: now - 15*60},
		{IP: "10.0.0.3", Timestamp: now - 10*60},
	})

	j := NewCheckClientIpJob()
	// the one that's actually connecting (user's 128.71.x.x).
	live := []model.ClientIpEntry{
		{IP: "128.71.1.1", Timestamp: now},
	}

	inbound, err := j.findInboundBySettingsFallback(email)
	if err != nil {
		t.Fatalf("findInboundBySettingsFallback: %v", err)
	}
	banned, published := j.enforceIpLimitForTest(t, row, inbound, email, 3, live, false)

	if banned {
		t.Fatalf("banned must be false with 1 live ip under limit 3")
	}
	if len(published) != 0 {
		t.Fatalf("published bans must be empty, got %v", published)
	}

	persisted := ipSet(readClientIps(t, email))
	for _, want := range []string{"128.71.1.1", "10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if _, ok := persisted[want]; !ok {
			t.Errorf("expected %s to be persisted in inbound_client_ips.ips; got %v", want, persisted)
		}
	}
	if got := persisted["128.71.1.1"]; got != now {
		t.Errorf("live ip timestamp should match the scan timestamp %d, got %d", now, got)
	}

	// 3xipl.log must not contain a ban line.
	if info, err := os.Stat(readIpLimitLogPath()); err == nil && info.Size() > 0 {
		body, _ := os.ReadFile(readIpLimitLogPath())
		t.Fatalf("3xipl.log should be empty when no ips are banned, got:\n%s", body)
	}
}

// opposite invariant: when several ips are actually live and exceed
// the limit, the oldest connection is dropped and the most recent one
// keeps the slot (last-IP-wins policy from #3735, restored in #4699).
func TestUpdateInboundClientIps_ExcessLiveIpIsStillBanned(t *testing.T) {
	setupIntegrationDB(t)

	const email = "pr4091-abuse"
	seedInboundWithClient(t, "inbound-pr4091-abuse", email, 1)

	now := time.Now().Unix()
	row := seedClientIps(t, email, []model.ClientIpEntry{
		{IP: "10.1.0.1", Timestamp: now - 60}, // original connection
	})

	j := NewCheckClientIpJob()
	// both live, limit=1. use distinct timestamps so sort-by-timestamp
	// is deterministic: 10.1.0.1 is the original (older) and must get
	// banned; 192.0.2.9 joined later and keeps the slot (last IP wins).
	live := []model.ClientIpEntry{
		{IP: "10.1.0.1", Timestamp: now - 5},
		{IP: "192.0.2.9", Timestamp: now},
	}

	inbound, err := j.findInboundBySettingsFallback(email)
	if err != nil {
		t.Fatalf("findInboundBySettingsFallback: %v", err)
	}
	banned, published := j.enforceIpLimitForTest(t, row, inbound, email, 1, live, false)

	if !banned {
		t.Fatalf("banned must be true when the live set exceeds the limit")
	}
	if len(published) != 1 || published[0].IP != "10.1.0.1" {
		t.Fatalf("expected 10.1.0.1 to be banned; published = %v", published)
	}

	persisted := ipSet(readClientIps(t, email))
	if _, ok := persisted["192.0.2.9"]; !ok {
		t.Errorf("newest IP 192.0.2.9 must still be persisted; got %v", persisted)
	}
	if _, ok := persisted["10.1.0.1"]; ok {
		t.Errorf("banned IP 10.1.0.1 must NOT be persisted; got %v", persisted)
	}

	// 3xipl.log must contain the ban line in the exact fail2ban format.
	body, err := os.ReadFile(readIpLimitLogPath())
	if err != nil {
		t.Fatalf("read 3xipl.log: %v", err)
	}
	wantSubstr := "[LIMIT_IP] Email = pr4091-abuse || Disconnecting OLD IP = 10.1.0.1"
	if !contains(string(body), wantSubstr) {
		t.Fatalf("3xipl.log missing expected ban line %q\nfull log:\n%s", wantSubstr, body)
	}
}

// #4800: per-client IP tracking must populate even when no client has an IP
// limit. processObserved records observed IPs for the panel regardless of any
// limit; only enforcement is gated, so a limit-free install still shows IPs. No
// ban may be written since there's no limit.
func TestProcessObserved_CollectsIpsWithoutLimit(t *testing.T) {
	setupIntegrationDB(t)

	const email = "no-limit-user"
	seedInboundWithClient(t, "inbound-no-limit", email, 0) // limitIp = 0

	observed := map[string]map[string]int64{
		email: {"203.0.113.10": time.Now().Unix()},
	}
	NewCheckClientIpJob().processObserved(observed, true, true)

	ips := readClientIps(t, email)
	if len(ips) != 1 || ips[0].IP != "203.0.113.10" {
		t.Fatalf("expected the observed IP to be collected without a limit, got %v", ips)
	}

	if info, err := os.Stat(readIpLimitLogPath()); err == nil && info.Size() > 0 {
		body, _ := os.ReadFile(readIpLimitLogPath())
		t.Fatalf("3xipl.log should be empty with no limit set, got:\n%s", body)
	}
}

// #6722: collection-only runs keep the enforcing run's 30-minute window; the
// old branch overwrote the blob, dropping IPs seen minutes earlier.
func TestProcessObserved_CollectionOnlyKeepsRecentWindow(t *testing.T) {
	setupIntegrationDB(t)

	const email = "window-user"
	seedInboundWithClient(t, "inbound-window", email, 0)
	fiveMinAgo := time.Now().Unix() - 5*60
	seedClientIps(t, email, []model.ClientIpEntry{{IP: "198.51.100.1", Timestamp: fiveMinAgo}})

	observed := map[string]map[string]int64{
		email: {"203.0.113.30": time.Now().Unix()},
	}
	NewCheckClientIpJob().processObserved(observed, false, true)

	got := ipSet(readClientIps(t, email))
	if _, ok := got["198.51.100.1"]; !ok {
		t.Fatalf("collection-only run dropped the recent IP 198.51.100.1, got %v", got)
	}
	if _, ok := got["203.0.113.30"]; !ok {
		t.Fatalf("collection-only run missed the observed IP 203.0.113.30, got %v", got)
	}
}

// staticOnlineUsers pins the job's online-stats source so Run can be driven
// end to end without a live xray core.
type staticOnlineUsers []xray.OnlineUser

func (s staticOnlineUsers) GetOnlineUsers() ([]xray.OnlineUser, bool, error) {
	return s, true, nil
}

// #6722: fail2ban disabled — an over-limit client is recorded but never banned;
// the setup can ban (limit 1, two IPs, fake fail2ban), so the flag stops it.
func TestRun_RecordsIpsWhenFail2banDisabled(t *testing.T) {
	setupIntegrationDB(t)
	t.Setenv("XUI_ENABLE_FAIL2BAN", "false")
	fakeFail2BanClient(t)

	const email = "track-only-user"
	seedLinkedInboundWithClient(t, "inbound-track-only", email, 1)

	j := NewCheckClientIpJob()
	j.onlineUsers = staticOnlineUsers{{Email: email, IPs: []xray.OnlineIP{
		{IP: "203.0.113.20"}, {IP: "203.0.113.21"},
	}}}
	// Bans need a stored row (the first scan only records), so run twice: the
	// second scan is where enforcement would fire if the flag allowed it.
	j.Run()
	j.Run()

	got := ipSet(readClientIps(t, email))
	if len(got) != 2 {
		t.Fatalf("expected both observed IPs recorded with fail2ban disabled, got %v", got)
	}
	if info, err := os.Stat(readIpLimitLogPath()); err == nil && info.Size() > 0 {
		body, _ := os.ReadFile(readIpLimitLogPath())
		t.Fatalf("3xipl.log must stay empty with fail2ban disabled, got:\n%s", body)
	}
}

// #4963: an observed IP for a renamed/deleted client (its email no longer maps
// to any inbound) must not create or resurrect an inbound_client_ips row, and
// must drop any orphan left behind — instead of erroring every run.
func TestProcessObserved_StaleEmailIsSkippedAndOrphanDropped(t *testing.T) {
	setupIntegrationDB(t)

	const staleEmail = "renamed-away"
	// No inbound references staleEmail. Pre-seed an orphan tracking row to
	// confirm the job removes it rather than leaving it to error forever.
	seedClientIps(t, staleEmail, []model.ClientIpEntry{{IP: "203.0.113.5", Timestamp: time.Now().Unix()}})

	observed := map[string]map[string]int64{
		staleEmail: {"203.0.113.5": time.Now().Unix()},
	}
	NewCheckClientIpJob().processObserved(observed, true, true)

	var count int64
	if err := database.GetDB().Model(&model.InboundClientIps{}).Where("client_email = ?", staleEmail).Count(&count).Error; err != nil {
		t.Fatalf("count InboundClientIps: %v", err)
	}
	if count != 0 {
		t.Fatalf("stale-email orphan row should be deleted, got %d row(s)", count)
	}
}

func TestProcessObservedCachesStaleEmailMissAndSkipsRepeatedSettingsLikeScans(t *testing.T) {
	setupIntegrationDB(t)
	checkCachesStaleEmailMiss(t)
}

func checkCachesStaleEmailMiss(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	inbound := seedLinkedInboundWithClient(t, "live-inbound", "live@example.com", 0)
	const staleEmail = "stale@example.com"
	const ip = "203.0.113.1"
	now := time.Now().Unix()
	seedClientIps(t, staleEmail, []model.ClientIpEntry{{IP: ip, Timestamp: now}})
	likeCount := 0
	watchInboundSettingsLike(t, func(*gorm.DB) { likeCount++ })
	deleteCount := 0
	const hook = "test:count_ip_deletes"
	if err := db.Callback().Delete().After("gorm:delete").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbound_client_ips" {
			deleteCount++
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Callback().Delete().Remove(hook) })

	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{staleEmail: {ip: now}}
	for tick := range 3 {
		job.processObserved(observed, false, true)
		var count int64
		if err := db.Model(&model.InboundClientIps{}).Where("client_email = ?", staleEmail).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("tick %d left %d orphan rows: %v", tick+1, count, err)
		}
	}
	if likeCount != 1 || deleteCount != 1 {
		t.Fatalf("three ticks triggered %d settings scans and %d deletes, want one of each", likeCount, deleteCount)
	}

	if err := db.Model(inbound).Update("remark", "unrelated edit").Error; err != nil {
		t.Fatal(err)
	}
	for range 3 {
		job.processObserved(observed, false, true)
	}
	if likeCount != 2 || deleteCount != 1 {
		t.Fatalf("three ticks after an unrelated edit: %d total settings scans and %d total deletes, want 2 and 1", likeCount, deleteCount)
	}
	t.Log("settings LIKE queries across three unchanged ticks: 1; across three ticks after one unrelated edit: 1")

	client := model.ClientRecord{Email: staleEmail, Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.ClientInbound{ClientId: client.Id, InboundId: inbound.Id}).Error; err != nil {
		t.Fatal(err)
	}
	job.processObserved(observed, false, true)
	if got := ipSet(readClientIps(t, staleEmail)); got[ip] != now || likeCount != 2 {
		t.Fatalf("recreated client: IPs %v, settings scans %d", got, likeCount)
	}
}

func TestProcessObservedAbortsTickOnLoadInboundsErrorWithoutLikeStorm(t *testing.T) {
	setupIntegrationDB(t)
	db := database.GetDB()
	const email = "live@example.com"
	seedLinkedInboundWithClient(t, "live-inbound", email, 0)
	likeCount := 0
	watchInboundSettingsLike(t, func(*gorm.DB) { likeCount++ })
	lookupErr := errors.New("injected membership read failure")
	const hook = "test:fail_membership_lookup"
	row := db.Callback().Row()
	fail := true
	if err := row.Before("gorm:row").Register(hook, func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "client_inbounds" {
			_ = tx.AddError(lookupErr)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = row.Remove(hook) })

	now := time.Now().Unix()
	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{
		email:               {"203.0.113.1": now},
		"stale@example.com": {"203.0.113.2": now},
	}
	if job.processObserved(observed, false, true) {
		t.Fatal("aborted tick reported a ban")
	}
	var count int64
	if err := db.Model(&model.InboundClientIps{}).Count(&count).Error; err != nil || count != 0 || likeCount != 0 {
		t.Fatalf("failed lookup caused %d IP writes and %d settings scans: %v", count, likeCount, err)
	}
	fail = false
	job.processObserved(observed, false, true)
	if got := ipSet(readClientIps(t, email)); got["203.0.113.1"] != now || likeCount != 1 {
		t.Fatalf("recovered membership tracked %v with %d settings queries", got, likeCount)
	}
}

func TestProcessObservedAbortsTickOnInboundRowQueryError(t *testing.T) {
	setupIntegrationDB(t)
	checkAbortsTickOnInboundRowQueryError(t)
}

func checkAbortsTickOnInboundRowQueryError(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	const email = "inbound-row-error@example.test"
	seedLinkedInboundWithClient(t, "inbound-row-error", email, 0)
	now := time.Now().Unix()
	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{
		email:               {"203.0.113.1": now},
		"stale@example.com": {"203.0.113.2": now},
	}
	scans := 0
	watchInboundSettingsLike(t, func(*gorm.DB) { scans++ })
	fail := true
	reads := 0
	query := db.Callback().Query()
	const hook = "test:fail_inbound_row_lookup"
	if err := query.Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && len(tx.Statement.Selects) == 0 {
			reads++
			if fail {
				_ = tx.AddError(errors.New("injected failed inbound row read"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })
	if job.processObserved(observed, false, true) {
		t.Fatal("aborted tick reported a ban")
	}
	var count int64
	if err := db.Model(&model.InboundClientIps{}).Count(&count).Error; err != nil || count != 0 || reads != 1 || scans != 0 {
		t.Fatalf("failed inbound read: %d IP rows, %d inbound reads, %d settings scans: %v", count, reads, scans, err)
	}
	fail = false
	job.processObserved(observed, false, true)
	if got := ipSet(readClientIps(t, email)); got["203.0.113.1"] != now || scans != 1 {
		t.Fatalf("recovered inbound read tracked %v with %d settings queries", got, scans)
	}
}

func TestProcessObservedInvalidatesLegacyMissOnInboundRevision(t *testing.T) {
	setupIntegrationDB(t)
	checkLegacyMissOnInboundRevision(t)
}

func checkLegacyMissOnInboundRevision(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	for _, change := range []string{"insert", "update"} {
		t.Run(change, func(t *testing.T) {
			email := change + "-legacy@example.test"
			inbound := seedInboundOnlyWithClient(t, change+"-legacy", "original-"+email, 0)
			if change == "insert" {
				if err := db.Delete(inbound).Error; err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().Unix()
			const ip = "203.0.113.1"
			observed := map[string]map[string]int64{email: {ip: now}}
			job := NewCheckClientIpJob()
			scans := 0
			watchInboundSettingsLike(t, func(*gorm.DB) { scans++ })
			job.processObserved(observed, false, true)
			job.processObserved(observed, false, true)
			if scans != 1 {
				t.Fatalf("unchanged miss triggered %d scans, want one", scans)
			}
			if change == "insert" {
				seedInboundOnlyWithClient(t, change+"-new-legacy", email, 0)
			} else {
				settings := strings.Replace(inbound.Settings, "original-"+email, email, 1)
				if err := db.Model(inbound).Update("settings", settings).Error; err != nil {
					t.Fatal(err)
				}
			}
			job.processObserved(observed, false, true)
			if got := ipSet(readClientIps(t, email)); got[ip] != now || scans != 2 {
				t.Fatalf("changed inbound tracked %v with %d scans, want %s and two scans", got, scans, ip)
			}
		})
	}
}

func TestProcessObservedRevalidatesBeforeDeletingNewIPRow(t *testing.T) {
	setupIntegrationDB(t)
	checkRevalidatesBeforeDeletingNewIPRow(t)
}

func checkRevalidatesBeforeDeletingNewIPRow(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	const email = "unknown-new-ip@example.test"
	const live = "linked-during-failure@example.test"
	const legacy = "zzz-legacy-during-failure@example.test"
	seedLinkedInboundWithClient(t, "linked-during-failure", live, 0)
	seedInboundOnlyWithClient(t, "legacy-during-failure", legacy, 0)
	now := time.Now().Unix()
	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{email: {"203.0.113.2": now}}
	job.processObserved(observed, false, true)
	original := seedClientIps(t, email, []model.ClientIpEntry{{IP: "203.0.113.2", Timestamp: now - 1}})
	observed[live] = map[string]int64{"203.0.113.3": now}
	observed[legacy] = map[string]int64{"203.0.113.4": now}
	fail := true
	scans := 0
	watchInboundSettingsLike(t, func(tx *gorm.DB) {
		scans++
		if fail && len(tx.Statement.Vars) == 1 && tx.Statement.Vars[0] == `%"`+email+"%" {
			_ = tx.AddError(errors.New("injected failed inbound settings read"))
		}
	})
	job.processObserved(observed, false, true)
	var existing model.InboundClientIps
	if err := db.Where("client_email = ?", email).First(&existing).Error; err != nil || existing.Ips != original.Ips {
		t.Fatalf("failed lookup changed existing IP data: %q, want %q: %v", existing.Ips, original.Ips, err)
	}
	if got := readClientIps(t, live); len(got) != 1 || got[0] != (model.ClientIpEntry{IP: "203.0.113.3", Timestamp: now}) {
		t.Fatalf("linked client was not tracked in the failed tick: %v", got)
	}
	if got := readClientIps(t, legacy); len(got) != 1 || got[0] != (model.ClientIpEntry{IP: "203.0.113.4", Timestamp: now}) {
		t.Fatalf("legacy client after failed lookup was not tracked: %v", got)
	}
	if scans != 2 {
		t.Fatalf("failed tick ran %d settings queries, want two", scans)
	}
	if _, cached := job.missingInbounds[email]; cached {
		t.Fatal("failed lookup left a negative cache entry")
	}

	fail = false
	job.processObserved(observed, false, true)
	var count int64
	if err := db.Model(&model.InboundClientIps{}).Where("client_email = ?", email).Count(&count).Error; err != nil || count != 0 || scans != 4 {
		t.Fatalf("successful revalidation left %d orphan rows after %d queries: %v", count, scans, err)
	}
	if got := ipSet(readClientIps(t, live)); got["203.0.113.3"] != now {
		t.Fatalf("linked client failed to recover: %v", got)
	}
}

func TestProcessObservedRetriesAfterInboundRevisionReadError(t *testing.T) {
	setupIntegrationDB(t)
	checkRetriesAfterInboundRevisionReadError(t)
}

func checkRetriesAfterInboundRevisionReadError(t *testing.T) {
	t.Helper()
	db := database.GetDB()
	const stale = "missing-revision@example.test"
	const live = "live-revision@example.test"
	seedLinkedInboundWithClient(t, "live-revision", live, 0)
	inbound := seedInboundOnlyWithClient(t, "legacy-revision", "original-"+stale, 0)
	now := time.Now().Unix()
	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{stale: {"203.0.113.1": now}}
	job.processObserved(observed, false, true)
	observed[live] = map[string]int64{"203.0.113.2": now}
	settings := strings.Replace(inbound.Settings, "original-"+stale, stale, 1)
	if err := db.Model(inbound).Update("settings", settings).Error; err != nil {
		t.Fatal(err)
	}
	scans := 0
	watchInboundSettingsLike(t, func(*gorm.DB) { scans++ })

	fail := true
	reads := 0
	query := db.Callback().Query()
	const hook = "test:fail_inbound_revision_read"
	if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && len(tx.Statement.Selects) == 2 &&
			tx.Statement.Selects[0] == "id" && tx.Statement.Selects[1] == "snapshot_revision" {
			reads++
			if fail {
				_ = tx.AddError(errors.New("injected failed inbound revision read"))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })
	job.processObserved(observed, false, true)
	if got := ipSet(readClientIps(t, live)); got["203.0.113.2"] != now {
		t.Fatalf("linked client was not tracked after failed revision read: %v", got)
	}
	if got := ipSet(readClientIps(t, stale)); got["203.0.113.1"] != now || reads != 1 || scans != 1 {
		t.Fatalf("legacy client tracked %v after %d revision reads and %d fallback scans", got, reads, scans)
	}

	observed = map[string]map[string]int64{"still-missing@example.test": {"203.0.113.3": now}}
	for range 2 {
		job.processObserved(observed, false, true)
	}
	if scans != 3 || len(job.missingInbounds) != 0 || len(job.missingInboundRevisions) != 0 {
		t.Fatalf("failed revision reads must bypass and clear cache: %d scans, %d misses, %d revisions",
			scans, len(job.missingInbounds), len(job.missingInboundRevisions))
	}
	fail = false
	for range 2 {
		job.processObserved(observed, false, true)
	}
	if scans != 4 || reads != 5 {
		t.Fatalf("recovery should cache the confirmed miss: %d revision reads, %d scans", reads, scans)
	}
}

func TestProcessObservedExpiresAndResetsMissCache(t *testing.T) {
	setupIntegrationDB(t)
	const email = "stale-lifecycle@example.test"
	now := time.Now().Unix()
	job := NewCheckClientIpJob()
	observed := map[string]map[string]int64{email: {"203.0.113.1": now}}
	scans := 0
	watchInboundSettingsLike(t, func(*gorm.DB) { scans++ })
	job.processObserved(observed, false, true)
	job.missingInbounds[email] = now - ipPruneIntervalSeconds
	job.processObserved(observed, false, true)
	if scans != 2 {
		t.Fatalf("after cache expiration: got %d scans, want two", scans)
	}

	generation := database.ConnectionGeneration()
	setupIntegrationDB(t)
	if database.ConnectionGeneration() == generation {
		t.Fatal("opening a new database did not advance connection generation")
	}
	watchInboundSettingsLike(t, func(*gorm.DB) { scans++ })
	job.processObserved(observed, false, true)
	job.processObserved(observed, false, true)
	if scans != 3 {
		t.Fatalf("after database switch: got %d scans, want three", scans)
	}
}

func watchInboundSettingsLike(t *testing.T, observe func(*gorm.DB)) {
	t.Helper()
	query := database.GetDB().Callback().Query()
	const hook = "test:watch_settings_like"
	if err := query.After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "inbounds" && strings.Contains(tx.Statement.SQL.String(), "settings LIKE") {
			observe(tx)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = query.Remove(hook) })
}

// readIpLimitLogPath reads the 3xipl.log path the same way the job
// does via xray.GetIPLimitLogPath but without importing xray here
// just for the path helper (which would pull a lot more deps into the
// test binary). The env-derived log folder is deterministic.
func readIpLimitLogPath() string {
	folder := os.Getenv("XUI_LOG_FOLDER")
	if folder == "" {
		folder = filepath.Join(".", "log")
	}
	return filepath.Join(folder, "3xipl.log")
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// the exact clients/client_inbounds relation must win over the substring scan,
// so a client is resolved to its own inbound even when another inbound holds a
// superstring email.
func TestLoadInboundsByEmailsUsesClientInboundLink(t *testing.T) {
	setupIntegrationDB(t)

	want := seedLinkedInboundWithClient(t, "linked-inbound", "exact@example.com", 1)
	seedInboundOnlyWithClient(t, "other-inbound", "not-exact@example.com", 1)

	inbounds, err := (&CheckClientIpJob{}).loadInboundsByEmails([]string{"exact@example.com"})
	if err != nil {
		t.Fatalf("loadInboundsByEmails returned error: %v", err)
	}
	if got := inbounds["exact@example.com"]; got == nil || got.Id != want.Id {
		t.Fatalf("loadInboundsByEmails returned inbound %v, want %d", got, want.Id)
	}
}

// the substring fallback must still verify the exact email inside settings, so
// "ann@example.com" does not match an inbound holding "joann@example.com".
func TestFindInboundBySettingsFallbackRejectsSubstringFallbackMatch(t *testing.T) {
	setupIntegrationDB(t)

	seedInboundOnlyWithClient(t, "substring-only", "joann@example.com", 1)

	if got, err := (&CheckClientIpJob{}).findInboundBySettingsFallback("ann@example.com"); err == nil {
		t.Fatalf("substring email matched inbound %d; want no exact match", got.Id)
	}
}

func TestFindInboundBySettingsFallbackEscapesLikeWildcardsAndQuotes(t *testing.T) {
	setupIntegrationDB(t)
	checkSettingsFallbackPattern(t)
}

func checkSettingsFallbackPattern(t *testing.T) {
	t.Helper()
	ann := seedInboundOnlyWithClient(t, "ann", "ann@example.com", 0)
	seedInboundOnlyWithClient(t, "joann", "joann@example.com", 0)
	literal := seedInboundOnlyWithClient(t, "literal", "a_b%c@example.com", 0)
	job := NewCheckClientIpJob()
	if got, err := job.findInboundBySettingsFallback("aXbZc@example.com"); !errors.Is(err, gorm.ErrRecordNotFound) || got != nil {
		t.Fatalf("nonexistent email resolved to %v, err %v", got, err)
	}
	seedInboundOnlyWithClient(t, "wildcard-decoy", "aXbZc@example.com", 0)
	queries := 0
	watchInboundSettingsLike(t, func(tx *gorm.DB) {
		queries++
		if !strings.Contains(tx.Statement.SQL.String(), `ESCAPE '\'`) || tx.RowsAffected != 1 {
			t.Errorf("fallback candidate query matched %d rows: %s", tx.RowsAffected, tx.Statement.SQL.String())
		}
	})
	for _, target := range []struct {
		email string
		id    int
	}{{"ann@example.com", ann.Id}, {"a_b%c@example.com", literal.Id}} {
		got, err := job.findInboundBySettingsFallback(target.email)
		if err != nil || got == nil || got.Id != target.id {
			t.Fatalf("lookup for %q resolved to %v, err %v, want inbound %d", target.email, got, err, target.id)
		}
	}
	if queries != 2 {
		t.Fatalf("settings queries = %d, want 2", queries)
	}
}

func TestProcessObservedTracksLegacyEmailStartingWithQuote(t *testing.T) {
	setupIntegrationDB(t)
	checkLegacyEmailStartingWithQuote(t)
}

func checkLegacyEmailStartingWithQuote(t *testing.T) {
	t.Helper()
	const email = `"legacy@example.test`
	seedInboundOnlyWithClient(t, "quote-decoy", "legacy@example.test", 0)
	want := seedInboundOnlyWithClient(t, "quote-legacy", email, 0)
	job := NewCheckClientIpJob()
	got, err := job.findInboundBySettingsFallback(email)
	if err != nil || got == nil || got.Id != want.Id {
		t.Errorf("quoted email resolved to %v: %v, want inbound %d", got, err, want.Id)
	}

	const ip = "203.0.113.1"
	now := time.Now().Unix()
	row := seedClientIps(t, email, []model.ClientIpEntry{{IP: ip, Timestamp: now - 1}})
	job.processObserved(map[string]map[string]int64{email: {ip: now}}, false, true)
	var stored model.InboundClientIps
	if err := database.GetDB().First(&stored, row.Id).Error; err != nil {
		t.Fatalf("read original tracking row: %v", err)
	}
	if got := readClientIps(t, email); len(got) != 1 || got[0] != (model.ClientIpEntry{IP: ip, Timestamp: now}) {
		t.Fatalf("unexpected IP data for quoted email: %v", got)
	}
	if _, cached := job.missingInbounds[email]; cached {
		t.Fatal("quoted email was recorded as missing")
	}
}

func TestFindInboundBySettingsFallbackTruncatesLongUTF8Probe(t *testing.T) {
	setupIntegrationDB(t)
	checkLongUTF8Fallback(t)
}

func checkLongUTF8Fallback(t *testing.T) {
	t.Helper()
	prefix := strings.Repeat("x", 63)
	email := prefix + "é@example.test"
	seedInboundOnlyWithClient(t, "utf8-decoy", prefix+"ê@example.test", 0)
	want := seedInboundOnlyWithClient(t, "utf8-match", email, 0)
	queries := 0
	watchInboundSettingsLike(t, func(tx *gorm.DB) {
		queries++
		if len(tx.Statement.Vars) != 1 || tx.Statement.Vars[0] != `%"`+prefix+"%" || tx.RowsAffected != 2 {
			t.Errorf("unexpected bounded probe: %v returned %d rows", tx.Statement.Vars, tx.RowsAffected)
		}
	})
	got, err := NewCheckClientIpJob().findInboundBySettingsFallback(email)
	if err != nil || got == nil || got.Id != want.Id || queries != 1 {
		t.Fatalf("long email got %v after %d queries: %v, want inbound %d", got, queries, err, want.Id)
	}
}

func TestHasLimitIp_ProbesClientRecords(t *testing.T) {
	setupIntegrationDB(t)
	checkLimitIpProbe(t)
}

func checkLimitIpProbe(t *testing.T) {
	t.Helper()
	j := &CheckClientIpJob{}
	db := database.GetDB()

	expect := func(state string, want bool) {
		t.Helper()
		if got := j.hasLimitIp(); got != want {
			t.Fatalf("%s: hasLimitIp = %t, want %t", state, got, want)
		}
	}
	expect("empty clients table", false)

	seedLinkedInboundWithClient(t, "no-limit", "nolimit@example.com", 0)
	expect("only zero limits", false)

	const email = "disabled@example.com"
	if err := db.Model(&model.ClientRecord{}).Create(map[string]any{
		"email": email, "limit_ip": -1, "enable": false,
	}).Error; err != nil {
		t.Fatalf("seed disabled client: %v", err)
	}
	expect("zero and negative limits", false)

	setLimit := func(limit any) {
		t.Helper()
		if err := db.Model(&model.ClientRecord{}).Where("email = ?", email).Update("limit_ip", limit).Error; err != nil {
			t.Fatalf("set limit to %v: %v", limit, err)
		}
	}
	setLimit(nil)
	expect("NULL and zero limits", false)
	setLimit(2)
	expect("positive limit for a disabled, unattached client", true)
	setLimit(0)
	expect("last positive limit removed", false)
	setLimit(2)
	expect("positive limit restored", true)

	if err := database.CloseDB(); err != nil {
		t.Fatal(err)
	}
	expect("database read error after a positive result", false)
}

// The mirror of TestUpdateInboundClientIps_ExcessLiveIpIsStillBanned: with the
// older address on the operator's allowlist nothing may be banned, it must not
// consume the limit, and no fail2ban line may be written for it (#5378).
func TestUpdateInboundClientIps_AllowlistedIpIsNeitherCountedNorBanned(t *testing.T) {
	setupIntegrationDB(t)

	const email = "issue5378-office"
	seedInboundWithClient(t, "inbound-issue5378", email, 1)

	now := time.Now().Unix()
	row := seedClientIps(t, email, []model.ClientIpEntry{
		{IP: "203.0.113.10", Timestamp: now - 60},
	})

	j := NewCheckClientIpJob()
	j.allowlist = parseIpLimitAllowlist("203.0.113.0/24")

	live := []model.ClientIpEntry{
		{IP: "203.0.113.10", Timestamp: now - 5},
		{IP: "192.0.2.9", Timestamp: now},
	}

	inbound, err := j.findInboundBySettingsFallback(email)
	if err != nil {
		t.Fatalf("findInboundBySettingsFallback: %v", err)
	}
	banned, published := j.enforceIpLimitForTest(t, row, inbound, email, 1, live, false)

	if banned {
		t.Fatal("an allowlisted address pushed the client over its limit and something was banned")
	}
	if len(published) != 0 {
		t.Fatalf("published = %v, want none", published)
	}

	persisted := ipSet(readClientIps(t, email))
	for _, ip := range []string{"203.0.113.10", "192.0.2.9"} {
		if _, ok := persisted[ip]; !ok {
			t.Errorf("%s must still be persisted; got %v", ip, persisted)
		}
	}

	if body, err := os.ReadFile(readIpLimitLogPath()); err == nil {
		if contains(string(body), "203.0.113.10") {
			t.Fatalf("an allowlisted address reached the fail2ban log:\n%s", body)
		}
	}
}

// An MTProto client is served by mtg, not Xray: its addresses come from the sidecar
// and must be recorded and limited even while the online-stats API has nothing.
func TestRun_EnforcesIpLimitOnMtprotoClients(t *testing.T) {
	setupIntegrationDB(t)
	t.Setenv("XUI_ENABLE_FAIL2BAN", "true")
	fakeFail2BanClient(t)

	const email = "mtproto-user"
	seedLinkedInboundWithClient(t, "inbound-mtproto", email, 1)

	now := time.Now().Unix()
	j := NewCheckClientIpJob()
	j.mtprotoIPs = func() map[string]map[string]int64 {
		return map[string]map[string]int64{email: {"203.0.113.30": now - 600, "203.0.113.31": now - 5}}
	}
	// The first scan only records; enforcement needs the stored row.
	j.Run()
	j.Run()

	got := ipSet(readClientIps(t, email))
	if _, kept := got["203.0.113.31"]; !kept || len(got) != 1 {
		t.Fatalf("only the newest address stays recorded as live, got %v", got)
	}
	body, err := os.ReadFile(readIpLimitLogPath())
	if err != nil {
		t.Fatalf("read 3xipl.log: %v", err)
	}
	want := "[LIMIT_IP] Email = " + email + " || Disconnecting OLD IP = 203.0.113.30 || Timestamp = "
	if !strings.Contains(string(body), want) || strings.Contains(string(body), "203.0.113.31") {
		t.Fatalf("the oldest address alone must be queued for a ban, 3xipl.log:\n%s", body)
	}
}
