package tsubasamesh

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const (
	maxBody = 512 << 10
	maxRows = 128
)

var (
	ErrInvalidMap     = errors.New("invalid Tsubasa mesh map")
	ErrUnsafeTopology = errors.New("Tsubasa mesh topology is outside the managed policy")
)

// Status is a reduced administrator view of the local map, not proof of
// remote reachability or distributed revocation. No invitation key, endpoint,
// route prefix, or raw control response is included.
type Status struct {
	SelfID  string    `json:"selfId"`
	Digest  string    `json:"digest"`
	Nodes   []Node    `json:"nodes"`
	Pending []Pending `json:"pending"`
}

type Node struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Role          string `json:"role"`
	Active        bool   `json:"active"`
	Revoked       bool   `json:"revoked"`
	Local         bool   `json:"local"`
	SharedTCPPort int    `json:"sharedTcpPort,omitempty"`
}

type Pending struct {
	ID            string    `json:"id"`
	Role          string    `json:"role"`
	ExpiresAt     time.Time `json:"expiresAt"`
	SharedTCPPort int       `json:"sharedTcpPort,omitempty"`
}

type grant struct {
	Of   string
	What string
}
type mapNode struct {
	Node
	rank   int
	issuer string
	grants []grant
}
type mapPending struct {
	Pending
	grants []grant
}
type meshMap struct {
	Status
	nodes   []mapNode
	pending []mapPending
}

func validID(s string) bool {
	if len(s) != 16 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validName(s string) bool {
	if len(s) == 0 || len(s) > 63 || validID(s) || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// Validate selected exact field spelling and reject duplicate fields; additive
// fields are ignored but never exposed to callers.
func object(raw []byte) (map[string]json.RawMessage, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	start, e := d.Token()
	if e != nil || start != json.Delim('{') {
		return nil, ErrInvalidMap
	}
	m := map[string]json.RawMessage{}
	for d.More() {
		tok, e := d.Token()
		k, ok := tok.(string)
		if e != nil || !ok || m[k] != nil || len(m) >= 64 {
			return nil, ErrInvalidMap
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil, ErrInvalidMap
		}
		m[k] = v
	}
	end, e := d.Token()
	if e != nil || end != json.Delim('}') {
		return nil, ErrInvalidMap
	}
	if _, e = d.Token(); !errors.Is(e, io.EOF) {
		return nil, ErrInvalidMap
	}
	return m, nil
}

func required[T any](m map[string]json.RawMessage, k string, out *T) bool {
	raw := m[k]
	return raw != nil && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) && json.Unmarshal(raw, out) == nil
}

func grants(raw json.RawMessage) ([]grant, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil || len(rows) > 1 {
		return nil, ErrUnsafeTopology
	}
	out := make([]grant, 0, len(rows))
	for _, row := range rows {
		m, e := object(row)
		var g grant
		if e != nil || !required(m, "of", &g.Of) || !validName(g.Of) || !required(m, "what", &g.What) {
			return nil, ErrInvalidMap
		}
		if _, ok := tcpPort(g.What); !ok {
			return nil, ErrUnsafeTopology
		}
		out = append(out, g)
	}
	return out, nil
}

func tcpPort(s string) (int, bool) {
	if !strings.HasPrefix(s, ":") {
		return 0, false
	}
	n, e := strconv.Atoi(s[1:])
	return n, e == nil && n > 0 && n <= 65535 && s == ":"+strconv.Itoa(n)
}

func role(can string, guest bool, in string) (string, bool, bool, error) {
	if can == "out" && in == "" {
		return "revoked", false, true, nil
	}
	if in != "" {
		a, e := netip.ParseAddr(in)
		if e != nil || !a.Is4() || !a.IsPrivate() {
			return "", false, false, ErrUnsafeTopology
		}
	}
	switch {
	case can == "relay,open,admit" && !guest:
		return "anchor", in != "", false, nil
	case can == "relay" && !guest:
		return "relay", in != "", false, nil
	case can == "" && guest:
		return "guest", in != "", false, nil
	default:
		return "", false, false, ErrUnsafeTopology
	}
}

func decodeMap(body []byte) (meshMap, error) {
	var out meshMap
	if len(body) > maxBody {
		return out, ErrInvalidMap
	}
	m, e := object(body)
	var rows, asks []json.RawMessage
	if e != nil || !required(m, "self", &out.SelfID) || !validID(out.SelfID) || !required(m, "digest", &out.Digest) || !validID(out.Digest) ||
		!required(m, "nodes", &rows) || rows == nil || len(rows) > maxRows || !required(m, "invitations", &asks) || asks == nil || len(asks) > maxRows {
		return out, ErrInvalidMap
	}
	seen := map[string]bool{}
	names := map[string]bool{}
	out.Nodes = make([]Node, 0, len(rows))
	out.Pending = make([]Pending, 0, len(asks))
	for _, raw := range rows {
		r, e := object(raw)
		var n mapNode
		var can, in string
		var behind []string
		var guest bool
		if e != nil || !required(r, "id", &n.ID) || !validID(n.ID) || seen[n.ID] || !required(r, "name", &n.Name) || !validName(n.Name) ||
			!required(r, "can", &can) || !required(r, "inside", &in) || !required(r, "rank", &n.rank) || n.rank < 1 || !required(r, "by", &n.issuer) ||
			!required(r, "guest", &guest) || !required(r, "behind", &behind) || len(behind) != 0 {
			return out, ErrInvalidMap
		}
		n.Role, n.Active, n.Revoked, e = role(can, guest, in)
		if e != nil {
			return out, e
		}
		n.grants, e = grants(r["only"])
		if e != nil {
			return out, e
		}
		if n.Revoked && len(n.grants) != 0 {
			return out, ErrUnsafeTopology
		}
		if !n.Revoked && names[n.Name] {
			return out, ErrUnsafeTopology
		}
		if !n.Revoked {
			names[n.Name] = true
		}
		seen[n.ID] = true
		n.Local = n.ID == out.SelfID
		if len(n.grants) == 1 {
			n.SharedTCPPort, _ = tcpPort(n.grants[0].What)
		}
		out.nodes = append(out.nodes, n)
		out.Nodes = append(out.Nodes, n.Node)
	}
	for _, raw := range asks {
		r, e := object(raw)
		var p mapPending
		var can, until string
		var guest bool
		if e != nil || !required(r, "id", &p.ID) || !validID(p.ID) || seen[p.ID] || !required(r, "can", &can) || !required(r, "until", &until) || !required(r, "guest", &guest) {
			return out, ErrInvalidMap
		}
		// Both supported releases omit the invitation marker in the displayed rights.
		switch {
		case can == "relay" && !guest:
			p.Role = "relay"
		case can == "" && guest:
			p.Role = "guest"
		default:
			return out, ErrUnsafeTopology
		}
		p.ExpiresAt, e = time.Parse(time.RFC3339, until)
		if e != nil {
			return out, ErrInvalidMap
		}
		p.grants, e = grants(r["only"])
		if e != nil {
			return out, e
		}
		if len(p.grants) == 1 {
			p.SharedTCPPort, _ = tcpPort(p.grants[0].What)
		}
		seen[p.ID] = true
		out.pending = append(out.pending, p)
		out.Pending = append(out.Pending, p.Pending)
	}
	return out, nil
}

func (m meshMap) validate(expected string, allowed map[int]bool) error {
	if m.SelfID != expected {
		return ErrUnsafeTopology
	}
	var anchor *mapNode
	for i := range m.nodes {
		n := &m.nodes[i]
		if n.Local {
			anchor = n
		}
	}
	if anchor == nil || !anchor.Active || anchor.Revoked || anchor.Role != "anchor" || anchor.rank != 1 || anchor.issuer != "" || len(anchor.grants) != 0 {
		return ErrUnsafeTopology
	}
	check := func(role string, g []grant) bool {
		if role == "relay" {
			return len(g) == 0
		}
		if role != "guest" || len(g) != 1 || g[0].Of != anchor.Name {
			return false
		}
		port, ok := tcpPort(g[0].What)
		return ok && allowed[port]
	}
	for _, n := range m.nodes {
		if n.Local || n.Revoked {
			continue
		}
		if !n.Active || n.issuer != anchor.Name || !check(n.Role, n.grants) {
			return ErrUnsafeTopology
		}
	}
	for _, p := range m.pending {
		if !check(p.Role, p.grants) {
			return ErrUnsafeTopology
		}
	}
	return nil
}
