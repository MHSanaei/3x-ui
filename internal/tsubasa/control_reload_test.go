package tsubasa

import (
	"context"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const reloadSample = `{"added":["new"],"changed":["changed"],"removed":["removed"],"sessions_closed":2,"final":[{"name":"removed","bytes_from_client":123,"bytes_to_client":456}]}`

func TestControlReloadDecode(t *testing.T) {
	got, err := decodeControlReload([]byte(reloadSample))
	if err != nil || len(got.Added) != 1 || got.Added[0] != "new" ||
		len(got.Changed) != 1 || got.Changed[0] != "changed" ||
		len(got.Removed) != 1 || got.Removed[0] != "removed" ||
		got.SessionsClosed != 2 || len(got.Final) != 1 || got.Final[0].Name != "removed" ||
		got.Final[0].BytesFromClient != 123 || got.Final[0].BytesToClient != 456 {
		t.Fatalf("unexpected parsed reload: %v", err)
	}
	if _, err := decodeControlReload([]byte(`{"added":[],"changed":[],"removed":[],"sessions_closed":0,"final":[]}`)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"unrecognized":          strings.Replace(reloadSample, `"added"`, `"unknown"`, 1),
		"missing":               strings.Replace(reloadSample, `"added":["new"],`, "", 1),
		"null":                  strings.Replace(reloadSample, `["new"]`, "null", 1),
		"duplicate key":         strings.Replace(reloadSample, `"added":["new"]`, `"added":["new"],"added":[]`, 1),
		"duplicate name":        strings.Replace(reloadSample, `["new"]`, `["new","new"]`, 1),
		"overlap":               strings.Replace(reloadSample, `["changed"]`, `["new"]`, 1),
		"invalid name":          strings.Replace(reloadSample, `["new"]`, `["not valid"]`, 1),
		"negative":              strings.Replace(reloadSample, `"sessions_closed":2`, `"sessions_closed":-1`, 1),
		"null counter":          strings.Replace(reloadSample, "123", "null", 1),
		"negative counter":      strings.Replace(reloadSample, "123", "-1", 1),
		"overflow":              strings.Replace(reloadSample, "123", "9223372036854775808", 1),
		"wrong final name":      strings.Replace(reloadSample, `"name":"removed"`, `"name":"changed"`, 1),
		"missing final":         strings.Replace(reloadSample, `[{"name":"removed","bytes_from_client":123,"bytes_to_client":456}]`, "[]", 1),
		"duplicate final field": strings.Replace(reloadSample, `"bytes_to_client":456`, `"bytes_to_client":456,"bytes_to_client":1`, 1),
		"trailing":              reloadSample + "{}",
		"large":                 strings.Repeat(" ", maxControlUsersBody+1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeControlReload([]byte(raw)); err == nil {
				t.Fatal("invalid reload acknowledgement accepted")
			}
		})
	}
}

func TestPostReloadPrivateUnix(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("private control socket requires Linux")
	}
	socket := filepath.Join(t.TempDir(), "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/reload" || r.ContentLength > 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(reloadSample))
	})}
	defer server.Close()
	go func() { _ = server.Serve(listener) }()
	p := &Prepared{SocketPath: socket}
	if got, err := p.PostReload(context.Background()); err != nil || len(got.Final) != 1 {
		t.Fatalf("private POST failed: %v", err)
	}
}
