package tsubasa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxControlUsers     = 64
	maxControlUsersBody = 64 << 10
	controlUsersTimeout = time.Second
)

// ControlUser is a validated sample of cumulative upstream tunnel counters.
// These are wire traffic counts (excluding outer datagram wrapping), not an
// application's byte count or a quota. Since is upstream's peer-add time,
// not a unique process or counter-generation identifier.
type ControlUser struct {
	Name                           string
	Sessions, Flows                int64
	BytesFromClient, BytesToClient int64
	Since                          time.Time
}

// ReadUsers reads the fixed, read-only endpoint on this managed instance's
// private control socket. The caller must associate the sample with the
// exact owned process generation and roster before accounting any traffic.
func (p *Prepared) ReadUsers(ctx context.Context) ([]ControlUser, error) {
	if ctx == nil {
		return nil, errors.New("missing Tsubasa user-counter context")
	}
	if p == nil || !filepath.IsAbs(p.SocketPath) || len(p.SocketPath) >= 104 ||
		strings.IndexByte(p.SocketPath, 0) >= 0 {
		return nil, errors.New("invalid Tsubasa private control socket")
	}
	dialer := &net.Dialer{Timeout: controlUsersTimeout}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", p.SocketPath)
		},
		DisableKeepAlives:      true,
		DisableCompression:     true,
		ResponseHeaderTimeout:  controlUsersTimeout,
		MaxResponseHeaderBytes: 8 << 10,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		Timeout:   controlUsersTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v1/users", nil)
	if err != nil {
		return nil, errors.New("could not prepare Tsubasa user-counter request")
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Tsubasa user-counter request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("Tsubasa user-counter endpoint rejected request")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxControlUsersBody+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("could not read Tsubasa user counters")
	}
	return decodeControlUsers(body)
}

// Decode only the currently supported v1 schema. Unlike an ordinary struct
// unmarshal, token parsing rejects duplicate fields and missing/null values.
// Errors deliberately do not include names, URLs, raw fields or JSON errors.
func decodeControlUsers(body []byte) ([]ControlUser, error) {
	bad := errors.New("malformed Tsubasa user-counter response")
	if len(body) > maxControlUsersBody {
		return nil, errors.New("Tsubasa user-counter response exceeds size limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('[') {
		return nil, bad
	}
	out := make([]ControlUser, 0)
	seenNames := make(map[string]struct{})
	for decoder.More() {
		if len(out) >= maxControlUsers {
			return nil, errors.New("Tsubasa user-counter response exceeds peer limit")
		}
		token, err := decoder.Token()
		if err != nil || token != json.Delim('{') {
			return nil, bad
		}
		row := ControlUser{}
		fields := make(map[string]struct{}, 6)
		for decoder.More() {
			token, err := decoder.Token()
			field, ok := token.(string)
			if err != nil || !ok {
				return nil, bad
			}
			if _, duplicate := fields[field]; duplicate {
				return nil, bad
			}
			fields[field] = struct{}{}
			switch field {
			case "name", "since":
				var value *string
				if err := decoder.Decode(&value); err != nil || value == nil {
					return nil, bad
				}
				if field == "name" {
					if !validName.MatchString(*value) {
						return nil, bad
					}
					row.Name = *value
				} else {
					since, err := time.Parse(time.RFC3339, *value)
					_, offset := since.Zone()
					if err != nil || since.IsZero() || since.Unix() <= 0 || offset != 0 {
						return nil, bad
					}
					row.Since = since.UTC()
				}
			case "sessions", "flows", "bytes_from_client", "bytes_to_client":
				// Upstream bytes are uint64; the panel's counters are signed
				// int64. Never wrap an unrepresentable or negative sample.
				var value *int64
				if err := decoder.Decode(&value); err != nil || value == nil || *value < 0 {
					return nil, bad
				}
				switch field {
				case "sessions":
					if *value > math.MaxInt32 {
						return nil, bad
					}
					row.Sessions = *value
				case "flows":
					if *value > math.MaxInt32 {
						return nil, bad
					}
					row.Flows = *value
				case "bytes_from_client":
					row.BytesFromClient = *value
				case "bytes_to_client":
					row.BytesToClient = *value
				}
			default:
				// Do not silently treat an unreviewed schema as trusted.
				return nil, bad
			}
		}
		token, err = decoder.Token()
		if err != nil || token != json.Delim('}') || len(fields) != 6 {
			return nil, bad
		}
		if _, duplicate := seenNames[row.Name]; duplicate {
			return nil, bad
		}
		seenNames[row.Name] = struct{}{}
		out = append(out, row)
	}
	token, err = decoder.Token()
	if err != nil || token != json.Delim(']') {
		return nil, bad
	}
	// Reject trailing JSON or junk; whitespace alone is accepted.
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, bad
	}
	return out, nil
}
