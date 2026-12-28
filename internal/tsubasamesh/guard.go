package tsubasamesh

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"reflect"
)

const (
	guardTable   = "tsubasa_mesh_guard"
	meshTUN      = "tsubmesh0"
	maxGuardJSON = 256 << 10
)

type guardObject map[string]any

func match(left guardObject, right any) guardObject {
	return guardObject{"match": guardObject{"op": "==", "left": left, "right": right}}
}

func meta(key, value string) guardObject {
	return match(guardObject{"meta": guardObject{"key": key}}, value)
}

func payload(protocol, field string, value any) guardObject {
	return match(guardObject{"payload": guardObject{"protocol": protocol, "field": field}}, value)
}

func allowedRule(chain string, expr ...guardObject) guardObject {
	// Normalize the exact nftables JSON representation, including numeric ports.
	rules := append(expr, guardObject{"accept": nil})
	return guardObject{"family": "inet", "table": guardTable, "chain": chain, "expr": rules}
}

// expectedGuard requires an administrator-installed exclusive default-deny
// guard. Only exact UDP underlay tuples and approved local TCP services pass.
func expectedGuard(p Profile) []guardObject {
	var entries []guardObject
	entries = append(entries, guardObject{"family": "inet", "name": guardTable})
	for _, chain := range []string{"input", "output", "forward"} {
		entries = append(entries, guardObject{
			"family": "inet", "table": guardTable, "name": chain,
			"type": "filter", "hook": chain, "prio": 0, "policy": "drop",
		})
	}
	for _, raw := range p.AllowedPeerEndpoints {
		peer, _ := netip.ParseAddrPort(raw)
		entries = append(entries,
			allowedRule("input", meta("iifname", p.WireInterface), payload("ip", "saddr", peer.Addr().String()),
				payload("udp", "sport", int(peer.Port())), payload("udp", "dport", p.ListenPort)),
			allowedRule("output", meta("oifname", p.WireInterface), payload("ip", "daddr", peer.Addr().String()),
				payload("udp", "sport", p.ListenPort), payload("udp", "dport", int(peer.Port()))),
		)
	}
	for _, port := range p.ShareTCPPorts {
		// Stream share uses loopback; packet share may enter the mesh TUN.
		// Neither interface permits other destination ports or forwarding.
		entries = append(entries,
			allowedRule("input", meta("iifname", "lo"), payload("tcp", "dport", port)),
			allowedRule("input", meta("iifname", "lo"), payload("tcp", "sport", port)),
			allowedRule("output", meta("oifname", "lo"), payload("tcp", "dport", port)),
			allowedRule("output", meta("oifname", "lo"), payload("tcp", "sport", port)),
			allowedRule("input", meta("iifname", meshTUN), payload("tcp", "dport", port)),
			allowedRule("output", meta("oifname", meshTUN), payload("tcp", "sport", port)),
		)
	}
	return entries
}

// decodeGuardValue rejects ambiguous keys throughout nested nft expressions.
func decodeGuardValue(d *json.Decoder, depth int) (any, error) {
	bad := errors.New("invalid mesh guard JSON")
	if depth > 32 {
		return nil, bad
	}
	token, err := d.Token()
	if err != nil {
		return nil, bad
	}
	switch token {
	case json.Delim('{'):
		obj := map[string]any{}
		for d.More() {
			key, err := d.Token()
			s, ok := key.(string)
			if err != nil || !ok {
				return nil, bad
			}
			if _, exists := obj[s]; exists {
				return nil, bad
			}
			value, err := decodeGuardValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			obj[s] = value
		}
		if end, err := d.Token(); err != nil || end != json.Delim('}') {
			return nil, bad
		}
		return obj, nil
	case json.Delim('['):
		rows := []any{}
		for d.More() {
			value, err := decodeGuardValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			rows = append(rows, value)
		}
		if end, err := d.Token(); err != nil || end != json.Delim(']') {
			return nil, bad
		}
		return rows, nil
	case json.Delim('}'), json.Delim(']'):
		return nil, bad
	default:
		return token, nil
	}
}

// verifyGuardJSON matches an exclusive ruleset, rejecting arbitrary nftables
// expressions, wildcards, extra tables/chains, NAT, or permissive policies.
func verifyGuardJSON(raw []byte, p Profile) error {
	bad := errors.New("mesh namespace requires the exact administrator-provisioned default-deny guard")
	if len(raw) > maxGuardJSON {
		return bad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	decoded, err := decodeGuardValue(d, 0)
	if err != nil {
		return bad
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return bad
	}
	top, ok := decoded.(map[string]any)
	if !ok || len(top) != 1 {
		return bad
	}
	rows, ok := top["nftables"].([]any)
	if !ok {
		return bad
	}
	expected := expectedGuard(p)
	want := make([]any, 0, len(expected))
	for _, obj := range expected {
		value, err := json.Marshal(obj)
		if err != nil {
			return bad
		}
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.UseNumber()
		result, err := decodeGuardValue(dec, 0)
		if err != nil {
			return bad
		}
		want = append(want, result)
	}
	seenMeta := false
	for _, item := range rows {
		row, ok := item.(map[string]any)
		if !ok || len(row) != 1 {
			return bad
		}
		for key, value := range row {
			if key == "metainfo" {
				if seenMeta {
					return bad
				}
				seenMeta = true
				continue
			}
			if key != "table" && key != "chain" && key != "rule" {
				return bad
			}
			obj, ok := value.(map[string]any)
			if !ok {
				return bad
			}
			// Handles and indexes are allocator metadata, not rule semantics.
			for _, field := range []string{"handle", "index"} {
				if value, exists := obj[field]; exists {
					if _, ok := value.(json.Number); !ok {
						return bad
					}
					delete(obj, field)
				}
			}
			if key == "table" && len(obj) != 2 || key == "chain" && len(obj) != 7 || key == "rule" && len(obj) != 4 {
				return bad
			}
			found := -1
			for i, v := range want {
				if reflect.DeepEqual(v, obj) {
					found = i
					break
				}
			}
			if found < 0 {
				return bad
			}
			want = append(want[:found], want[found+1:]...)
		}
	}
	if len(want) != 0 {
		return bad
	}
	return nil
}

// GuardRules prints the exact rules for an administrator to review and install
// inside the dedicated namespace. It does not execute nft or alter the host.
func GuardRules(p Profile) (string, error) {
	if err := p.Validate(); err != nil {
		return "", err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "table inet %s {\n", guardTable)
	for _, chain := range []string{"input", "output", "forward"} {
		fmt.Fprintf(&b, "  chain %s {\n    type filter hook %s priority 0; policy drop;\n", chain, chain)
		for _, raw := range p.AllowedPeerEndpoints {
			peer, _ := netip.ParseAddrPort(raw)
			switch chain {
			case "input":
				fmt.Fprintf(&b, "    iifname %q ip saddr %s udp sport %d udp dport %d accept\n", p.WireInterface, peer.Addr(), peer.Port(), p.ListenPort)
			case "output":
				fmt.Fprintf(&b, "    oifname %q ip daddr %s udp sport %d udp dport %d accept\n", p.WireInterface, peer.Addr(), p.ListenPort, peer.Port())
			}
		}
		for _, port := range p.ShareTCPPorts {
			switch chain {
			case "input":
				fmt.Fprintf(&b, "    iifname \"lo\" tcp dport %d accept\n    iifname \"lo\" tcp sport %d accept\n    iifname %q tcp dport %d accept\n", port, port, meshTUN, port)
			case "output":
				fmt.Fprintf(&b, "    oifname \"lo\" tcp dport %d accept\n    oifname \"lo\" tcp sport %d accept\n    oifname %q tcp sport %d accept\n", port, port, meshTUN, port)
			}
		}
		b.WriteString("  }\n")
	}
	b.WriteString("}\n")
	return b.String(), nil
}
