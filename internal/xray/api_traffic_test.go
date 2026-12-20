package xray

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	statsService "github.com/xtls/xray-core/app/stats/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeStatsServer serves a scripted sequence of QueryStats responses, one per
// call, so the delta bookkeeping in GetTraffic can be driven exactly.
type fakeStatsServer struct {
	statsService.UnimplementedStatsServiceServer
	rounds [][]*statsService.Stat
	calls  map[string]int
	fail   map[string]error
	failOn map[string]int
}

// QueryStats answers each pattern from its own round counter and, like the core, matches
// the pattern anywhere in the name.
func (f *fakeStatsServer) QueryStats(_ context.Context, req *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	if err := f.fail[req.Pattern]; err != nil {
		return nil, err
	}
	round := f.calls[req.Pattern]
	f.calls[req.Pattern]++
	if failedRound, ok := f.failOn[req.Pattern]; ok && round == failedRound {
		return nil, status.Error(codes.Unavailable, "one traffic family was unavailable")
	}
	if round >= len(f.rounds) {
		round = len(f.rounds) - 1
	}
	var matched []*statsService.Stat
	for _, s := range f.rounds[round] {
		if strings.Contains(s.Name, req.Pattern) {
			matched = append(matched, s)
		}
	}
	return &statsService.QueryStatsResponse{Stat: matched}, nil
}

func stat(name string, value int64) *statsService.Stat {
	return &statsService.Stat{Name: name, Value: value}
}

// startFakeStats runs the scripted stats service and returns an XrayAPI wired
// to it.
func startFakeStats(t *testing.T, rounds [][]*statsService.Stat) *XrayAPI {
	t.Helper()
	return startFakeStatsServer(t, &fakeStatsServer{rounds: rounds})
}

func startFakeStatsServer(t *testing.T, fake *fakeStatsServer) *XrayAPI {
	t.Helper()
	fake.calls = map[string]int{}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	api := &XrayAPI{}
	if err := api.Init(lis.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatalf("api init: %v", err)
	}
	t.Cleanup(api.Close)
	return api
}

func clientTrafficByEmail(t *testing.T, traffics []*ClientTraffic) map[string]*ClientTraffic {
	t.Helper()
	byEmail := make(map[string]*ClientTraffic, len(traffics))
	for _, ct := range traffics {
		byEmail[ct.Email] = ct
	}
	return byEmail
}

// TestGetTrafficFirstPollIsBaselineOnly pins the one case the skip protects:
// the panel may attach to counters that already hold traffic it cannot
// attribute, so the first poll of a client only records baselines.
func TestGetTrafficFirstPollIsBaselineOnly(t *testing.T) {
	api := startFakeStats(t, [][]*statsService.Stat{
		{stat("user>>>alice>>>traffic>>>uplink", 5000)},
	})

	_, clients, err := api.GetTraffic()
	if err != nil {
		t.Fatalf("GetTraffic: %v", err)
	}
	if len(clients) != 0 {
		t.Fatalf("first poll reported %+v, want no traffic (baseline only)", clients[0])
	}
	if got := api.StatsLastValues["user>>>alice>>>traffic>>>uplink"]; got != 5000 {
		t.Fatalf("baseline = %d, want 5000", got)
	}
}

// TestGetTrafficCountsNewStatFromZero is the regression for a new client's
// traffic being dropped: xray creates a counter on first use, so a name that
// appears after the baseline poll starts at zero and every byte in it is new.
func TestGetTrafficCountsNewStatFromZero(t *testing.T) {
	api := startFakeStats(t, [][]*statsService.Stat{
		{stat("user>>>alice>>>traffic>>>uplink", 100)},
		{
			stat("user>>>alice>>>traffic>>>uplink", 180),
			stat("user>>>bob>>>traffic>>>uplink", 4096),
			stat("user>>>bob>>>traffic>>>downlink", 8192),
		},
	})

	if _, _, err := api.GetTraffic(); err != nil {
		t.Fatalf("GetTraffic (baseline): %v", err)
	}
	_, clients, err := api.GetTraffic()
	if err != nil {
		t.Fatalf("GetTraffic: %v", err)
	}

	byEmail := clientTrafficByEmail(t, clients)
	bob, ok := byEmail["bob"]
	if !ok {
		t.Fatal("a client whose counter appeared after the baseline poll reported no traffic")
	}
	if bob.Up != 4096 || bob.Down != 8192 {
		t.Fatalf("bob = up %d / down %d, want 4096 / 8192", bob.Up, bob.Down)
	}
	alice, ok := byEmail["alice"]
	if !ok {
		t.Fatal("alice reported no traffic")
	}
	if alice.Up != 80 {
		t.Fatalf("alice up = %d, want the delta 80", alice.Up)
	}
}

// TestGetTrafficCountsAfterCounterReset covers a core restart: the counters
// start over at zero, so a value below the recorded baseline is all new
// traffic rather than something to drop.
func TestGetTrafficCountsAfterCounterReset(t *testing.T) {
	api := startFakeStats(t, [][]*statsService.Stat{
		{stat("user>>>alice>>>traffic>>>uplink", 100)},
		{stat("user>>>alice>>>traffic>>>uplink", 900)},
		{stat("user>>>alice>>>traffic>>>uplink", 250)},
	})

	if _, _, err := api.GetTraffic(); err != nil {
		t.Fatalf("GetTraffic (baseline): %v", err)
	}
	if _, _, err := api.GetTraffic(); err != nil {
		t.Fatalf("GetTraffic (delta): %v", err)
	}
	_, clients, err := api.GetTraffic()
	if err != nil {
		t.Fatalf("GetTraffic (after reset): %v", err)
	}

	alice, ok := clientTrafficByEmail(t, clients)["alice"]
	if !ok {
		t.Fatal("traffic after a counter reset was dropped entirely")
	}
	if alice.Up != 250 {
		t.Fatalf("alice up = %d, want 250 counted from zero", alice.Up)
	}
}

// TestGetTrafficSkipsAPIInboundAndPrunes checks the tag-level parsing: the api
// inbound is the panel's own gRPC channel and is never a user-facing inbound,
// and baselines for vanished stats are dropped once they outgrow the live set.
func TestGetTrafficSkipsAPIInboundAndPrunes(t *testing.T) {
	api := startFakeStats(t, [][]*statsService.Stat{
		{
			stat("inbound>>>api>>>traffic>>>uplink", 10),
			stat("inbound>>>in-443>>>traffic>>>uplink", 10),
			stat("inbound>>>gone-1>>>traffic>>>uplink", 10),
			stat("inbound>>>gone-2>>>traffic>>>uplink", 10),
			stat("inbound>>>gone-3>>>traffic>>>uplink", 10),
			stat("inbound>>>gone-4>>>traffic>>>uplink", 10),
			stat("inbound>>>gone-5>>>traffic>>>uplink", 10),
		},
		{
			stat("inbound>>>api>>>traffic>>>uplink", 99),
			stat("inbound>>>in-443>>>traffic>>>uplink", 60),
			stat("inbound>>>in-443>>>traffic>>>downlink", 70),
		},
	})

	if _, _, err := api.GetTraffic(); err != nil {
		t.Fatalf("GetTraffic (baseline): %v", err)
	}
	tags, _, err := api.GetTraffic()
	if err != nil {
		t.Fatalf("GetTraffic: %v", err)
	}

	if len(tags) != 1 {
		t.Fatalf("got %d tag traffics, want only the non-api inbound: %+v", len(tags), tags)
	}
	if tags[0].Tag != "in-443" || !tags[0].IsInbound || tags[0].IsOutbound {
		t.Fatalf("tag traffic = %+v, want inbound in-443", tags[0])
	}
	if tags[0].Up != 50 || tags[0].Down != 70 {
		t.Fatalf("in-443 = up %d / down %d, want 50 / 70", tags[0].Up, tags[0].Down)
	}
	if _, stale := api.StatsLastValues["inbound>>>gone-1>>>traffic>>>uplink"]; stale {
		t.Fatal("baselines for stats that no longer exist were not pruned")
	}
}

// Outbound counters are named after subscription tags a third party chooses; however
// large that family's reply grows, the clients' counters must still be counted.
func TestGetTrafficCountsClientsPastAnOversizedOutboundFamily(t *testing.T) {
	huge := stat("outbound>>>"+strings.Repeat("x", 5<<20)+">>>traffic>>>uplink", 1)
	rounds := [][]*statsService.Stat{
		{stat("user>>>alice>>>traffic>>>uplink", 100), huge},
		{stat("user>>>alice>>>traffic>>>uplink", 400), huge},
	}
	for name, fake := range map[string]*fakeStatsServer{
		"reply over gRPC's default limit": {rounds: rounds},
		"family that fails":               {rounds: rounds, fail: map[string]error{"outbound>>>": status.Error(codes.ResourceExhausted, "too large")}},
	} {
		api := startFakeStatsServer(t, fake)
		if _, _, err := api.GetTraffic(); err != nil {
			t.Fatalf("%s: GetTraffic (baseline): %v", name, err)
		}
		_, clients, err := api.GetTraffic()
		if err != nil {
			t.Fatalf("%s: GetTraffic: %v", name, err)
		}
		if alice := clientTrafficByEmail(t, clients)["alice"]; alice == nil || alice.Up != 300 {
			t.Fatalf("%s: alice = %+v, want 300 bytes up", name, alice)
		}
	}
}

func TestGetCompleteTrafficRetriesAPartialSampleWithoutLosingDeltas(t *testing.T) {
	const inbound = "inbound>>>source>>>traffic>>>uplink"
	const client = "user>>>alice>>>traffic>>>uplink"
	api := startFakeStatsServer(t, &fakeStatsServer{
		rounds: [][]*statsService.Stat{
			{stat(inbound, 10), stat(client, 100)},
			{stat(inbound, 20), stat(client, 150)},
			{stat(inbound, 50), stat(client, 200)},
		},
		failOn: map[string]int{"inbound>>>": 1},
	})
	if _, _, err := api.GetTraffic(); err != nil {
		t.Fatal(err)
	}
	tags, clients, err := api.GetCompleteTraffic(t.Context(), nil)
	if err == nil || !strings.Contains(err.Error(), "inbound>>>:") || len(tags) != 0 || len(clients) != 0 {
		t.Fatalf("partial sample = %v, %v, %v, want a failed inbound family", tags, clients, err)
	}
	coreChanged := errors.New("core changed")
	if _, _, err := api.GetCompleteTraffic(t.Context(), func(context.Context) error { return coreChanged }); !errors.Is(err, coreChanged) {
		t.Fatalf("confirmation = %v, want the core change", err)
	}
	tags, clients, err = api.GetCompleteTraffic(t.Context(), nil)
	if err != nil || len(tags) != 1 || tags[0].Tag != "source" || tags[0].Up != 40 {
		t.Fatalf("retry inbound deltas = %v, %v, want 40 bytes on source", tags, err)
	}
	if len(clients) != 1 || clients[0].Email != "alice" || clients[0].Up != 100 {
		t.Fatalf("retry client deltas = %v, want 100 bytes for alice", clients)
	}
}

func TestGetTrafficWithCoverageDistinguishesPartialAndBaseline(t *testing.T) {
	t.Run("untracked baseline pass is not complete until subsequent delta pass", func(t *testing.T) {
		api := startFakeStats(t, [][]*statsService.Stat{
			{stat("user>>>alice>>>traffic>>>uplink", 500), stat("inbound>>>in-1>>>traffic>>>uplink", 500)},
			{stat("user>>>alice>>>traffic>>>uplink", 500), stat("inbound>>>in-1>>>traffic>>>uplink", 500)},
		})
		_, _, cov1, err := api.GetTrafficWithCoverage()
		if err != nil || cov1.Users || cov1.Inbounds || cov1.Complete() {
			t.Fatalf("baseline poll coverage = %+v, err=%v, want incomplete", cov1, err)
		}
		_, _, cov2, err := api.GetTrafficWithCoverage()
		if err != nil || !cov2.Users || !cov2.Inbounds || !cov2.Complete() {
			t.Fatalf("post-baseline poll coverage = %+v, err=%v, want complete", cov2, err)
		}
	})

	t.Run("mixed baseline after failed user family stays incomplete until both families produce deltas", func(t *testing.T) {
		api := startFakeStatsServer(t, &fakeStatsServer{
			rounds: [][]*statsService.Stat{
				{stat("user>>>alice>>>traffic>>>uplink", 100), stat("inbound>>>in-1>>>traffic>>>uplink", 100)},
				{stat("user>>>alice>>>traffic>>>uplink", 200), stat("inbound>>>in-1>>>traffic>>>uplink", 200)},
			},
			failOn: map[string]int{"user>>>": 0},
		})
		_, _, cov1, err := api.GetTrafficWithCoverage()
		if err != nil || cov1.Complete() {
			t.Fatalf("round 1 coverage = %+v, err=%v, want incomplete", cov1, err)
		}
		// Round 2 baselines user>>> while inbound>>> produces deltas, so coverage is still incomplete.
		_, _, cov2, err := api.GetTrafficWithCoverage()
		if err != nil || cov2.Users || !cov2.Inbounds || cov2.Complete() {
			t.Fatalf("round 2 coverage = %+v, err=%v, want Users=false Inbounds=true", cov2, err)
		}
		_, _, cov3, err := api.GetTrafficWithCoverage()
		if err != nil || !cov3.Complete() {
			t.Fatalf("round 3 coverage = %+v, err=%v, want complete", cov3, err)
		}
	})

	t.Run("managed process distinguishes quiet complete, outbound-only failure, and missing local families", func(t *testing.T) {
		cases := []struct {
			name     string
			fail     map[string]error
			wantUser bool
			wantInb  bool
		}{
			{"quiet complete", nil, true, true},
			{"outbound-only failure", map[string]error{"outbound>>>": status.Error(codes.ResourceExhausted, "too large")}, true, true},
			{"user failure", map[string]error{"user>>>": status.Error(codes.Unavailable, "down")}, false, true},
			{"inbound failure", map[string]error{"inbound>>>": status.Error(codes.Unavailable, "down")}, true, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				api := startFakeStatsServer(t, &fakeStatsServer{
					rounds: [][]*statsService.Stat{{}},
					fail:   tc.fail,
				})
				api.ResetTrafficForManagedProcess()
				_, _, cov, err := api.GetTrafficWithCoverage()
				if err != nil {
					t.Fatalf("GetTrafficWithCoverage: %v", err)
				}
				if cov.Users != tc.wantUser || cov.Inbounds != tc.wantInb || cov.Complete() != (tc.wantUser && tc.wantInb) {
					t.Fatalf("coverage = %+v, want Users=%t Inbounds=%t", cov, tc.wantUser, tc.wantInb)
				}
			})
		}
	})
}

// Zero-delta counters must be omitted without losing baselines, pruning, mixed deltas, or coverage (#7536).
func TestGetTrafficOmitsZeroDeltaEntriesWhilePreservingBaselinesPruningAndCoverage(t *testing.T) {
	api := startFakeStats(t, [][]*statsService.Stat{
		{
			stat("user>>>idle@x>>>traffic>>>uplink", 100),
			stat("user>>>idle@x>>>traffic>>>downlink", 200),
			stat("user>>>mixed@x>>>traffic>>>uplink", 300),
			stat("user>>>mixed@x>>>traffic>>>downlink", 400),
			stat("user>>>gone-1>>>traffic>>>uplink", 10),
			stat("user>>>gone-2>>>traffic>>>uplink", 10),
			stat("user>>>gone-3>>>traffic>>>uplink", 10),
			stat("user>>>gone-4>>>traffic>>>uplink", 10),
			stat("user>>>gone-5>>>traffic>>>uplink", 10),
			stat("user>>>gone-6>>>traffic>>>uplink", 10),
			stat("user>>>gone-7>>>traffic>>>uplink", 10),
			stat("user>>>gone-8>>>traffic>>>uplink", 10),
			stat("user>>>gone-9>>>traffic>>>uplink", 10),
			stat("inbound>>>quiet-in>>>traffic>>>uplink", 50),
			stat("inbound>>>quiet-in>>>traffic>>>downlink", 60),
			stat("outbound>>>quiet-out>>>traffic>>>uplink", 70),
		},
		// Round 2: all live counters unchanged (zero delta), vanished gone-* stats removed.
		{
			stat("user>>>idle@x>>>traffic>>>uplink", 100),
			stat("user>>>idle@x>>>traffic>>>downlink", 200),
			stat("user>>>mixed@x>>>traffic>>>uplink", 300),
			stat("user>>>mixed@x>>>traffic>>>downlink", 400),
			stat("inbound>>>quiet-in>>>traffic>>>uplink", 50),
			stat("inbound>>>quiet-in>>>traffic>>>downlink", 60),
			stat("outbound>>>quiet-out>>>traffic>>>uplink", 70),
		},
		// Round 3: mixed@x moves only downlink (+2048); idle@x and quiet-in/out stay unchanged.
		{
			stat("user>>>idle@x>>>traffic>>>uplink", 100),
			stat("user>>>idle@x>>>traffic>>>downlink", 200),
			stat("user>>>mixed@x>>>traffic>>>uplink", 300),
			stat("user>>>mixed@x>>>traffic>>>downlink", 2448),
			stat("inbound>>>quiet-in>>>traffic>>>uplink", 50),
			stat("inbound>>>quiet-in>>>traffic>>>downlink", 60),
			stat("outbound>>>quiet-out>>>traffic>>>uplink", 70),
		},
	})

	if _, _, _, err := api.GetTrafficWithCoverage(); err != nil {
		t.Fatalf("baseline poll: %v", err)
	}

	tags, clients, cov, err := api.GetTrafficWithCoverage()
	if err != nil {
		t.Fatalf("all-zero poll: %v", err)
	}
	if !cov.Complete() {
		t.Fatalf("all-zero poll coverage = %+v, want complete", cov)
	}
	if len(tags) != 0 || len(clients) != 0 {
		t.Fatalf("all-zero poll returned tags=%+v clients=%+v, want both empty", tags, clients)
	}
	if got := api.StatsLastValues["user>>>idle@x>>>traffic>>>uplink"]; got != 100 {
		t.Fatalf("idle@x baseline = %d, want 100 preserved", got)
	}
	if _, stale := api.StatsLastValues["user>>>gone-1>>>traffic>>>uplink"]; stale {
		t.Fatal("vanished gone-1 stat was not pruned")
	}

	tags, clients, cov, err = api.GetTrafficWithCoverage()
	if err != nil {
		t.Fatalf("mixed poll: %v", err)
	}
	if !cov.Complete() {
		t.Fatalf("mixed poll coverage = %+v, want complete", cov)
	}
	if len(tags) != 0 {
		t.Fatalf("quiet inbound/outbound returned %+v, want empty", tags)
	}
	if len(clients) != 1 {
		t.Fatalf("mixed poll returned %d clients (%+v), want only mixed@x", len(clients), clients)
	}
	if clients[0].Email != "mixed@x" || clients[0].Up != 0 || clients[0].Down != 2048 {
		t.Fatalf("mixed@x = %+v, want Up=0 Down=2048", clients[0])
	}

	// Drain (GetCompleteTraffic) and webhook mode (GetTrafficWithCoverageIncludingZero) retain zero-delta rows.
	tagsZero, clientsZero, err := api.GetCompleteTraffic(t.Context(), nil)
	if err != nil {
		t.Fatalf("GetCompleteTraffic all-zero: %v", err)
	}
	if len(tagsZero) != 2 || len(clientsZero) != 2 {
		t.Fatalf("GetCompleteTraffic all-zero returned tags=%d clients=%d, want 2/2", len(tagsZero), len(clientsZero))
	}
	for _, c := range clientsZero {
		if c.Up != 0 || c.Down != 0 {
			t.Fatalf("GetCompleteTraffic client %+v had non-zero delta", c)
		}
	}
	tagsInc, clientsInc, covInc, err := api.GetTrafficWithCoverageIncludingZero()
	if err != nil || !covInc.Complete() {
		t.Fatalf("GetTrafficWithCoverageIncludingZero cov=%+v err=%v", covInc, err)
	}
	if len(tagsInc) != 2 || len(clientsInc) != 2 {
		t.Fatalf("GetTrafficWithCoverageIncludingZero returned tags=%d clients=%d, want 2/2", len(tagsInc), len(clientsInc))
	}
}

type benchStatsServer struct {
	statsService.UnimplementedStatsServiceServer
	users     []*statsService.Stat
	inbounds  []*statsService.Stat
	outbounds []*statsService.Stat
	active    int
}

func (f *benchStatsServer) QueryStats(_ context.Context, req *statsService.QueryStatsRequest) (*statsService.QueryStatsResponse, error) {
	switch req.Pattern {
	case "user>>>":
		for i := 0; i < f.active*2; i += 2 {
			f.users[i].Value += 128
			f.users[i+1].Value += 512
		}
		return &statsService.QueryStatsResponse{Stat: f.users}, nil
	case "inbound>>>":
		f.inbounds[0].Value += 1024
		return &statsService.QueryStatsResponse{Stat: f.inbounds}, nil
	case "outbound>>>":
		return &statsService.QueryStatsResponse{Stat: f.outbounds}, nil
	default:
		return &statsService.QueryStatsResponse{}, nil
	}
}

func BenchmarkGetTrafficWithCoverageMostlyIdle(b *testing.B) {
	const (
		totalUsers  = 25000 // 50,000 user stats (uplink + downlink)
		activeUsers = 135
	)
	users := make([]*statsService.Stat, 0, totalUsers*2)
	for i := range totalUsers {
		email := fmt.Sprintf("user-%05d@bench.example", i)
		users = append(users,
			stat("user>>>"+email+">>>traffic>>>uplink", 1000),
			stat("user>>>"+email+">>>traffic>>>downlink", 2000),
		)
	}
	inbounds := make([]*statsService.Stat, 0, 20)
	for i := range 10 {
		tag := fmt.Sprintf("in-%02d", i)
		inbounds = append(inbounds,
			stat("inbound>>>"+tag+">>>traffic>>>uplink", 1000),
			stat("inbound>>>"+tag+">>>traffic>>>downlink", 2000),
		)
	}
	outbounds := []*statsService.Stat{
		stat("outbound>>>direct>>>traffic>>>uplink", 1000),
		stat("outbound>>>direct>>>traffic>>>downlink", 2000),
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	srv := grpc.NewServer()
	statsService.RegisterStatsServiceServer(srv, &benchStatsServer{
		users:     users,
		inbounds:  inbounds,
		outbounds: outbounds,
		active:    activeUsers,
	})
	go func() { _ = srv.Serve(lis) }()
	b.Cleanup(srv.Stop)

	api := &XrayAPI{}
	if err := api.Init(lis.Addr().(*net.TCPAddr).Port); err != nil {
		b.Fatalf("api init: %v", err)
	}
	b.Cleanup(api.Close)
	if _, _, _, err := api.GetTrafficWithCoverage(); err != nil {
		b.Fatalf("baseline poll: %v", err)
	}

	for _, tc := range []struct {
		name        string
		includeZero bool
		wantClients int
	}{
		{name: "include_zero", includeZero: true, wantClients: totalUsers},
		{name: "omit_zero", includeZero: false, wantClients: activeUsers},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				var (
					clients []*ClientTraffic
					cov     TrafficCoverage
					err     error
				)
				if tc.includeZero {
					_, clients, cov, err = api.GetTrafficWithCoverageIncludingZero()
				} else {
					_, clients, cov, err = api.GetTrafficWithCoverage()
				}
				if err != nil || !cov.Complete() || len(clients) != tc.wantClients {
					b.Fatalf("unexpected bench poll: clients=%d want=%d cov=%+v err=%v", len(clients), tc.wantClients, cov, err)
				}
			}
		})
	}
}
