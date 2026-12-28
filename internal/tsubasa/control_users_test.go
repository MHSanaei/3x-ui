package tsubasa

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const controlUserRow = `{"name":"peer_123","sessions":2,"flows":3,"bytes_from_client":100,"bytes_to_client":200,"since":"2026-12-28T14:31:00Z"}`

func TestControlUsersDecode(t *testing.T) {
	second := strings.ReplaceAll(controlUserRow, "peer_123", "peer_456")
	second = strings.ReplaceAll(second, `"sessions":2`, `"sessions":0`)
	second = strings.ReplaceAll(second, `"flows":3`, `"flows":1`)
	users, err := decodeControlUsers([]byte("[" + controlUserRow + "," + second + "]\n"))
	if err != nil || len(users) != 2 {
		t.Fatalf("official user-counter shape rejected: %v", err)
	}
	since := time.Date(2026, 12, 28, 14, 31, 0, 0, time.UTC)
	u := users[0]
	if u.Name != "peer_123" || u.Sessions != 2 || u.Flows != 3 ||
		u.BytesFromClient != 100 || u.BytesToClient != 200 || !u.Since.Equal(since) {
		t.Fatal("decoded wrong per-peer user counters")
	}
	// An idle/sleeping peer can have open flows but zero live sessions.
	if users[1].Name != "peer_456" || users[1].Sessions != 0 || users[1].Flows != 1 {
		t.Fatal("lost sleeping peer's flow count")
	}
	if rows, err := decodeControlUsers([]byte("[]")); err != nil || len(rows) != 0 {
		t.Fatal("empty well-formed snapshot rejected")
	}
	maxRow := strings.ReplaceAll(controlUserRow, `"bytes_from_client":100`, `"bytes_from_client":9223372036854775807`)
	if _, err := decodeControlUsers([]byte("[" + maxRow + "]")); err != nil {
		t.Fatal("maximum signed representable byte counter rejected")
	}
}

func TestControlUsersRejectMalformed(t *testing.T) {
	wrap := func(row string) string { return "[" + row + "]" }
	cases := map[string]string{
		"null array":           "null",
		"object":               "{}",
		"nonobject row":        "[1]",
		"null row":             "[null]",
		"partial response":     "[" + controlUserRow,
		"trailing data":        wrap(controlUserRow) + " []",
		"unknown field":        wrap(strings.Replace(controlUserRow, "}", `,"extra":"sensitive-marker"}`, 1)),
		"duplicate name field": wrap(strings.Replace(controlUserRow, "}", `,"name":"peer_456"}`, 1)),
		"duplicate byte field": wrap(strings.Replace(controlUserRow, "}", `,"bytes_from_client":999}`, 1)),
		"duplicate peer":       "[" + controlUserRow + "," + controlUserRow + "]",
		"empty name":           wrap(strings.Replace(controlUserRow, "peer_123", "", 1)),
		"invalid name":         wrap(strings.Replace(controlUserRow, "peer_123", "bad name", 1)),
		"missing byte count":   wrap(strings.Replace(controlUserRow, `"bytes_from_client":100,`, "", 1)),
		"missing sessions":     wrap(strings.Replace(controlUserRow, `"sessions":2,`, "", 1)),
		"missing since":        wrap(strings.Replace(controlUserRow, `,"since":"2026-12-28T14:31:00Z"`, "", 1)),
		"null name":            wrap(strings.Replace(controlUserRow, `"peer_123"`, "null", 1)),
		"null count":           wrap(strings.Replace(controlUserRow, `"bytes_from_client":100`, `"bytes_from_client":null`, 1)),
		"negative count":       wrap(strings.Replace(controlUserRow, `"bytes_from_client":100`, `"bytes_from_client":-1`, 1)),
		"overflow count":       wrap(strings.Replace(controlUserRow, `"bytes_to_client":200`, `"bytes_to_client":9223372036854775808`, 1)),
		"float count":          wrap(strings.Replace(controlUserRow, `"bytes_from_client":100`, `"bytes_from_client":1.5`, 1)),
		"string count":         wrap(strings.Replace(controlUserRow, `"bytes_from_client":100`, `"bytes_from_client":"100"`, 1)),
		"negative sessions":    wrap(strings.Replace(controlUserRow, `"sessions":2`, `"sessions":-1`, 1)),
		"overflow flows":       wrap(strings.Replace(controlUserRow, `"flows":3`, `"flows":2147483648`, 1)),
		"bad since":            wrap(strings.Replace(controlUserRow, "2026-12-28T14:31:00Z", "invalid", 1)),
		"non UTC since":        wrap(strings.Replace(controlUserRow, "2026-12-28T14:31:00Z", "2026-12-28T14:31:00+08:00", 1)),
		"zero since":           wrap(strings.Replace(controlUserRow, "2026-12-28T14:31:00Z", "0001-01-01T00:00:00Z", 1)),
		"oversize":             strings.Repeat(" ", maxControlUsersBody+1),
	}
	tooMany := make([]string, maxControlUsers+1)
	for i := range tooMany {
		tooMany[i] = strings.Replace(controlUserRow, "peer_123", fmt.Sprintf("peer_%d", i), 1)
	}
	cases["too many peers"] = "[" + strings.Join(tooMany, ",") + "]"
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			users, err := decodeControlUsers([]byte(body))
			if err == nil || users != nil {
				t.Fatal("malformed counter response did not fail closed")
			}
			if strings.Contains(err.Error(), "sensitive-marker") || strings.Contains(err.Error(), "peer_123") {
				t.Fatal("control payload escaped through error")
			}
		})
	}
}

func TestReadControlUsersUnix(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("managed control socket uses Linux")
	}
	for _, tc := range []struct {
		name        string
		handle      http.HandlerFunc
		wantSuccess bool
		cancelEarly bool
	}{
		{
			name: "official response", wantSuccess: true,
			handle: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[" + controlUserRow + "]")) },
		},
		{
			name: "non-OK",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("sensitive-marker"))
			},
		},
		{
			name:   "redirect",
			handle: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/unrelated", http.StatusFound) },
		},
		{
			name: "oversize body",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(strings.Repeat(" ", maxControlUsersBody+1)))
			},
		},
		{
			name: "deadline", cancelEarly: true,
			handle: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "control.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			var unexpected atomic.Bool
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/users" || r.URL.RawQuery != "" {
					unexpected.Store(true)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				tc.handle(w, r)
			}), ReadHeaderTimeout: time.Second}
			go func() { _ = srv.Serve(listener) }()
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if tc.cancelEarly {
				cancel()
				ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
			}
			defer cancel()
			users, err := (&Prepared{SocketPath: socket}).ReadUsers(ctx)
			if tc.wantSuccess {
				if err != nil || len(users) != 1 {
					t.Fatalf("unable to read valid Unix control response: %v", err)
				}
			} else if err == nil || users != nil || strings.Contains(err.Error(), "sensitive-marker") {
				t.Fatal("invalid Unix control response did not fail closed")
			}
			if unexpected.Load() {
				t.Fatal("control request was redirected or changed")
			}
		})
	}
}
