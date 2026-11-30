package service

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestInitializeAbuseStatsKeepsHistoryAndSkipsDisabledLogLines(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	db, err := openAbuseDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO abuse_events
		(id,ts,email,source_ip,target_hash,target_addr,network,port,blocked)
		VALUES ('existing',?,?,?,?,?,?,?,0)`, now.Unix(), "alice", "203.0.113.10", "hash", "existing.example", "tcp", 443); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO abuse_traffic_samples(ts,email,up,down,seconds) VALUES (?,?,?,?,5)`, now.Unix(), "alice", 100, 200); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "access.log")
	prefix := strings.Repeat("x", 128) + "\n"
	if err := os.WriteFile(path, []byte(prefix), 0600); err != nil {
		t.Fatal(err)
	}
	if err := initializeAbuseStatsAt(db, path); err != nil {
		t.Fatal(err)
	}
	stamp := now.Local().Format("2006/01/02 15:04:05.000000")
	disabledLine := stamp + " from tcp:203.0.113.11:50001 accepted tcp:disabled.example:443 [in -> direct] email: alice\n"
	if err := os.WriteFile(path, []byte(prefix+disabledLine), 0600); err != nil {
		t.Fatal(err)
	}
	if err := initializeAbuseStatsAt(db, path); err != nil {
		t.Fatal(err)
	}
	enabledLine := stamp + " from tcp:203.0.113.12:50002 accepted tcp:enabled.example:443 [in -> direct] email: alice\n"
	if err := os.WriteFile(path, []byte(prefix+disabledLine+enabledLine), 0600); err != nil {
		t.Fatal(err)
	}
	if err := collectCurrentAbuseFile(db, path, now); err != nil {
		t.Fatal(err)
	}
	var events, samples int
	if err := db.QueryRow(`SELECT COUNT(*) FROM abuse_events`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM abuse_traffic_samples`).Scan(&samples); err != nil {
		t.Fatal(err)
	}
	if events != 2 || samples != 1 {
		t.Fatalf("history lost or disabled lines replayed: events=%d samples=%d", events, samples)
	}
}

func TestAbuseAccessEventExtractsAccountAndBlockedTarget(t *testing.T) {
	now := time.Now()
	line := now.Local().Format("2006/01/02 15:04:05.000000") +
		" from tcp:203.0.113.12:54321 accepted tcp:example.org:443 [in -> blocked] email: member1"
	_, _, email, source, targetHash, targetAddr, network, port, blocked, ok := accessEvent(line, now)
	if !ok || email != "member1" || source != "203.0.113.12" || targetHash != hashText("example.org") || targetAddr != "example.org" || network != "tcp" || port != 443 || blocked != 1 {
		t.Fatalf("unexpected access event: ok=%v email=%q source=%q target=%q network=%q port=%d blocked=%d", ok, email, source, targetAddr, network, port, blocked)
	}
}

func TestAbuseScanLeavesPartialLineForNextPoll(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE abuse_events (
		id TEXT PRIMARY KEY, ts INTEGER, email TEXT, source_ip TEXT,
		target_hash TEXT, target_addr TEXT, network TEXT, port INTEGER, blocked INTEGER)`); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	line := now.Local().Format("2006/01/02 15:04:05.000000") +
		" from tcp:203.0.113.12:54321 accepted tcp:example.org:443 [in -> direct] email: member1"
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	consumed, err := scanAbuseLines(strings.NewReader(line+"\n"+line[:20]), tx, now)
	if err != nil {
		t.Fatal(err)
	}
	if consumed != int64(len(line)+1) {
		t.Fatalf("consumed %d bytes, want %d", consumed, len(line)+1)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM abuse_events`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("got %d complete events, err=%v", count, err)
	}
}

func TestAbuseBandwidthWindows(t *testing.T) {
	for _, period := range []string{"5m", "15m", "30m", "1h", "1d", "1w", "1mo"} {
		window, bucket, err := abuseBandwidthWindow(period)
		if err != nil || window <= 0 || bucket <= 0 || int64(window.Seconds())/bucket > 2500 {
			t.Fatalf("invalid period %s: window=%s bucket=%d err=%v", period, window, bucket, err)
		}
	}
	if _, _, err := abuseBandwidthWindow("2mo"); err == nil {
		t.Fatal("unsupported period accepted")
	}
}

func TestAbuseDBAddsTargetAddressToExistingEvents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XUI_DB_FOLDER", dir)
	legacy, err := sql.Open("sqlite3", filepath.Join(dir, "abuse-stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE abuse_events (
		id TEXT PRIMARY KEY, ts INTEGER NOT NULL, email TEXT NOT NULL,
		source_ip TEXT NOT NULL, target_hash TEXT NOT NULL,
		network TEXT NOT NULL, port INTEGER NOT NULL, blocked INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := openAbuseDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO abuse_events
		(id,ts,email,source_ip,target_hash,target_addr,network,port,blocked)
		VALUES ('1',1,'alice','203.0.113.10','hash','example.org','tcp',443,0)`); err != nil {
		t.Fatalf("migrated schema cannot store target: %v", err)
	}
}

func TestAbuseBandwidthAggregatesSelectedUsersAndBuckets(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE abuse_traffic_samples (
		ts INTEGER, email TEXT, up INTEGER, down INTEGER, seconds INTEGER)`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	start := (now.Unix()/5)*5 - 10
	for _, row := range []struct {
		ts       int64
		email    string
		up, down int64
	}{
		{start, "alice", 100000, 200000},
		{start + 1, "alice", 50000, 100000},
		{start, "bob", 0, 250000},
		{start, "charlie", 0, 999999},
	} {
		if _, err := db.Exec(`INSERT INTO abuse_traffic_samples VALUES (?,?,?,?,5)`, row.ts, row.email, row.up, row.down); err != nil {
			t.Fatal(err)
		}
	}
	points, err := queryAbuseBandwidth(db, []string{"alice", "bob"}, "5m", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != 2 || points[0].Email != "alice" || points[1].Email != "bob" {
		t.Fatalf("selected accounts mixed: %+v", points)
	}
	if points[0].UpMbps != 0.12 || points[0].DownMbps != 0.24 || points[1].DownMbps != 0.4 {
		t.Fatalf("incorrect per-user Mbps: %+v", points)
	}
	if _, err := queryAbuseBandwidth(db, []string{"alice"}, "1mo", now); err != nil {
		t.Fatal(err)
	}
}

func TestAbuseTargetsSplitAllowedAndBlockedWithIndependentLimits(t *testing.T) {
	t.Setenv("XUI_DB_FOLDER", t.TempDir())
	db, err := openAbuseDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().Unix()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for index, event := range []struct {
		address string
		blocked int
	}{
		{"mixed.example", 0}, {"mixed.example", 0}, {"mixed.example", 1},
	} {
		if _, err := tx.Exec(`INSERT INTO abuse_events
			(id,ts,email,source_ip,target_hash,target_addr,network,port,blocked)
			VALUES (?,?,?,?,?,?,?,?,?)`, fmt.Sprintf("mixed-%d", index), now, "alice",
			"203.0.113.10", "hash", event.address, "tcp", 443, event.blocked); err != nil {
			t.Fatal(err)
		}
	}
	for index := range 105 {
		address := fmt.Sprintf("blocked-%03d.example", index)
		if _, err := tx.Exec(`INSERT INTO abuse_events
			(id,ts,email,source_ip,target_hash,target_addr,network,port,blocked)
			VALUES (?,?,?,?,?,?,?,?,1)`, address, now-1, "alice", "203.0.113.10",
			"hash", address, "tcp", 443); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	allowed, err := queryAbuseTargetsByStatus(db, "alice", now-60, 0)
	if err != nil {
		t.Fatal(err)
	}
	blocked, err := queryAbuseTargetsByStatus(db, "alice", now-60, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(allowed) != 1 || allowed[0].Address != "mixed.example" || allowed[0].Connections != 2 || allowed[0].Blocked != 0 {
		t.Fatalf("unexpected allowed targets: %+v", allowed)
	}
	if len(blocked) != 100 || blocked[0].Address != "mixed.example" || blocked[0].Blocked != 1 {
		t.Fatalf("unexpected blocked targets: %+v", blocked)
	}
}
