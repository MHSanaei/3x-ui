package job

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// routeExternalInformTo sends every notification to server, whatever public host the URI names.
func routeExternalInformTo(t *testing.T, server *httptest.Server) {
	t.Helper()
	old := externalInformClient
	externalInformClient = &http.Client{
		Timeout: externalInformTimeout,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", server.Listener.Addr().String())
		}},
	}
	t.Cleanup(func() {
		externalInformClient.CloseIdleConnections()
		externalInformClient = old
	})
}

func enableExternalInform(t *testing.T, inform *externalTrafficInform, uri string, intervalSeconds int) {
	t.Helper()
	if err := inform.settingService.SetExternalTrafficInformEnable(true); err != nil {
		t.Fatal(err)
	}
	if err := inform.settingService.SetExternalTrafficInformURI(uri); err != nil {
		t.Fatal(err)
	}
	if intervalSeconds > 0 {
		row := model.Setting{Key: "externalTrafficInformInterval", Value: strconv.Itoa(intervalSeconds)}
		if err := database.GetDB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// informLogLines returns what follows marker in every matching log line, oldest first.
func informLogLines(level, marker string) []string {
	var lines []string
	logs := logger.GetLogs(10240, level)
	for i := len(logs) - 1; i >= 0; i-- {
		if _, text, found := strings.Cut(logs[i], marker); found {
			lines = append(lines, text)
		}
	}
	return lines
}

type informReport struct {
	Clients []xray.ClientTraffic `json:"clientTraffics"`
	Traffic []xray.Traffic       `json:"inboundTraffics"`
}

func TestExternalInformSumsDeltasUntilTheIntervalPasses(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inform := new(externalTrafficInform)
	enableExternalInform(t, inform, "http://192.0.2.1/traffic", 60)
	reports := make(chan informReport, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report informReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
		}
		reports <- report
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	routeExternalInformTo(t, server)

	start := time.Now()
	first, uri := inform.collect(start, nil, []*xray.ClientTraffic{{Email: "x@test", Up: 1}})
	if first == nil || uri != "http://192.0.2.1/traffic" {
		t.Fatalf("the first batch was held back: batch=%v uri=%q", first, uri)
	}
	inform.deliver(first, uri)
	<-reports

	for _, tick := range []struct {
		after   time.Duration
		traffic []*xray.Traffic
		clients []*xray.ClientTraffic
	}{
		{5 * time.Second, []*xray.Traffic{{Tag: "shared", IsInbound: true, Up: 3}}, []*xray.ClientTraffic{{Email: "x@test", Up: 8}}},
		{10 * time.Second, []*xray.Traffic{{Tag: "shared", IsOutbound: true, Down: 4}}, []*xray.ClientTraffic{{Email: "x@test", Up: 6, Down: 2}, {Email: "y@test", Down: 9}}},
		{59 * time.Second, []*xray.Traffic{{Tag: "shared", IsInbound: true, Up: 2}}, nil},
	} {
		if batch, _ := inform.collect(start.Add(tick.after), tick.traffic, tick.clients); batch != nil {
			t.Fatalf("a batch was handed out %s into a 60s interval", tick.after)
		}
	}
	// An idle tick still flushes what the interval collected.
	batch, uri := inform.collect(start.Add(60*time.Second), nil, nil)
	if batch == nil {
		t.Fatal("no batch was due once the interval had passed")
	}
	inform.deliver(batch, uri)
	got := <-reports
	wantClients := []xray.ClientTraffic{{Email: "x@test", Up: 14, Down: 2}, {Email: "y@test", Down: 9}}
	wantTraffic := []xray.Traffic{{Tag: "shared", IsOutbound: true, Down: 4}, {Tag: "shared", IsInbound: true, Up: 5}}
	if len(got.Clients) != 2 || got.Clients[0] != wantClients[0] || got.Clients[1] != wantClients[1] {
		t.Errorf("client deltas = %+v, want %+v", got.Clients, wantClients)
	}
	if len(got.Traffic) != 2 || got.Traffic[0] != wantTraffic[0] || got.Traffic[1] != wantTraffic[1] {
		t.Errorf("tag deltas = %+v, want %+v", got.Traffic, wantTraffic)
	}
	if len(reports) != 0 {
		t.Errorf("%d extra reports were sent", len(reports))
	}
}

func TestExternalInformKeepsPaceWithTheAccountingPoll(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inform := new(externalTrafficInform)
	enableExternalInform(t, inform, "http://192.0.2.1/traffic", 0)
	// The poll fires on whole seconds, each time a few milliseconds late by a different amount.
	base := time.Date(2026, 11, 29, 13, 38, 0, 0, time.UTC)
	for i, lateness := range []time.Duration{12 * time.Millisecond, 9 * time.Millisecond, 4 * time.Millisecond, 30 * time.Millisecond} {
		tick := base.Add(time.Duration(i)*5*time.Second + lateness)
		if batch, _ := inform.collect(tick, nil, []*xray.ClientTraffic{{Email: "x@test", Up: 1}}); batch == nil {
			t.Fatalf("poll %d at +%s was held back: the default interval must send on every poll", i+1, tick.Sub(base))
		}
	}
}

func TestExternalInformSendsAFailedBatchOnlyOnce(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	inform := new(externalTrafficInform)
	enableExternalInform(t, inform, "http://192.0.2.1/traffic?token=synthetic-secret", 0)
	var bodies []string
	var healthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	routeExternalInformTo(t, server)
	const failed, resumed = "External traffic notification was not delivered: ", "External traffic notifications resumed after "
	failuresBefore, resumesBefore := len(informLogLines("WARNING", failed)), len(informLogLines("INFO", resumed))

	now := time.Now()
	for i, email := range []string{"first@test", "second@test", "third@test", "fourth@test"} {
		healthy.Store(i == 3)
		batch, uri := inform.collect(now.Add(time.Duration(i)*5*time.Second), nil, []*xray.ClientTraffic{{Email: email, Up: 1}})
		if batch == nil {
			t.Fatalf("batch %d was not due at the default 5s interval", i+1)
		}
		inform.deliver(batch, uri)
	}
	if len(bodies) != 4 {
		t.Fatalf("the receiver saw %d requests for 4 batches, want one each", len(bodies))
	}
	for i, email := range []string{"first@test", "second@test", "third@test", "fourth@test"} {
		var report informReport
		if err := json.Unmarshal([]byte(bodies[i]), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Clients) != 1 || report.Clients[0].Email != email || report.Clients[0].Up != 1 {
			t.Errorf("request %d carried %s, want only %s: a refused batch must not be sent again", i+1, bodies[i], email)
		}
	}
	failures := informLogLines("WARNING", failed)[failuresBefore:]
	if len(failures) != 1 || failures[0] != "the receiver answered HTTP 503" {
		t.Errorf("failure warnings = %q, want one naming HTTP 503", failures)
	}
	resumes := informLogLines("INFO", resumed)[resumesBefore:]
	if len(resumes) != 1 || resumes[0] != "3 undelivered batch(es)" {
		t.Errorf("recovery lines = %q, want one counting 3 undelivered batches", resumes)
	}
}

func TestXrayTrafficSkipsInvalidExternalInformWithoutLosingCommittedDeltas(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	db := database.GetDB()
	client := xray.ClientTraffic{Email: "legacy-inform@example.test", Enable: true}
	if err := db.Create(&client).Error; err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	oldClient := externalInformClient
	externalInformClient = &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, net.ErrClosed
	}}}
	t.Cleanup(func() { externalInformClient = oldClient })

	job := NewXrayTrafficJob()
	const skipped = "Skipping external traffic notification: "
	before := len(informLogLines("WARNING", skipped))
	run := func(enabled bool, uri, sampleID string) {
		t.Helper()
		if err := job.settingService.SetExternalTrafficInformEnable(enabled); err != nil {
			t.Fatal(err)
		}
		if err := job.settingService.SetExternalTrafficInformURI(uri); err != nil {
			t.Fatal(err)
		}
		job.pending = &xrayTrafficSample{generation: database.ConnectionGeneration(), id: sampleID, clients: []*xray.ClientTraffic{{Email: client.Email, Up: 11, Down: 7}}}
		job.Run()
	}
	run(true, "https://user:synthetic-secret@example.test:bad/traffic", "malformed")
	run(true, "https://user:synthetic-secret@example.test:bad/traffic", "malformed-again")
	run(true, " \t ", "whitespace")
	run(true, "", "empty")
	run(false, "", "disabled")
	run(true, "", "empty-again")
	want := []string{
		"ExternalTrafficInformURI is not a valid http(s) URL",
		"ExternalTrafficInformURI is empty",
		"ExternalTrafficInformURI is empty",
	}
	got := informLogLines("WARNING", skipped)[before:]
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("skip warnings = %q, want one per problem and one more after re-enabling: %q", got, want)
	}
	for _, line := range logger.GetLogs(10240, "WARNING") {
		if strings.Contains(line, "synthetic-secret") {
			t.Errorf("a warning disclosed the URI's credential: %s", line)
		}
	}
	if got := dials.Load(); got != 0 {
		t.Errorf("invalid configurations caused %d network dials, want 0", got)
	}
	if err := db.First(&client, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	if client.Up != 66 || client.Down != 42 || client.LastOnline <= 0 {
		t.Errorf("stored counters and activity = (%d, %d, %d), want (66, 42, positive last online)", client.Up, client.Down, client.LastOnline)
	}
}

func TestExternalInformRefusesAPrivateDestinationAtDialTime(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	inform := new(externalTrafficInform)
	enableExternalInform(t, inform, "http://"+listener.Addr().String()+"/traffic", 0)
	const failed = "External traffic notification was not delivered: "
	before := len(informLogLines("WARNING", failed))

	batch, uri := inform.collect(time.Now(), nil, []*xray.ClientTraffic{{Email: "x@test", Up: 1}})
	if batch == nil {
		t.Fatal("a well-formed URI must reach the dial-time check")
	}
	inform.deliver(batch, uri)
	reasons := informLogLines("WARNING", failed)[before:]
	if len(reasons) != 1 || !strings.Contains(reasons[0], "127.0.0.1") || strings.Contains(reasons[0], "/traffic") {
		t.Errorf("failure warnings = %q, want one naming the blocked address and not the URI", reasons)
	}
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond))
	if conn, err := listener.Accept(); err == nil {
		_ = conn.Close()
		t.Fatal("the notification dialed a loopback listener")
	}
}

func TestXrayTrafficRunDoesNotWaitForAStalledReceiver(t *testing.T) {
	dbtest.InitDB(t, filepath.Join(t.TempDir(), "x-ui.db"))
	release := make(chan struct{})
	reached := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	routeExternalInformTo(t, server)

	job := NewXrayTrafficJob()
	enableExternalInform(t, &job.externalInform, "http://192.0.2.1/traffic", 0)
	job.pending = &xrayTrafficSample{generation: database.ConnectionGeneration(), id: "stalled", clients: []*xray.ClientTraffic{{Email: "x@test", Up: 1}}}
	started := time.Now()
	job.Run()
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("the accounting tick took %s while the receiver stalled", elapsed)
	}
	select {
	case <-reached:
	case <-time.After(2 * time.Second):
		t.Fatal("the report never left the panel")
	}
	const failed = "External traffic notification was not delivered: "
	before := len(informLogLines("WARNING", failed))
	deadline := time.Now().Add(externalInformTimeout + 2*time.Second)
	for len(informLogLines("WARNING", failed)) == before {
		if time.Now().After(deadline) {
			t.Fatalf("a stalled receiver was not given up on within %s", externalInformTimeout)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
