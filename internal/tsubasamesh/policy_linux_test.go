//go:build linux

package tsubasamesh

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

func ruleAttr(typ uint16, value []byte) []byte {
	n := len(value) + 4
	out := make([]byte, (n+3)&^3)
	binary.NativeEndian.PutUint16(out[:2], uint16(n))
	binary.NativeEndian.PutUint16(out[2:4], typ)
	copy(out[4:], value)
	return out
}

func ruleUint32(v uint32) []byte {
	out := make([]byte, 4)
	binary.NativeEndian.PutUint32(out, v)
	return out
}

func fixturePolicyRule(family uint8, table uint8, priority uint32) []byte {
	b := make([]byte, 12)
	b[0], b[4], b[7] = family, table, unix.FR_ACT_TO_TBL
	binary.NativeEndian.PutUint32(b[8:], unix.FIB_RULE_PERMANENT)
	b = append(b, ruleAttr(unix.FRA_TABLE, ruleUint32(uint32(table)))...)
	b = append(b, ruleAttr(unix.FRA_PRIORITY, ruleUint32(priority))...)
	b = append(b, ruleAttr(unix.FRA_PROTOCOL, []byte{unix.RTPROT_KERNEL})...)
	b = append(b, ruleAttr(unix.FRA_SUPPRESS_PREFIXLEN, ruleUint32(^uint32(0)))...)
	return b
}

func TestExactMeshDefaultPolicyRule(t *testing.T) {
	legit := fixturePolicyRule(unix.AF_INET, unix.RT_TABLE_MAIN, 32766)
	got, err := parseDefaultPolicyRule(legit, unix.AF_INET)
	if err != nil || got != 32766 {
		t.Fatal("standard fixed rule rejected")
	}
	with := func(typ uint16, v []byte) []byte { return append(append([]byte(nil), legit...), ruleAttr(typ, v)...) }
	modified := func(i int, v byte) []byte { b := append([]byte(nil), legit...); b[i] = v; return b }
	for name, row := range map[string][]byte{
		"wrong action":       modified(7, unix.FR_ACT_GOTO),
		"unknown action":     modified(7, 0),
		"source length":      modified(2, 8),
		"destination length": modified(1, 8),
		"inverted":           modified(8, unix.FIB_RULE_INVERT),
		"reserved":           modified(5, 1),
		"unknown selector":   with(unix.FRA_L3MDEV, []byte{1}),
		"mark":               with(unix.FRA_FWMARK, ruleUint32(1)),
		"zero mark explicit": with(unix.FRA_FWMARK, ruleUint32(0)),
		"unknown attr":       with(99, []byte{}),
		"duplicate priority": with(unix.FRA_PRIORITY, ruleUint32(32766)),
		"nested attr":        with(unix.FRA_TABLE|0x8000, ruleUint32(unix.RT_TABLE_MAIN)),
		"truncated":          legit[:len(legit)-1],
		"wrong table":        modified(4, unix.RT_TABLE_DEFAULT),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseDefaultPolicyRule(row, unix.AF_INET); err == nil {
				t.Fatal("invalid policy rule accepted")
			}
		})
	}
	if _, err := parseDefaultPolicyRule(legit, unix.AF_INET6); err == nil {
		t.Fatal("wrong family accepted")
	}
}

func TestMeshDefaultPolicyRuleMetadataAndAlignment(t *testing.T) {
	base := make([]byte, fibRuleHeaderLen)
	base[0], base[4], base[7] = unix.AF_INET6, unix.RT_TABLE_LOCAL, unix.FR_ACT_TO_TBL
	if got, err := parseDefaultPolicyRule(base, unix.AF_INET6); err != nil || got != 0 {
		t.Fatal("kernel local rule with omitted default priority rejected")
	}
	add := func(typ uint16, v []byte) []byte { return append(append([]byte(nil), base...), ruleAttr(typ, v)...) }
	for _, row := range [][]byte{
		add(unix.FRA_PROTOCOL, []byte{unix.RTPROT_UNSPEC}),
		add(unix.FRA_SUPPRESS_IFGROUP, ruleUint32(^uint32(0))),
		add(unix.FRA_TABLE, ruleUint32(unix.RT_TABLE_LOCAL)),
	} {
		if _, err := parseDefaultPolicyRule(row, unix.AF_INET6); err != nil {
			t.Fatal("valid kernel metadata rejected")
		}
	}
	padding := add(unix.FRA_PROTOCOL, []byte{unix.RTPROT_KERNEL})
	padding[len(padding)-1] = 1
	for name, row := range map[string][]byte{
		"short header":               base[:11],
		"zero attribute length":      append(append([]byte(nil), base...), 0, 0, 1, 0),
		"short attribute length":     append(append([]byte(nil), base...), 2, 0, 1, 0),
		"truncated attribute header": append(append([]byte(nil), base...), 1, 2),
		"missing padding":            add(unix.FRA_PROTOCOL, []byte{unix.RTPROT_KERNEL})[:17],
		"nonzero padding":            padding,
		"metadata wrong length":      add(unix.FRA_PROTOCOL, []byte{unix.RTPROT_KERNEL, 0}),
		"unknown protocol metadata":  add(unix.FRA_PROTOCOL, []byte{255}),
		"suppressed default":         add(unix.FRA_SUPPRESS_PREFIXLEN, ruleUint32(0)),
		"suppressed group":           add(unix.FRA_SUPPRESS_IFGROUP, ruleUint32(0)),
		"uid":                        add(unix.FRA_UID_RANGE, make([]byte, 8)),
		"port":                       add(unix.FRA_DPORT_RANGE, make([]byte, 4)),
		"wrong table metadata":       add(unix.FRA_TABLE, ruleUint32(unix.RT_TABLE_MAIN)),
		"wrong priority":             add(unix.FRA_PRIORITY, ruleUint32(32766)),
		"network-order flag":         add(unix.FRA_PRIORITY|0x4000, ruleUint32(0)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseDefaultPolicyRule(row, unix.AF_INET6); err == nil {
				t.Fatal("unsafe rule metadata accepted")
			}
		})
	}
	for _, flag := range []uint32{unix.FIB_RULE_INVERT, 4, 0x80000000} {
		row := append([]byte(nil), base...)
		binary.NativeEndian.PutUint32(row[8:], flag)
		if _, err := parseDefaultPolicyRule(row, unix.AF_INET6); err == nil {
			t.Fatal("unknown rule flag accepted")
		}
	}
}

func TestMeshExactDefaultPolicyRuleSet(t *testing.T) {
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		seen := map[uint32]bool{}
		if defaultPolicyRulesComplete(seen) {
			t.Fatal("empty rule dump accepted")
		}
		local := fixturePolicyRule(family, unix.RT_TABLE_LOCAL, 0)
		main := fixturePolicyRule(family, unix.RT_TABLE_MAIN, 32766)
		fallback := fixturePolicyRule(family, unix.RT_TABLE_DEFAULT, 32767)
		if !acceptDefaultPolicyRule(seen, local, family) || defaultPolicyRulesComplete(seen) {
			t.Fatal("partial rule dump accepted")
		}
		if acceptDefaultPolicyRule(seen, local, family) {
			t.Fatal("duplicate rule priority accepted")
		}
		if !acceptDefaultPolicyRule(seen, main, family) || !defaultPolicyRulesComplete(seen) {
			t.Fatal("mandatory rule pair rejected")
		}
		if !acceptDefaultPolicyRule(seen, fallback, family) || !defaultPolicyRulesComplete(seen) {
			t.Fatal("standard optional default table rejected")
		}
		if acceptDefaultPolicyRule(seen, fallback, family) {
			t.Fatal("duplicate default rule accepted")
		}
		if acceptDefaultPolicyRule(seen, fixturePolicyRule(family, unix.RT_TABLE_MAIN, 10), family) {
			t.Fatal("extra policy rule accepted")
		}
	}
}
