package nodee2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

func TestNodeSnapshotVersionCompatibility(t *testing.T) {
	current := panelBinary(t)
	old := os.Getenv("XUI_NODE_E2E_OLD_BINARY")
	for _, version := range []struct {
		name         string
		master, node string
		compact      bool
	}{
		{"new-master-new-node", current, current, true},
		{"new-master-old-node", current, old, false},
		{"old-master-new-node", old, current, false},
		{"old-master-old-node", old, old, false},
	} {
		t.Run(version.name, func(t *testing.T) {
			if version.master == "" || version.node == "" {
				t.Skip("set XUI_NODE_E2E_OLD_BINARY to a baseline panel binary")
			}
			t.Parallel()
			master := newPanel(t, version.master, "master")
			node := newPanel(t, version.node, "node")
			var payloadTarget *httptest.Server
			if version.compact && node.corePort != 0 {
				payloadTarget = newPayloadTarget(t)
				node.allowFixturePayload(payloadTarget.Listener.Addr().(*net.TCPAddr).Port)
			}
			token := node.mintToken("snapshot-link", "node-sync")
			master.start()
			node.start()
			var catalogs, lists, compact, full, unchanged, clientAdds atomic.Int32
			var dropDeleteReply, verifiedDelete, interruptSnapshot, interruptedSnapshot atomic.Bool
			var holdSnapshots, holdDeleteReplay atomic.Bool
			var receiverPending atomic.Bool
			target, err := url.Parse(node.url())
			if err != nil {
				t.Fatal(err)
			}
			proxy := httputil.NewSingleHostReverseProxy(target)
			proxy.ModifyResponse = func(response *http.Response) error {
				path := response.Request.URL.Path
				boundDelete := path == "/panel/api/clients/del" && response.Request.Method == http.MethodDelete &&
					response.Request.URL.Query().Get("email") == "matrix-added"
				if version.compact && (path == "/panel/api/clients/del/matrix-added" || boundDelete) {
					body, err := matrixResponseBody(response)
					if err != nil {
						return err
					}
					var outcome, pending string
					if wirecodec.IsProtobufMediaType(response.Header.Get("Content-Type")) {
						env, err := nodepb.UnmarshalEnvelopeBounded(body, nodepb.DefaultEnvelopeLimits)
						if err != nil {
							return err
						}
						result := env.GetClientApply()
						outcome, pending = result.GetDeleteOutcome(), result.GetDeletePendingReason()
					} else {
						var result struct {
							Obj struct {
								DeleteOutcome       string `json:"deleteOutcome"`
								DeletePendingReason string `json:"deletePendingReason"`
							} `json:"obj"`
						}
						if json.Unmarshal(body, &result) == nil {
							outcome, pending = result.Obj.DeleteOutcome, result.Obj.DeletePendingReason
						}
					}
					if outcome == "pending" && pending == string(runtime.DeleteLegacyMembership) {
						receiverPending.Store(true)
					}
					if (outcome == "applied" || outcome == "verified_absent") && dropDeleteReply.Swap(false) {
						interruptSnapshot.Store(true)
						holdSnapshots.Store(payloadTarget != nil)
						holdDeleteReplay.Store(payloadTarget != nil)
						return fmt.Errorf("fixture dropped a verified client-delete response")
					}
					if outcome == "verified_absent" {
						verifiedDelete.Store(true)
					}
					return nil
				}
				if response.Request.URL.Path != "/panel/api/inbounds/trafficSnapshot" || response.StatusCode != http.StatusOK {
					return nil
				}
				if interruptSnapshot.Swap(false) || holdSnapshots.Load() {
					data, err := io.ReadAll(response.Body)
					_ = response.Body.Close()
					if err != nil {
						return err
					}
					response.Body = io.NopCloser(bytes.NewReader(data[:len(data)/2]))
					response.ContentLength = int64(len(data))
					response.Header.Set("Content-Length", strconv.Itoa(len(data)))
					interruptedSnapshot.Store(true)
					return nil
				}
				data, err := matrixResponseBody(response)
				if err != nil {
					return err
				}
				var hasStructure bool
				if wirecodec.IsProtobufMediaType(response.Header.Get("Content-Type")) {
					env, err := nodepb.UnmarshalEnvelopeBounded(data, nodepb.DefaultEnvelopeLimits)
					if err != nil {
						return err
					}
					hasStructure = env.GetTrafficSnapshot().GetStructure() != nil
				} else {
					var env struct {
						Obj struct {
							Structure json.RawMessage `json:"structure"`
						} `json:"obj"`
					}
					if err := json.Unmarshal(data, &env); err != nil {
						return err
					}
					hasStructure = len(env.Obj.Structure) > 0 && string(env.Obj.Structure) != "null"
				}
				if hasStructure {
					full.Add(1)
				} else {
					unchanged.Add(1)
				}
				return nil
			}
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if holdDeleteReplay.Load() && req.Method == http.MethodDelete && req.URL.Path == "/panel/api/clients/del" && req.URL.Query().Get("email") == "matrix-added" {
					http.Error(w, "fixture paused delete replay", http.StatusServiceUnavailable)
					return
				}
				switch req.URL.Path {
				case "/panel/api/inbounds/catalog":
					catalogs.Add(1)
				case "/panel/api/inbounds/list":
					lists.Add(1)
				case "/panel/api/inbounds/trafficSnapshot":
					compact.Add(1)
				case "/panel/api/clients/add":
					clientAdds.Add(1)
				}
				proxy.ServeHTTP(w, req)
			}))
			t.Cleanup(front.Close)
			address, err := url.Parse(front.URL)
			if err != nil {
				t.Fatal(err)
			}
			port, err := strconv.Atoi(address.Port())
			if err != nil {
				t.Fatal(err)
			}
			inboundPort := freePort(t)
			secondaryPort := freePort(t)
			var source inboundView
			if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("matrix", inboundPort, nil, vlessClient("matrix-first"))), &source); err != nil {
				t.Fatal(err)
			}
			params := map[string]any{"name": "matrix-node", "scheme": "http", "address": address.Hostname(), "port": port, "basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true}
			if version.master == current {
				var options []inboundView
				obj := master.call(http.MethodPost, "/panel/api/nodes/inbounds", params)
				if err := json.Unmarshal(obj, &options); err != nil || len(options) != 1 || options[0].Id != source.Id {
					t.Fatalf("read node options: %s, %v", obj, err)
				}
				var wantLists int32
				if version.node != current {
					wantLists = 1
				}
				if got := lists.Swap(0); catalogs.Load() != 1 || got != wantLists {
					t.Fatalf("node options used catalog=%d and full list=%d, want 1 and %d", catalogs.Load(), got, wantLists)
				}
			}
			if version.master == current {
				node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("matrix-secondary", secondaryPort, nil))
			}
			master.call(http.MethodPost, "/panel/api/nodes/add", params)
			eventually(t, settleTimeout, "version pair synchronizes and reaches steady state", func() (bool, string) {
				ib, ok := master.inboundOnPort(inboundPort)
				ready := lists.Load() >= 3
				if version.compact {
					ready = unchanged.Load() >= 2
				}
				return ok && hasAll(ib.emails(), "matrix-first") && ready, fmt.Sprintf("adopted=%v lists=%d compact=%d unchanged=%d", ok, lists.Load(), compact.Load(), unchanged.Load())
			})
			if !version.compact && compact.Load() != 0 {
				t.Fatalf("legacy peer received compact calls: %d", compact.Load())
			}
			before := full.Load()
			node.call(http.MethodPost, "/panel/api/clients/add", map[string]any{"client": map[string]any{"email": "matrix-added", "enable": true}, "inboundIds": []int{source.Id}})
			eventually(t, settleTimeout, "node edit after unchanged polls reaches master", func() (bool, string) {
				ib, ok := master.inboundOnPort(inboundPort)
				return ok && hasAll(ib.emails(), "matrix-first", "matrix-added"), fmt.Sprint(ib.emails())
			})
			if version.compact && full.Load() <= before {
				t.Fatal("node edit did not refresh catalog")
			}
			var blocker inboundView
			if payloadTarget != nil {
				blockerPort := freePort(t)
				if err := json.Unmarshal(node.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("pending-cleanup", blockerPort, nil)), &blocker); err != nil {
					t.Fatal(err)
				}
				// Adopted before the master restarts: otherwise it gets its reset zone at the next quarter hour, and
				// that push has the node take the membership planted below for the client's own.
				eventually(t, settleTimeout, "master adopts the inbound that will hold the legacy membership", func() (bool, string) {
					_, adopted := master.inboundOnPort(blockerPort)
					return adopted, ""
				})
			}
			if version.compact {
				before = full.Load()
				node.stop()
				node.start()
				eventually(t, settleTimeout, "node restart invalidates the old catalog", func() (bool, string) { return full.Load() > before, fmt.Sprint(full.Load()) })
				before = full.Load()
				master.stop()
				master.start()
				eventually(t, settleTimeout, "master restart reacquires complete structure", func() (bool, string) { return full.Load() > before, fmt.Sprint(full.Load()) })
				// The restart leaves the node a full push, and a client saved during one travels with it, not in a request of its own.
				eventually(t, settleTimeout, "the push after the restart is done", func() (bool, string) {
					return !readMatrixState(t, master).dirty, "the node is still dirty"
				})
			}
			if version.master == current {
				first, hasFirst := master.inboundOnPort(inboundPort)
				second, hasSecond := master.inboundOnPort(secondaryPort)
				if !hasFirst || !hasSecond {
					t.Fatal("master did not adopt both inbounds")
				}
				const email = "matrix-shared-create"
				master.call(http.MethodPost, "/panel/api/clients/add", map[string]any{
					"client": map[string]any{"email": email, "enable": true}, "inboundIds": []int{first.Id, second.Id},
				})
				if got := clientAdds.Load(); got != 1 {
					t.Fatalf("node-sync received %d add requests, want one", got)
				}
				var inbounds []*model.Inbound
				for _, port := range []int{inboundPort, secondaryPort} {
					if ib, ok := node.inboundOnPort(port); !ok || ib.client(email) == nil {
						t.Fatalf("node did not apply the grouped client on port %d", port)
					} else {
						inbounds = append(inbounds, &model.Inbound{Tag: ib.Tag})
					}
				}
				admin := runtime.NewRemote(&model.Node{
					Name: "matrix-admin", Scheme: "http", Address: address.Hostname(), Port: port,
					BasePath: "/", ApiToken: node.token, Enable: true, AllowPrivateAddress: true,
				}, nil)
				const adminEmail = "matrix-admin-create"
				raw, err := json.Marshal(vlessClient(adminEmail))
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				if _, ack, err := admin.AddClientGroup(ctx, inbounds, raw); err != nil || !slices.Equal(ack, []bool{true, true}) {
					t.Fatalf("admin grouped add acknowledged %v, err=%v", ack, err)
				}
				if got := clientAdds.Load(); got != 2 {
					t.Fatalf("admin sent %d add requests, want one", got-1)
				}
				for _, port := range []int{inboundPort, secondaryPort} {
					if ib, ok := node.inboundOnPort(port); !ok || ib.client(adminEmail) == nil {
						t.Fatalf("admin grouped client absent on port %d", port)
					}
				}
			}
			var verifyTraffic func(string)
			if payloadTarget != nil {
				unaffectedPort := matrixUnaffectedNode(t, master, current, payloadTarget)
				eventually(t, settleTimeout, "nothing is left to push over the planted membership", func() (bool, string) {
					return !readMatrixState(t, master).dirty, "the node is still dirty"
				})
				verifyTraffic = matrixTrafficOracle(t, master, node, inboundPort, unaffectedPort, payloadTarget, &interruptedSnapshot, &holdSnapshots, &holdDeleteReplay, &unchanged)
				setFixtureInboundSettings(node, blocker.Id, `{"decryption":"none","clients":[{"email":"matrix-added","created_at":1,"enable":false}]}`)
			}
			dropDeleteReply.Store(version.compact)
			master.call(http.MethodPost, "/panel/api/clients/del/matrix-added", nil)
			if verifyTraffic != nil {
				eventually(t, 3*settleTimeout, "real receiver reports pending legacy cleanup", func() (bool, string) {
					return receiverPending.Load(), "waiting for the typed legacy membership response"
				})
				pending := readMatrixState(t, master)
				if pending.generation == "" || !pending.dirty {
					t.Fatal("pending receiver cleanup did not retain the dirty generation")
				}
				setFixtureInboundSettings(node, blocker.Id, `{"decryption":"none","clients":[]}`)
				verifyTraffic(pending.generation)
			}
			eventually(t, 2*settleTimeout, "delete reaches the node and a lost modern receipt is recovered", func() (bool, string) {
				ib, ok := node.inboundOnPort(inboundPort)
				removed := ok && ib.client("matrix-added") == nil
				verified := verifiedDelete.Load()
				interrupted := interruptedSnapshot.Load()
				settled := true
				if payloadTarget != nil {
					state := readMatrixState(t, master)
					settled = state.generation == "" && !state.dirty
				}
				return removed && settled && (!version.compact || verified && interrupted),
					fmt.Sprintf("removed=%v settled=%v verified=%v snapshot_interrupted=%v", removed, settled, verified, interrupted)
			})
		})
	}
}

type matrixState struct {
	generation string
	dirty      bool
	baseline   int64
}

func readMatrixState(t *testing.T, master *panel) matrixState {
	t.Helper()
	db, closeDB := master.openDB(true)
	defer closeDB()
	var state matrixState
	err := db.Raw(`SELECT COALESCE((SELECT generation FROM node_pending_client_deletes WHERE node_id = nodes.id AND email = 'matrix-added'), ''),
		config_dirty, COALESCE((SELECT down FROM node_client_traffics WHERE node_id = nodes.id AND email = 'matrix-first'), 0)
		FROM nodes WHERE name = 'matrix-node'`).Row().Scan(&state.generation, &state.dirty, &state.baseline)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

const unaffectedMatrixClient = "matrix-other-client"

func matrixUnaffectedNode(t *testing.T, master *panel, binary string, target *httptest.Server) int {
	t.Helper()
	peer := newPanel(t, binary, "unaffected-node")
	peer.allowFixturePayload(target.Listener.Addr().(*net.TCPAddr).Port)
	token := peer.mintToken("unaffected-link", "node-sync")
	peer.start()
	port := freePort(t)
	peer.call(http.MethodPost, "/panel/api/inbounds/add", vlessInbound("unaffected", port, nil, vlessClient(unaffectedMatrixClient)))
	master.call(http.MethodPost, "/panel/api/nodes/add", map[string]any{
		"name": "unaffected-node", "address": "127.0.0.1", "scheme": "http", "port": peer.port,
		"basePath": "/", "apiToken": token, "enable": true, "allowPrivateAddress": true,
	})
	eventually(t, settleTimeout, "the healthy node is adopted before fault injection", func() (bool, string) {
		inbound, ok := master.inboundOnPort(port)
		return ok && inbound.client(unaffectedMatrixClient) != nil, fmt.Sprint(ok)
	})
	return port
}

func matrixTrafficOracle(t *testing.T, master, node *panel, inboundPort, unaffectedPort int, target *httptest.Server, interrupted, holdSnapshots, holdReplay *atomic.Bool, unchanged *atomic.Int32) func(string) {
	t.Helper()
	const email = "matrix-first"
	counter := func(p *panel, email string) int64 {
		var sample struct{ Down int64 }
		if err := json.Unmarshal(p.call(http.MethodGet, "/panel/api/clients/traffic/"+email, nil), &sample); err != nil {
			t.Fatal(err)
		}
		return sample.Down
	}
	masterBefore, nodeBefore := counter(master, email), counter(node, email)
	unaffectedBefore := counter(master, unaffectedMatrixClient)
	baselineBefore := readMatrixState(t, master).baseline
	return func(generation string) {
		defer holdSnapshots.Store(false)
		defer holdReplay.Store(false)
		eventually(t, 3*settleTimeout, "the snapshot fault is independent of the lost delete acknowledgement", func() (bool, string) {
			return interrupted.Load(), "waiting for the truncated response"
		})
		pending := readMatrixState(t, master)
		if pending.generation != generation || !pending.dirty {
			t.Fatal("lost acknowledgement did not retain the dirty delete generation")
		}
		probeVLESSPayload(t, inboundPort, newUUID(email), target)
		probeVLESSPayload(t, unaffectedPort, newUUID(unaffectedMatrixClient), target)
		var observed int64
		eventually(t, settleTimeout, "the receiver records the real proxy payload", func() (bool, string) {
			observed = counter(node, email)
			return observed >= nodeBefore+proxyPayloadSize, fmt.Sprint(observed)
		})
		eventually(t, settleTimeout, "the healthy node accounts for traffic during the outage", func() (bool, string) {
			got := counter(master, unaffectedMatrixClient)
			return got >= unaffectedBefore+proxyPayloadSize, fmt.Sprint(got)
		})
		if got := counter(master, email); got != masterBefore {
			t.Fatalf("failed snapshots changed the master counter: got %d want %d", got, masterBefore)
		}
		if got := readMatrixState(t, master).baseline; got != baselineBefore {
			t.Fatalf("failed snapshots advanced the stored baseline: got %d want %d", got, baselineBefore)
		}
		eventually(t, settleTimeout, "the heartbeat reports real online traffic while accounting remains blocked", func() (bool, string) {
			var nodes []struct {
				Name              string
				Status            string
				OnlineObservation struct {
					Status string
					Synced int
				}
			}
			if err := json.Unmarshal(master.call(http.MethodGet, "/panel/api/nodes/list", nil), &nodes); err != nil {
				t.Fatal(err)
			}
			var affectedFresh, otherFresh bool
			for _, n := range nodes {
				fresh := n.Status == "online" && n.OnlineObservation.Status == "fresh" && n.OnlineObservation.Synced > 0
				switch n.Name {
				case "matrix-node":
					affectedFresh = fresh
				case "unaffected-node":
					otherFresh = fresh
				}
			}
			return affectedFresh && otherFresh, fmt.Sprintf("%+v", nodes)
		})
		if got, baseline := counter(master, email), readMatrixState(t, master).baseline; got != masterBefore || baseline != baselineBefore {
			t.Fatalf("presence advanced accounting during the outage: counter=%d/%d baseline=%d/%d", got, masterBefore, baseline, baselineBefore)
		}
		want := masterBefore + observed - nodeBefore
		holdSnapshots.Store(false)
		eventually(t, settleTimeout, "accounting recovers while delete replay is still blocked", func() (bool, string) {
			got := counter(master, email)
			return got == want, fmt.Sprintf("master=%d want=%d", got, want)
		})
		polls := unchanged.Load()
		eventually(t, settleTimeout, "a repeat snapshot does not count the payload again", func() (bool, string) {
			return unchanged.Load() > polls && counter(master, email) == want, fmt.Sprint(unchanged.Load())
		})
		if state := readMatrixState(t, master); state.generation != pending.generation || !state.dirty || state.baseline != observed {
			t.Fatalf("accounting recovery disturbed the pending generation or baseline: dirty=%v baseline=%d want=%d", state.dirty, state.baseline, observed)
		}
	}
}

func matrixResponseBody(response *http.Response) ([]byte, error) {
	data, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(data))
	if response.Header.Get("Content-Encoding") != "gzip" {
		return data, nil
	}
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}
