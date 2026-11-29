package job

import (
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/valyala/fasthttp"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/dbtest"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

func stallingListener(t *testing.T) (addr string, release func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				<-done
				_ = c.Close()
			}(conn)
			go func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }(conn)
		}
	}()
	return ln.Addr().String(), func() {
		_ = ln.Close()
		<-done
	}
}

func TestExternalInformClient_StalledReceiverTimesOut(t *testing.T) {
	addr, release := stallingListener(t)
	defer release()

	request := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(request)
	request.Header.SetMethod("POST")
	request.Header.SetContentType("application/json; charset=UTF-8")
	request.SetBody([]byte(`{"clientTraffics":[],"inboundTraffics":[]}`))
	request.SetRequestURI("http://" + addr + "/inform")
	request.Header.SetConnectionClose()

	response := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(response)

	start := time.Now()
	err := externalInformClient.DoTimeout(request, response, externalInformTimeout)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("a receiver that never answers must produce an error, not a completed request")
	}
	if !errors.Is(err, fasthttp.ErrTimeout) {
		t.Errorf("want a timeout error, got %v", err)
	}
	if elapsed > externalInformTimeout+2*time.Second {
		t.Errorf("call took %v, must be bounded by %v", elapsed, externalInformTimeout)
	}
}

func TestExternalInformClient_HasDeadlines(t *testing.T) {
	if externalInformClient.ReadTimeout <= 0 || externalInformClient.WriteTimeout <= 0 {
		t.Fatal("the traffic-notify client must carry read and write deadlines")
	}
	if externalInformTimeout >= 5*time.Second {
		t.Errorf("the call budget (%v) must stay under the 5s traffic poll cadence", externalInformTimeout)
	}
}

func TestInformSkippedWhenNothingToReport(t *testing.T) {
	j := &XrayTrafficJob{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		j.informTrafficToExternalAPI(nil, nil)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("an empty payload must return before touching settings or the network")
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
	externalInformClient = &fasthttp.Client{Dial: func(string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("unexpected notification dial")
	}}
	t.Cleanup(func() { externalInformClient = oldClient })

	job := NewXrayTrafficJob()
	const warning = "Skipping external traffic notification: "
	skipWarnings := func() []string {
		var reasons []string
		for _, line := range logger.GetLogs(10240, "WARNING") {
			if _, reason, found := strings.Cut(line, warning); found {
				reasons = append(reasons, reason)
			}
		}
		return reasons
	}
	countWarnings := func() int { return len(skipWarnings()) }
	before := countWarnings()
	run := func(enabled bool, uri, sampleID string) {
		t.Helper()
		if err := job.settingService.SetExternalTrafficInformEnable(enabled); err != nil {
			t.Fatal(err)
		}
		if err := job.settingService.SetExternalTrafficInformURI(uri); err != nil {
			t.Fatal(err)
		}
		job.pending = &xrayTrafficSample{id: sampleID, clients: []*xray.ClientTraffic{{Email: client.Email, Up: 11, Down: 7}}}
		job.Run()
	}
	run(true, "https://user:synthetic-secret@example.test:bad/traffic", "malformed")
	run(true, " \t ", "whitespace")
	run(true, "", "empty")
	if got := countWarnings() - before; got != 1 {
		t.Errorf("warnings during one invalid episode = %d, want 1", got)
	}

	run(false, "", "disabled")
	run(true, "http://127.0.0.1/traffic", "blocked")
	if got := countWarnings() - before; got != 2 {
		t.Errorf("warnings across two invalid episodes = %d, want 2", got)
	}
	// GetLogs returns newest first: a rejected destination must say why it was rejected.
	if reasons := skipWarnings(); len(reasons) == 0 || reasons[0] != "blocked private/internal address 127.0.0.1" {
		t.Errorf("blocked destination warning = %q, want the private-address reason", reasons)
	}
	for _, line := range logger.GetLogs(32, "WARNING") {
		if strings.Contains(line, "ExternalTrafficInformURI") && strings.Contains(line, "synthetic-secret") {
			t.Error("external inform diagnostic disclosed the synthetic credential")
		}
	}
	if got := dials.Load(); got != 0 {
		t.Errorf("invalid configurations caused %d network dials, want 0", got)
	}
	if err := db.First(&client, client.Id).Error; err != nil {
		t.Fatal(err)
	}
	if client.Up != 55 || client.Down != 35 || client.LastOnline <= 0 {
		t.Errorf("stored counters and activity = (%d, %d, %d), want (55, 35, positive last online)", client.Up, client.Down, client.LastOnline)
	}
}
