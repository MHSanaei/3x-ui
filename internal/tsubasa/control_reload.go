package tsubasa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

const reloadTimeout = 5 * time.Second

type ControlFinalCounter struct {
	Name                           string
	BytesFromClient, BytesToClient int64
}

type ControlReloadResult struct {
	Added, Changed, Removed []string
	SessionsClosed          int64
	Final                   []ControlFinalCounter
}

// PostReload requests exactly one upstream roster reload. The caller must have
// atomically replaced the owned peers file and stop the core on any error.
func (p *Prepared) PostReload(ctx context.Context) (ControlReloadResult, error) {
	var empty ControlReloadResult
	if ctx == nil || p == nil || !filepath.IsAbs(p.SocketPath) ||
		len(p.SocketPath) >= 104 || strings.IndexByte(p.SocketPath, 0) >= 0 {
		return empty, errors.New("invalid Tsubasa private reload socket")
	}
	dialer := &net.Dialer{Timeout: reloadTimeout}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", p.SocketPath)
		},
		DisableKeepAlives: true, DisableCompression: true,
		ResponseHeaderTimeout: reloadTimeout, MaxResponseHeaderBytes: 8 << 10,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr, Timeout: reloadTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/v1/reload", nil)
	if err != nil {
		return empty, errors.New("could not prepare Tsubasa reload")
	}
	resp, err := client.Do(req)
	if err != nil {
		return empty, errors.New("Tsubasa reload request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return empty, errors.New("Tsubasa reload request rejected")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxControlUsersBody+1))
	if err != nil {
		return empty, errors.New("could not read Tsubasa reload response")
	}
	return decodeControlReload(body)
}

func strictControlObject(body []byte, required ...string) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(body))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, false
	}
	allowed := make(map[string]bool, len(required))
	for _, key := range required {
		allowed[key] = true
	}
	fields := make(map[string]json.RawMessage, len(required))
	for d.More() {
		t, err = d.Token()
		key, ok := t.(string)
		if err != nil || !ok || !allowed[key] || fields[key] != nil {
			return nil, false
		}
		var raw json.RawMessage
		if err = d.Decode(&raw); err != nil || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil, false
		}
		fields[key] = raw
	}
	t, err = d.Token()
	if err != nil || t != json.Delim('}') || len(fields) != len(required) {
		return nil, false
	}
	_, err = d.Token()
	return fields, errors.Is(err, io.EOF)
}

func reloadNames(raw json.RawMessage, all map[string]bool) ([]string, bool) {
	var names []string
	if json.Unmarshal(raw, &names) != nil || names == nil || len(names) > maxControlUsers {
		return nil, false
	}
	for _, name := range names {
		if !validName.MatchString(name) || all[name] {
			return nil, false
		}
		all[name] = true
	}
	return names, true
}

func decodeControlReload(body []byte) (ControlReloadResult, error) {
	var out ControlReloadResult
	bad := errors.New("malformed Tsubasa reload response")
	if len(body) > maxControlUsersBody {
		return out, bad
	}
	fields, ok := strictControlObject(body, "added", "changed", "removed", "sessions_closed", "final")
	if !ok {
		return out, bad
	}
	all := make(map[string]bool)
	if out.Added, ok = reloadNames(fields["added"], all); !ok {
		return ControlReloadResult{}, bad
	}
	if out.Changed, ok = reloadNames(fields["changed"], all); !ok {
		return ControlReloadResult{}, bad
	}
	if out.Removed, ok = reloadNames(fields["removed"], all); !ok {
		return ControlReloadResult{}, bad
	}
	if json.Unmarshal(fields["sessions_closed"], &out.SessionsClosed) != nil || out.SessionsClosed < 0 {
		return ControlReloadResult{}, bad
	}
	var final []json.RawMessage
	if json.Unmarshal(fields["final"], &final) != nil || final == nil || len(final) != len(out.Removed) {
		return ControlReloadResult{}, bad
	}
	removed := make(map[string]bool, len(out.Removed))
	for _, name := range out.Removed {
		removed[name] = true
	}
	for _, row := range final {
		f, ok := strictControlObject(row, "name", "bytes_from_client", "bytes_to_client")
		if !ok {
			return ControlReloadResult{}, bad
		}
		var counter ControlFinalCounter
		if json.Unmarshal(f["name"], &counter.Name) != nil || !removed[counter.Name] ||
			json.Unmarshal(f["bytes_from_client"], &counter.BytesFromClient) != nil || counter.BytesFromClient < 0 ||
			json.Unmarshal(f["bytes_to_client"], &counter.BytesToClient) != nil || counter.BytesToClient < 0 {
			return ControlReloadResult{}, bad
		}
		delete(removed, counter.Name)
		out.Final = append(out.Final, counter)
	}
	if len(removed) != 0 {
		return ControlReloadResult{}, bad
	}
	return out, nil
}
