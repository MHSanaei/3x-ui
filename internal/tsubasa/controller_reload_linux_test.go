//go:build linux

package tsubasa

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestControllerReloadSameBindings(t *testing.T) {
	for _, scenario := range []string{"success", "counter-reset", "age-reset", "wrong-ack", "bad-post-users", "ineligible-add", "ineligible-config", "no-op"} {
		t.Run(scenario, func(t *testing.T) {
			root, err := os.MkdirTemp("", "ts-ctrl-reload-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(root)
			binary := filepath.Join(root, "dummy")
			if err = os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$3\" = -check ] && exit 0\nexec sleep 30\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			c := NewController(filepath.Join(root, "runtime"))
			c.resolveBinary = func(p string) (string, error) { return p, nil }
			c.verifyVersion = func(context.Context, string) error { return nil }
			c.preflight = func(Config) error { return nil }
			c.probe = func(context.Context, *Prepared) error { return nil }
			c.transportReady = func(Config, int) error { return nil }
			defer c.Stop(context.Background())
			ctx := context.Background()
			d := serverOptionsDraft(t, "")
			d.Binary = binary
			if err = c.Reconcile(ctx, d, time.Now()); err != nil {
				t.Fatal(err)
			}
			identity, gen := c.identity, c.ReadyGeneration()
			oldDraft := d
			name := c.prepared.Config.Clients[0].Name
			l, err := net.Listen("unix", c.prepared.SocketPath)
			if err != nil {
				t.Fatal(err)
			}
			var posts, gets atomic.Int32
			row := strings.ReplaceAll(controlUserRow, "peer_123", name)
			newRow := strings.ReplaceAll(row, `"bytes_from_client":100`, `"bytes_from_client":101`)
			switch scenario {
			case "counter-reset":
				newRow = strings.ReplaceAll(row, `"bytes_from_client":100`, `"bytes_from_client":99`)
			case "age-reset":
				newRow = strings.ReplaceAll(row, "14:31:00Z", "14:32:00Z")
			case "bad-post-users":
				newRow = strings.ReplaceAll(row, name, "foreign")
			}
			server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/users":
					gets.Add(1)
					sample := row
					if posts.Load() > 0 {
						sample = newRow
					}
					_, _ = fmt.Fprintf(w, "[%s]", sample)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/reload":
					posts.Add(1)
					changed := name
					if scenario == "wrong-ack" {
						changed = "foreign"
					}
					_, _ = fmt.Fprintf(w, `{"added":[],"changed":[%q],"removed":[],"sessions_closed":1,"final":[]}`, changed)
				default:
					w.WriteHeader(http.StatusBadRequest)
				}
			})}
			defer server.Close()
			go func() { _ = server.Serve(l) }()
			var s InboundSettings
			if err = json.Unmarshal([]byte(d.Settings), &s); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "ineligible-add":
				s.Clients = append(s.Clients, RosterClient{Email: "new@example.invalid", Password: "fixture-new-peer-secret", AllowedIPs: []string{"10.9.0.3"}, Enable: true})
			case "ineligible-config":
				d.Port++
			case "no-op":
			default:
				s.Clients[0].Password = "fixture-rotated-peer-secret"
			}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			d.Settings = string(raw)
			before, after, attempted, err := c.ReloadRoster(ctx, d, time.Now())
			switch scenario {
			case "success":
				if err != nil || !attempted || posts.Load() != 1 || gets.Load() != 3 ||
					!reloadCountersMonotonic(before, after) || c.ReadyGeneration() != gen ||
					c.identity != identity || c.MatchesConfig(oldDraft, time.Now()) || !c.MatchesConfig(d, time.Now()) {
					t.Fatalf("exact same process reload failed: %v", err)
				}
			case "ineligible-add", "ineligible-config", "no-op":
				if err != nil || attempted || posts.Load() != 0 || gets.Load() != 0 ||
					c.ReadyGeneration() != gen || !c.MatchesConfig(oldDraft, time.Now()) {
					t.Fatal("ineligible reload modified owned process")
				}
			default:
				if err == nil || !attempted || posts.Load() != 1 || before.Generation != "" || after.Generation != "" ||
					c.ReadyGeneration() != "" || c.Running() || c.MatchesConfig(d, time.Now()) {
					t.Fatal("uncertain same-binding reload did not fail closed")
				}
				if gone, err := OwnedProcessGone(identity); err != nil || !gone {
					t.Fatalf("prior owned process not stopped: %v", err)
				}
			}
		})
	}
}
