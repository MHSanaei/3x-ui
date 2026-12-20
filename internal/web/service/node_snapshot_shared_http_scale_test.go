package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	noderuntime "github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/web/snapshotdiag"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// TestNodeSnapshotSharedHTTPScale is an opt-in A/B harness, not a CI latency gate.
// Both peers serve the same synthetic slave dataset from an independent pool.
// This measures real V1 snapshot construction, HTTP/gzip and Remote decoding,
// not real Xray sampling, WAN latency or independent machine CPU utilization.
// Use only a disposable database. The fixture resets its test tables.
// SQLite: XUI_SCALE_TEST=1 XUI_SHARED_HTTP_BENCH=1 go test ./internal/web/service -run '^TestNodeSnapshotSharedHTTPScale$' -v -count=1 -timeout=30m
// PostgreSQL: use XUI_DB_TYPE=postgres and a disposable XUI_DB_DSN instead of XUI_SCALE_TEST.
// Use XUI_SCALE_SIZES=20 for a smoke run.
// Use XUI_SCALE_SIZES=5836 for 59,884 memberships across 11 inbounds.
// XUI_SHARED_HTTP_V1_ONLY=1 compares a peer without the structure-cache token.
// XUI_SHARED_HTTP_TRANSPORT_ONLY=1 isolates cold and changed-revision fetches from accounting.
func TestNodeSnapshotSharedHTTPScale(t *testing.T) {
	if os.Getenv("XUI_SHARED_HTTP_BENCH") != "1" {
		t.Skip("set XUI_SHARED_HTTP_BENCH=1 and use a disposable scale database")
	}
	v1Only := os.Getenv("XUI_SHARED_HTTP_V1_ONLY") == "1"
	transportOnly := os.Getenv("XUI_SHARED_HTTP_TRANSPORT_ONLY") == "1"
	for _, n := range scaleSizes(t, 5400) {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			const nodes = 2
			inbounds, membershipTarget := 10, 10*n
			incidentShape := n == 5836
			splitIncidentShape := n == 7674
			if incidentShape {
				inbounds, membershipTarget = 11, 59884
			} else if splitIncidentShape {
				inbounds, membershipTarget = 19, 84609
			}
			if n < inbounds {
				t.Fatal("fixture needs at least one client per inbound")
			}
			source, _ := snapshotSourceFixture(t, n, inbounds)
			db := database.GetDB()
			// Unlike the two-link scale fixture, every client has ten memberships.
			var clients []model.ClientRecord
			var catalog []model.Inbound
			if err := source.Order("id").Find(&clients).Error; err != nil {
				t.Fatal(err)
			}
			if err := source.Order("id").Find(&catalog).Error; err != nil {
				t.Fatal(err)
			}
			clients[1].SubID = clients[0].SubID
			if err := source.Model(&clients[1]).Update("sub_id", clients[1].SubID).Error; err != nil {
				t.Fatal(err)
			}
			configured := make([]model.Client, 0, n)
			for _, c := range clients {
				client := c.ToClient()
				if incidentShape {
					// Simulate larger client objects without capturing production settings.
					client.Comment = strings.Repeat("synthetic-profile-", 20)
				} else if splitIncidentShape {
					// Match the #7646 >64 MiB multi-inbound snapshot incident payload shape.
					client.Comment = strings.Repeat("synthetic-profile-", 32)
				}
				configured = append(configured, *client)
			}
			if err := source.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("DELETE FROM client_inbounds").Error; err != nil {
					return err
				}
				remaining := membershipTarget
				for _, ib := range catalog {
					count := min(remaining, n)
					remaining -= count
					links := make([]model.ClientInbound, 0, count)
					for _, c := range clients[:count] {
						links = append(links, model.ClientInbound{ClientId: c.Id, InboundId: ib.Id})
					}
					if err := tx.CreateInBatches(links, 500).Error; err != nil {
						return err
					}
					if err := tx.Model(&model.Inbound{}).Where("id = ?", ib.Id).Update("settings", clientsSettings(t, configured[:count])).Error; err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			var memberships int64
			if err := source.Model(&model.ClientInbound{}).Count(&memberships).Error; err != nil || memberships != int64(membershipTarget) {
				t.Fatalf("fixture memberships=%d, err=%v", memberships, err)
			}
			if !transportOnly {
				seedSnapshotMaster(t, source, nodes)
				startSerializedWriter(t)
			}
			svc := &InboundService{}
			var remotes []*noderuntime.Remote
			var peerNodes []*model.Node
			type httpMeasurements struct {
				full, wireBytes, rawBytes int64
				build, encode, compress   []time.Duration
				rows                      [2][]int64
				hash, query               [2][]time.Duration
			}
			var measurements struct {
				sync.Mutex
				httpMeasurements
			}
			readMeasurements := func() httpMeasurements {
				measurements.Lock()
				defer measurements.Unlock()
				return measurements.httpMeasurements
			}
			sourceDBGen := database.ConnectionGeneration()
			for i := 1; i <= nodes; i++ {
				guid := fmt.Sprintf("bench-guid-%d", i)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					caps := wirecodec.CapTrafficSnapshot
					if splitIncidentShape && !v1Only {
						caps += "," + wirecodec.CapTrafficSnapshotStructureParts
					}
					w.Header().Set(wirecodec.CapsHeader, caps)
					w.Header().Set("Content-Type", "application/json")
					var obj any
					var err error
					full := false
					start := time.Now()
					ctx, serverDiag := snapshotdiag.BeginServer(req.Context(), req.Header.Get(snapshotdiag.Header))
					if serverDiag != nil {
						w.Header().Set(snapshotdiag.Header, req.Header.Get(snapshotdiag.Header))
					}
					rows := &snapshotBenchmarkRows{Interface: gormlogger.Discard}
					switch req.URL.Path {
					case "/panel/api/inbounds/trafficSnapshot":
						if rawPartID := req.URL.Query().Get("structurePart"); rawPartID != "" {
							partID, _ := strconv.Atoi(rawPartID)
							partToken := req.URL.Query().Get("partToken")
							var ib *model.Inbound
							ib, err = nodeTrafficSnapshotPart(source.WithContext(ctx).Session(&gorm.Session{Logger: rows}), sourceDBGen, guid, 1, partID, partToken)
							if err == nil {
								w.Header().Set("Cache-Control", "no-store")
								w.Header().Set(wirecodec.SnapshotPartTokenHeader, partToken)
								obj, full = ib, true
							}
							break
						}
						var snap *noderuntime.NodeTrafficSnapshotV1
						base := req.URL.Query().Get("structureRevision")
						if v1Only {
							base = ""
						}
						snap, err = nodeTrafficSnapshotWithGen(source.WithContext(ctx).Session(&gorm.Session{Logger: rows}), sourceDBGen, 1, req.URL.Query().Get("revision"), guid, nodeSnapshotOptions{
							knownStructureRevision: base,
							omitLastOnline:         req.URL.Query().Get("omitLastOnline") == "1",
							structureMode:          req.URL.Query().Get("structureMode"),
						})
						if err == nil {
							full = snap.Structure != nil
							obj = snap
						}
					case "/panel/api/inbounds/catalog":
						obj = catalog
					case "/panel/api/inbounds/list":
						var rows []*model.Inbound
						rows, err = svc.getInboundsFromDB(source.WithContext(req.Context()), 1)
						for _, ib := range rows {
							ib.OriginNodeGuid = guid
						}
						obj, full = rows, true
					case "/panel/api/clients/lastOnline":
						obj, err = clientsLastOnline(source.WithContext(req.Context()))
					case "/panel/api/clients/onlines":
						obj = []string{}
					default:
						obj = map[string][]string{}
					}
					built := time.Now()
					if err != nil {
						http.Error(w, "snapshot build failed", http.StatusInternalServerError)
						return
					}
					raw, err := json.Marshal(struct {
						Success bool `json:"success"`
						Obj     any  `json:"obj"`
					}{true, obj})
					encoded := time.Now()
					if err != nil {
						http.Error(w, "snapshot encode failed", http.StatusInternalServerError)
						return
					}
					// Compress in memory to separate codec cost from loopback transfer.
					var body bytes.Buffer
					zw := gzip.NewWriter(&body)
					_, err = zw.Write(raw)
					if closeErr := zw.Close(); err == nil {
						err = closeErr
					}
					compressed := time.Now()
					if err != nil {
						http.Error(w, "snapshot compression failed", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Encoding", "gzip")
					measurements.Lock()
					if ctx.Err() != nil {
						measurements.Unlock()
						return
					}
					bucket := 0
					if full {
						bucket = 1
					}
					measurements.rows[bucket] = append(measurements.rows[bucket], rows.count)
					if serverDiag != nil {
						measurements.hash[bucket] = append(measurements.hash[bucket], serverDiag.Hash.Elapsed())
						measurements.query[bucket] = append(measurements.query[bucket], serverDiag.Query.Elapsed())
					}
					if full {
						measurements.full++
					}
					measurements.wireBytes += int64(body.Len())
					measurements.rawBytes += int64(len(raw))
					measurements.build = append(measurements.build, built.Sub(start))
					measurements.encode = append(measurements.encode, encoded.Sub(built))
					measurements.compress = append(measurements.compress, compressed.Sub(encoded))
					measurements.Unlock()
					_, _ = w.Write(body.Bytes())
				}))
				t.Cleanup(server.Close)
				host, port, err := net.SplitHostPort(server.Listener.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				p, err := strconv.Atoi(port)
				if err != nil {
					t.Fatal(err)
				}
				peerNode := &model.Node{Id: i, Address: host, Port: p, AllowPrivateAddress: true, Scheme: "http", BasePath: "/", ApiToken: "token"}
				peerNodes = append(peerNodes, peerNode)
				remote := noderuntime.NewRemote(peerNode, nil)
				if _, err := remote.ListInboundOptions(t.Context()); err != nil {
					t.Fatal(err)
				}
				remotes = append(remotes, remote)
			}

			var fetchTimes, mergeTimes, cycleTimes []time.Duration
			var writerWait, body, decode, expand []time.Duration
			var serializationFailures, conflicts, retries int
			var attempts, failed, hits, longestStreak int
			var streak [nodes]int
			var lastCommit [nodes]time.Time
			var peakAccountingAge time.Duration
			cycle := func(allowConflict bool) bool {
				t.Helper()
				start := time.Now()
				snaps := make([]*noderuntime.TrafficSnapshot, nodes)
				errs := make([]error, nodes)
				durations := make([]time.Duration, nodes)
				var traces [nodes]*snapshotdiag.Attempt
				var wg sync.WaitGroup
				for i, remote := range remotes {
					wg.Go(func() {
						start := time.Now()
						ctx, cancel := context.WithTimeout(t.Context(), remote.SnapshotFetchBudget(4*time.Second))
						defer cancel()
						ctx, traces[i] = snapshotdiag.New(ctx)
						traces[i].Selected = true
						snaps[i], errs[i] = remote.FetchTrafficSnapshot(ctx)
						durations[i] = time.Since(start)
					})
				}
				wg.Wait()
				complete := true
				for i := range snaps {
					attempts++
					fetchTimes = append(fetchTimes, durations[i])
					if errs[i] != nil {
						switch noderuntime.SnapshotFetchFailure(errs[i]) {
						case "deadline", "interrupted", "size_limit", "busy":
							complete = false
							failed++
							streak[i]++
							longestStreak = max(longestStreak, streak[i])
							continue
						default:
							t.Fatal(errs[i])
						}
					}
					streak[i] = 0
					diag := traces[i]
					if diag.Mode != "warm" && diag.Mode != "cold" && diag.Mode != "cold_parts" {
						t.Fatalf("expected real compact snapshot path, got %q", diag.Mode)
					}
					if diag.Response == "counters" {
						hits++
					}
					body = append(body, diag.Body.Elapsed())
					decode = append(decode, diag.Decode.Elapsed())
					expand = append(expand, diag.Expand.Elapsed())
					if transportOnly {
						continue
					}
					started := time.Now()
					ctx, diag := snapshotdiag.New(t.Context())
					_, err := svc.mergeNodeTraffic(ctx, i+1, snaps[i], false, false, nil, nil, time.Now(), nil)
					writerWait = append(writerWait, diag.WriterWait.Elapsed())
					conflicts += diag.AccountingConflicts
					retries += diag.AccountingRetries
					mergeTimes = append(mergeTimes, time.Since(started))
					if err != nil {
						var state interface{ SQLState() string }
						if !allowConflict || !errors.As(err, &state) || state.SQLState() != "40001" {
							t.Fatal(err)
						}
						serializationFailures++
					} else {
						committedAt := time.Now()
						if !lastCommit[i].IsZero() {
							peakAccountingAge = max(peakAccountingAge, committedAt.Sub(lastCommit[i]))
						}
						lastCommit[i] = committedAt
					}
				}
				finished := time.Now()
				for _, committedAt := range lastCommit {
					if !committedAt.IsZero() {
						peakAccountingAge = max(peakAccountingAge, finished.Sub(committedAt))
					}
				}
				cycleTimes = append(cycleTimes, finished.Sub(start))
				return complete
			}
			recoverPeers := func() {
				t.Helper()
				for range 5 {
					if cycle(false) {
						return
					}
				}
				t.Fatal("peers did not recover after five polls")
			}
			recoverPeers()
			initial := readMeasurements()
			t.Logf("SHARED_HTTP_SERVER phase=initial rows=%v hash_p50/p95/p99_ms=%s query_p50/p95/p99_ms=%s", initial.rows[1], metricPercentiles(initial.hash[1]), metricPercentiles(initial.query[1]))
			t.Logf("SHARED_HTTP_COLD phase=initial v1_only=%t elapsed_ms=%s attempts=%d failed=%d max_streak=%d full_responses=%d raw_bytes=%d gzip_bytes=%d", v1Only, metricPercentiles(cycleTimes), attempts, failed, longestStreak, initial.full, initial.rawBytes, initial.wireBytes)
			if transportOnly {
				attempts, failed, hits, longestStreak = 0, 0, 0, 0
				fetchTimes, body, decode, expand = nil, nil, nil, nil
				if err := source.Model(&xray.ClientTraffic{}).Where("email = ?", clients[0].Email).Update("total", int64(101)<<30).Error; err != nil {
					t.Fatal(err)
				}
				recoverPeers()
				changed := readMeasurements()
				full := changed.full - initial.full
				if v1Only != (full > 0) {
					t.Fatalf("v1_only=%t yielded %d full responses after the lifecycle change", v1Only, full)
				}
				t.Logf("SHARED_HTTP_TRANSPORT v1_only=%t attempts=%d failed=%d cache_hits=%d max_streak=%d full_responses=%d raw_bytes=%d gzip_bytes=%d fetch_p50/p95/p99_ms=%s body_p50/p95/p99_ms=%s decode_p50/p95/p99_ms=%s expand_p50/p95/p99_ms=%s",
					v1Only, attempts, failed, hits, longestStreak, full, changed.rawBytes-initial.rawBytes, changed.wireBytes-initial.wireBytes,
					metricPercentiles(fetchTimes), metricPercentiles(body), metricPercentiles(decode), metricPercentiles(expand))
				return
			}
			for range 4 {
				cycle(false)
			}
			for i := range nodes {
				if svc.snapshotMerges[i+1] == nil {
					t.Fatalf("peer %d did not warm the master merge cache", i+1)
				}
			}
			var targets []model.ClientRecord
			if err := db.Where("sub_id <> ''").Order("email").Limit(8).Find(&targets).Error; err != nil || len(targets) != 8 {
				t.Fatalf("subscription targets=%d err=%v", len(targets), err)
			}
			emails := make([]string, 0, len(targets))
			for _, target := range targets {
				emails = append(emails, target.Email)
			}
			const probe = "foreground-probe"
			if err := db.Create(&model.ClientRecord{Email: probe, Enable: true}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Create(&xray.ClientTraffic{Email: probe, Enable: true}).Error; err != nil {
				t.Fatal(err)
			}
			foregroundServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if _, err := (&ClientService{}).ResetTrafficByEmail(svc, probe); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(foregroundServer.Close)
			samples := 24
			if raw := os.Getenv("XUI_SHARED_HTTP_SAMPLES"); raw != "" {
				var err error
				samples, err = strconv.Atoi(raw)
				if err != nil || samples < 1 || samples > 1000 {
					t.Fatal("XUI_SHARED_HTTP_SAMPLES must be between 1 and 1000")
				}
			}
			if err := source.Model(&xray.ClientTraffic{}).Where("email IN ?", emails).Updates(map[string]any{"up": 0, "down": 0}).Error; err != nil {
				t.Fatal(err)
			}
			var lastSubscriptionFetch map[string]int64
			for _, scenario := range []string{"idle", "counters-and-subscription-churn"} {
				fetchTimes, mergeTimes, cycleTimes, writerWait = nil, nil, nil, nil
				attempts, failed, hits, longestStreak = 0, 0, 0, 0
				peakAccountingAge = 0
				measurements.Lock()
				measurements.httpMeasurements = httpMeasurements{}
				body, decode, expand = nil, nil, nil
				measurements.Unlock()
				beforeFailures, beforeConflicts, beforeRetries := serializationFailures, conflicts, retries
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				cpu := []metrics.Sample{{Name: "/cpu/classes/user:cpu-seconds"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
				metrics.Read(cpu)
				cpuBefore := cpu[0].Value.Float64() + cpu[1].Value.Float64()
				stopForeground := sync.OnceValues(sampleSharedHTTPForeground(t.Context(), foregroundServer))
				t.Cleanup(func() { _, _ = stopForeground() })
				stopTouches := func() subscriptionProbeResult { return subscriptionProbeResult{} }
				if scenario != "idle" && db.Name() == database.DialectPostgres {
					stopTouches = sync.OnceValue(sampleOpenLoopSubscriptionFetches(t, db, targets))
					t.Cleanup(func() { _ = stopTouches() })
				}
				peakHeap := before.HeapAlloc
				for sample := range samples {
					if scenario != "idle" {
						if err := source.Exec("UPDATE client_traffics SET up = up + 100, down = down + 200 WHERE email IN ?", emails).Error; err != nil {
							t.Fatal(err)
						}
						// A stats-only quota edit invalidates the slave revision.
						if sample%6 == 0 {
							if err := source.Model(&xray.ClientTraffic{}).Where("email IN ?", emails).Update("total", int64(101+sample/6)<<30).Error; err != nil {
								t.Fatal(err)
							}
						}
					}
					cycle(scenario != "idle")
					var mem runtime.MemStats
					runtime.ReadMemStats(&mem)
					peakHeap = max(peakHeap, mem.HeapAlloc)
				}
				foreground, err := stopForeground()
				if err != nil {
					t.Fatal(err)
				}
				probe := stopTouches()
				lastSubscriptionFetch = probe.last
				if scenario != "idle" && db.Name() == database.DialectPostgres {
					if probe.persisted == 0 {
						t.Fatal("no persisted subscription observations")
					}
					if probe.offered != probe.persisted+probe.coalesced+probe.dropped+probe.producerDropped {
						t.Fatalf("subscription observations: offered=%d persisted=%d coalesced=%d dropped=%d producer_dropped=%d", probe.offered, probe.persisted, probe.coalesced, probe.dropped, probe.producerDropped)
					}
				}
				for email := range probe.last {
					if !slices.Contains(emails, email) {
						t.Fatalf("unexpected subscription attribution: %s", email)
					}
				}
				var inexact int
				for _, email := range emails {
					got := readTraffic(t, db, email)
					if got.LastSubFetch != probe.last[email] {
						t.Fatalf("last subscription fetch mismatch: got %d, want %d", got.LastSubFetch, probe.last[email])
					}
					if scenario != "idle" && (got.Up != int64(nodes*samples)*100 || got.Down != int64(nodes*samples)*200) {
						inexact++
					}
				}
				server := readMeasurements()
				if (scenario == "idle" || !v1Only) && server.full != 0 {
					t.Fatalf("unchanged warm peers returned %d full responses", server.full)
				}
				t.Logf("SHARED_HTTP_FETCH scenario=%s v1_only=%t attempts=%d failed=%d cache_hits=%d max_streak=%d peak_accounting_age_ms=%.2f",
					scenario, v1Only, attempts, failed, hits, longestStreak, float64(peakAccountingAge)/float64(time.Millisecond))
				for bucket, name := range []string{"warm", "cold"} {
					t.Logf("SHARED_HTTP_SERVER scenario=%s path=%s rows=%v hash_p50/p95/p99_ms=%s query_p50/p95/p99_ms=%s", scenario, name, server.rows[bucket], metricPercentiles(server.hash[bucket]), metricPercentiles(server.query[bucket]))
				}
				t.Logf("SHARED_HTTP_CLIENT scenario=%s body_p50/p95/p99_ms=%s decode_p50/p95/p99_ms=%s expand_p50/p95/p99_ms=%s", scenario, metricPercentiles(body), metricPercentiles(decode), metricPercentiles(expand))
				runtime.ReadMemStats(&after)
				metrics.Read(cpu)
				t.Logf("SHARED_HTTP scenario=%s clients=%d memberships_per_peer=%d peers=%d cycles=%d full_responses=%d raw_bytes=%d gzip_bytes=%d build_p50/p95/p99_ms=%s encode_p50/p95/p99_ms=%s compress_p50/p95/p99_ms=%s fetch_p50/p95/p99_ms=%s merge_p50/p95/p99_ms=%s cycle_p50/p95/p99_ms=%s allocated_bytes=%d sampled_peak_heap=%d go_user_plus_gc_cpu_seconds=%.3f subscription_offered=%d admitted=%d persisted=%d coalesced=%d dropped=%d producer_dropped=%d errors=%d max_backlog=%d max_age_ms=%.2f subscription_admit_p50/p95/p99_ms=%s subscription_persist_p50/p95/p99_ms=%s serialization_failures=%d conflicts=%d retries=%d inexact_before_replay=%d writer_wait_p50/p95/p99_ms=%s foreground_http_samples=%d foreground_http_p50/p95/p99_ms=%s",
					scenario, n, memberships, nodes, samples, server.full, server.rawBytes, server.wireBytes, metricPercentiles(server.build), metricPercentiles(server.encode), metricPercentiles(server.compress), metricPercentiles(fetchTimes), metricPercentiles(mergeTimes), metricPercentiles(cycleTimes), after.TotalAlloc-before.TotalAlloc, peakHeap, cpu[0].Value.Float64()+cpu[1].Value.Float64()-cpuBefore, probe.offered, probe.admitted, probe.persisted, probe.coalesced, probe.dropped, probe.producerDropped, probe.errors, probe.maxBacklog, float64(probe.maxAge)/float64(time.Millisecond), metricPercentiles(probe.admission), metricPercentiles(probe.persistence), serializationFailures-beforeFailures, conflicts-beforeConflicts, retries-beforeRetries, inexact, metricPercentiles(writerWait), len(foreground), metricPercentiles(foreground))
			}
			if splitIncidentShape && !v1Only {
				beforeStruct := readMeasurements()
				var sBefore, sAfter runtime.MemStats
				runtime.ReadMemStats(&sBefore)
				sCPU := []metrics.Sample{{Name: "/cpu/classes/user:cpu-seconds"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}}
				metrics.Read(sCPU)
				sCPUBefore := sCPU[0].Value.Float64() + sCPU[1].Value.Float64()
				if err := source.Model(&model.Inbound{}).Where("id = ?", catalog[0].Id).Update("remark", "changed-struct-7646").Error; err != nil {
					t.Fatal(err)
				}
				attempts, failed, longestStreak = 0, 0, 0
				structStart := time.Now()
				recoverPeers()
				afterStruct := readMeasurements()
				runtime.ReadMemStats(&sAfter)
				metrics.Read(sCPU)
				t.Logf("SHARED_HTTP_CHANGED_STRUCTURE elapsed_ms=%.2f attempts=%d failed=%d max_streak=%d full_responses=%d raw_bytes=%d gzip_bytes=%d allocated_bytes=%d heap_alloc=%d go_user_plus_gc_cpu_seconds=%.3f",
					float64(time.Since(structStart))/float64(time.Millisecond), attempts, failed, longestStreak,
					afterStruct.full-beforeStruct.full, afterStruct.rawBytes-beforeStruct.rawBytes, afterStruct.wireBytes-beforeStruct.wireBytes,
					sAfter.TotalAlloc-sBefore.TotalAlloc, sAfter.HeapAlloc, sCPU[0].Value.Float64()+sCPU[1].Value.Float64()-sCPUBefore)
			}
			// Stop all competing writes before replaying final counters. The
			// ordinary next poll must recover any aborted accounting transaction.
			if err := svc.RetainNodeSnapshotCaches(nil); err != nil {
				t.Fatal(err)
			}
			for i, node := range peerNodes {
				remotes[i] = noderuntime.NewRemote(node, nil)
				if _, err := remotes[i].ListInboundOptions(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			beforeRecovery := readMeasurements()
			attempts, failed, longestStreak = 0, 0, 0
			recoveryStart := time.Now()
			recoverPeers()
			afterRecovery := readMeasurements()
			t.Logf("SHARED_HTTP_COLD phase=recovery elapsed_ms=%.2f attempts=%d failed=%d max_streak=%d full_responses=%d raw_bytes=%d gzip_bytes=%d", float64(time.Since(recoveryStart))/float64(time.Millisecond), attempts, failed, longestStreak, afterRecovery.full-beforeRecovery.full, afterRecovery.rawBytes-beforeRecovery.rawBytes, afterRecovery.wireBytes-beforeRecovery.wireBytes)
			recoverPeers()
			for _, email := range emails {
				got := readTraffic(t, db, email)
				if got.LastSubFetch != lastSubscriptionFetch[email] {
					t.Fatalf("cold replay changed subscription timestamp: got %d, want %d", got.LastSubFetch, lastSubscriptionFetch[email])
				}
				if got.Up != int64(nodes*samples)*100 || got.Down != int64(nodes*samples)*200 {
					t.Fatalf("final replay changed accumulated usage: %d/%d", got.Up, got.Down)
				}
			}
			var baselines []model.NodeClientTraffic
			if err := db.Where("email IN ?", emails).Find(&baselines).Error; err != nil {
				t.Fatal(err)
			}
			if len(baselines) != nodes*len(emails) {
				t.Fatalf("got %d per-peer baselines, want %d", len(baselines), nodes*len(emails))
			}
			for _, baseline := range baselines {
				if baseline.Up != int64(samples)*100 || baseline.Down != int64(samples)*200 || baseline.DippedWhileFrozen {
					t.Fatalf("peer %d baseline=%d/%d frozen=%t", baseline.NodeId, baseline.Up, baseline.Down, baseline.DippedWhileFrozen)
				}
			}
			t.Logf("SHARED_HTTP_EXACT targets=%d up=%d down=%d latest_timestamps=%v", len(targets), nodes*samples*100, nodes*samples*200, lastSubscriptionFetch)
			if os.Getenv("XUI_SHARED_HTTP_PRESENCE_BENCH") == "1" {
				measureSharedHTTPPresence(t, db, svc, foregroundServer, n, nodes, samples)
			}
		})
	}
}

func sampleSharedHTTPForeground(ctx context.Context, server *httptest.Server) func() ([]time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	var latencies []time.Duration
	var err error
	go func() {
		defer close(done)
		ticker := time.NewTicker(25 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			start := time.Now()
			var resp *http.Response
			resp, err = server.Client().Post(server.URL, "application/json", nil)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				err = fmt.Errorf("foreground HTTP returned %s", resp.Status)
				return
			}
			latencies = append(latencies, time.Since(start))
		}
	}()
	return func() ([]time.Duration, error) {
		cancel()
		<-done
		return latencies, err
	}
}

type snapshotBenchmarkRows struct {
	gormlogger.Interface
	count int64
}

func (l *snapshotBenchmarkRows) Trace(_ context.Context, _ time.Time, sql func() (string, int64), _ error) {
	_, rows := sql()
	l.count += max(rows, 0)
}
