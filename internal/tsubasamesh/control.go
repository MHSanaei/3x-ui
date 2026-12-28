package tsubasamesh

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrMutationUncertain = errors.New("Tsubasa mesh mutation outcome uncertain; inspect status before taking further action")
	ErrPendingInvitation = errors.New("Tsubasa mesh already has a pending invitation")
)

// Control is bound to one previously provisioned anchor, one private socket,
// and an externally enforced allowlist of local TCP services. Lifecycle must
// hold its profile lock and verify the socket belongs to the owned isolated
// process; this API does not create namespaces or authenticate imported state.
type Control struct {
	mu        sync.Mutex
	dir       string
	expected  string
	allowed   map[int]bool
	uncertain bool
	request   func(context.Context, string, any) ([]byte, error)
}

// OpenControl permits only a private managed path, one pinned genesis ID, and
// local service ports. The owner must guarantee these ports bind to approved
// isolated services (not host/panel endpoints). No user-supplied socket path.
func OpenControl(profileDir, expectedSelfID string, allowedTCPPorts []int) (*Control, error) {
	if !validID(expectedSelfID) || len(allowedTCPPorts) > 32 || validateMeshStateDir(profileDir) != nil || len(filepath.Join(profileDir, "control.sock")) >= 104 {
		return nil, ErrUnsafeTopology
	}
	c := &Control{dir: profileDir, expected: expectedSelfID, allowed: map[int]bool{}}
	for _, p := range allowedTCPPorts {
		if p < 1 || p > 65535 || c.allowed[p] {
			return nil, ErrUnsafeTopology
		}
		c.allowed[p] = true
	}
	c.request = c.call
	return c, nil
}

func (c *Control) call(ctx context.Context, method string, body any) ([]byte, error) {
	socket := filepath.Join(c.dir, "control.sock")
	if ctx == nil || validateMeshStateDir(c.dir) != nil || validateMeshSocket(socket) != nil {
		return nil, ErrUnsafeTopology
	}
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return nil, ErrInvalidMap
		}
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", socket) }, DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8 << 10, ResponseHeaderTimeout: 5 * time.Second}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/v1/map", bytes.NewReader(data))
	if err != nil {
		return nil, ErrInvalidMap
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Tsubasa mesh control request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("Tsubasa mesh control request rejected")
	}
	value, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(value) > maxBody {
		return nil, ErrInvalidMap
	}
	return value, nil
}

func (c *Control) read(ctx context.Context) (meshMap, error) {
	if ctx == nil || c == nil || c.request == nil {
		return meshMap{}, ErrUnsafeTopology
	}
	b, e := c.request(ctx, http.MethodGet, nil)
	if e != nil {
		return meshMap{}, e
	}
	m, e := decodeMap(b)
	if e != nil {
		return meshMap{}, e
	}
	return m, m.validate(c.expected, c.allowed)
}

func (c *Control) Status(ctx context.Context) (Status, error) {
	if c == nil {
		return Status{}, ErrUnsafeTopology
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	m, e := c.read(ctx)
	if e != nil {
		return Status{}, e
	}
	return m.Status, nil
}

// Invitation is a one-time secret result, never to be stored or logged. The
// caller must return Line only in the explicitly requested no-store response.
type Invitation struct {
	Pending
	Line string `json:"line"`
}

// String prevents accidental token disclosure in standard formatting.
func (i Invitation) String() string   { return "Tsubasa mesh invitation (secret omitted)" }
func (i Invitation) GoString() string { return i.String() }

type ask struct {
	Do   string
	Who  string  `json:",omitempty"`
	Can  string  `json:",omitempty"`
	Only []grant `json:",omitempty"`
}

func (c *Control) InviteRelay(ctx context.Context) (Invitation, error) {
	return c.invite(ctx, 0)
}

func (c *Control) ShareTCP(ctx context.Context, port int) (Invitation, error) {
	if c == nil || port < 1 || !c.allowed[port] {
		return Invitation{}, ErrUnsafeTopology
	}
	return c.invite(ctx, port)
}

func (c *Control) invite(ctx context.Context, port int) (Invitation, error) {
	if c == nil {
		return Invitation{}, ErrUnsafeTopology
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uncertain {
		return Invitation{}, ErrMutationUncertain
	}
	before, e := c.read(ctx)
	if e != nil {
		return Invitation{}, e
	}
	if len(before.pending) > 0 {
		return Invitation{}, ErrPendingInvitation
	}
	if len(before.nodes) >= maxRows {
		return Invitation{}, ErrUnsafeTopology
	}
	a := ask{Do: "invite", Can: "relay"}
	role := "relay"
	if port > 0 {
		a = ask{Do: "share", Only: []grant{{Of: c.expected, What: ":" + strconv.Itoa(port)}}}
		role = "guest"
	}
	raw, e := c.request(ctx, http.MethodPost, a)
	// Never retry transport or decoding failure; upstream may have applied it.
	if e != nil {
		return Invitation{}, c.markUncertain()
	}
	m, e := object(raw)
	var line string
	if e != nil || len(m) != 1 || !required(m, "Line", &line) || !validLine(line, role) {
		return Invitation{}, c.markUncertain()
	}
	after, e := c.read(ctx)
	if e != nil || len(after.pending) != 1 || after.Digest == before.Digest || !unchangedNodes(before, after, "") {
		return Invitation{}, c.markUncertain()
	}
	p := after.pending[0]
	now := time.Now()
	if p.Role != role || p.SharedTCPPort != port || !p.ExpiresAt.After(now) || p.ExpiresAt.After(now.Add(24*time.Hour+time.Minute)) {
		return Invitation{}, c.markUncertain()
	}
	return Invitation{Pending: p.Pending, Line: line}, nil
}

func validLine(s, role string) bool {
	prefix := "tsubasa-join:"
	if role == "guest" {
		prefix = "tsubasa-share:"
	}
	if len(s) < 32 || len(s) > 16384 || !strings.HasPrefix(s, prefix) {
		return false
	}
	payload := strings.TrimPrefix(s, prefix)
	for _, r := range payload {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_' {
			return false
		}
	}
	b, e := base64.RawURLEncoding.Strict().DecodeString(payload)
	return e == nil && len(b) >= 52
}
func (c *Control) markUncertain() error { c.uncertain = true; return ErrMutationUncertain }

// Revoke confirms a leaf target's exact stable ID and observes the local
// revoked tombstone. This does not assert remote convergence. No automatic
// retries, cascades, names, or arbitrary rights/route changes are permitted.
func (c *Control) Revoke(ctx context.Context, nodeID string) error {
	if c == nil || !validID(nodeID) || nodeID == c.expected {
		return ErrUnsafeTopology
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.uncertain {
		return ErrMutationUncertain
	}
	before, e := c.read(ctx)
	if e != nil {
		return e
	}
	target := false
	for _, n := range before.nodes {
		if n.ID == nodeID && n.Active && !n.Revoked {
			target = true
		}
	}
	if !target {
		return ErrUnsafeTopology
	}
	// The complete managed policy allows only direct anchor-issued relay/guest
	// nodes with no admit right, so there are no descendants to cascade.
	raw, e := c.request(ctx, http.MethodPost, ask{Do: "out", Who: nodeID})
	if e != nil {
		return c.markUncertain()
	}
	m, e := object(raw)
	if e != nil || len(m) != 0 {
		return c.markUncertain()
	}
	after, e := c.read(ctx)
	if e != nil || after.Digest == before.Digest || !unchangedNodes(before, after, nodeID) {
		return c.markUncertain()
	}
	for _, n := range after.nodes {
		if n.ID == nodeID && n.Revoked && !n.Active {
			return nil
		}
	}
	return c.markUncertain()
}

// Only the specified leaf may change its certificate view during revoke.
// During an invitation no existing member may change. Connection telemetry
// is deliberately not part of this comparison.
func unchangedNodes(before, after meshMap, except string) bool {
	if len(before.nodes) != len(after.nodes) {
		return false
	}
	for _, old := range before.nodes {
		if old.ID == except {
			continue
		}
		found := false
		for _, n := range after.nodes {
			if n.ID == old.ID && n.Node == old.Node && n.rank == old.rank && n.issuer == old.issuer {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
