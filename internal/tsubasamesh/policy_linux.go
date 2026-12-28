//go:build linux

package tsubasamesh

import (
	"encoding/binary"
	"errors"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const fibRuleHeaderLen = 12

// parseDefaultPolicyRule rejects all selectors and non-table actions directly
// from fib_rule_hdr; netlink.RuleList drops action and unknown attributes.
func parseDefaultPolicyRule(raw []byte, family uint8) (uint32, error) {
	bad := errors.New("unexpected mesh policy rule")
	if len(raw) < fibRuleHeaderLen || raw[0] != family || raw[1] != 0 || raw[2] != 0 || raw[3] != 0 ||
		raw[5] != 0 || raw[6] != 0 || raw[7] != unix.FR_ACT_TO_TBL ||
		binary.NativeEndian.Uint32(raw[8:12])&^uint32(unix.FIB_RULE_PERMANENT) != 0 {
		return 0, bad
	}
	table := uint32(raw[4])
	var priority uint32
	seen := map[uint16]bool{}
	attrs := raw[fibRuleHeaderLen:]
	for len(attrs) > 0 {
		if len(attrs) < 4 {
			return 0, bad
		}
		n := int(binary.NativeEndian.Uint16(attrs[0:2]))
		typ := binary.NativeEndian.Uint16(attrs[2:4])
		if n < 4 || n > len(attrs) || seen[typ] {
			return 0, bad
		}
		seen[typ] = true
		v := attrs[4:n]
		switch typ {
		case unix.FRA_TABLE:
			if len(v) != 4 || binary.NativeEndian.Uint32(v) != table {
				return 0, bad
			}
		case unix.FRA_PRIORITY:
			if len(v) != 4 {
				return 0, bad
			}
			priority = binary.NativeEndian.Uint32(v)
		case unix.FRA_PROTOCOL:
			if len(v) != 1 || v[0] != unix.RTPROT_UNSPEC && v[0] != unix.RTPROT_KERNEL {
				return 0, bad
			}
		case unix.FRA_SUPPRESS_PREFIXLEN, unix.FRA_SUPPRESS_IFGROUP:
			if len(v) != 4 || binary.NativeEndian.Uint32(v) != ^uint32(0) {
				return 0, bad
			}
		default:
			return 0, bad
		}
		aligned := (n + 3) &^ 3
		if aligned > len(attrs) {
			return 0, bad
		}
		for _, pad := range attrs[n:aligned] {
			if pad != 0 {
				return 0, bad
			}
		}
		attrs = attrs[aligned:]
	}
	switch {
	case priority == 0 && table == unix.RT_TABLE_LOCAL:
	case priority == 32766 && table == unix.RT_TABLE_MAIN:
	case priority == 32767 && table == unix.RT_TABLE_DEFAULT:
	default:
		return 0, bad
	}
	return priority, nil
}

func acceptDefaultPolicyRule(seen map[uint32]bool, row []byte, family uint8) bool {
	priority, err := parseDefaultPolicyRule(row, family)
	if err != nil || seen[priority] {
		return false
	}
	seen[priority] = true
	return true
}

func defaultPolicyRulesComplete(seen map[uint32]bool) bool {
	return seen[0] && seen[32766]
}

// verifyDefaultPolicyRules reads one bounded kernel dump per address family
// on the already locked namespace launcher thread; interrupted dumps fail.
func verifyDefaultPolicyRules() error {
	bad := errors.New("unexpected mesh policy rules")
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		req := nl.NewNetlinkRequest(unix.RTM_GETRULE, unix.NLM_F_DUMP)
		req.AddData(&nl.RtMsg{RtMsg: unix.RtMsg{Family: family}})
		seen := map[uint32]bool{}
		var invalid bool
		err := req.ExecuteIter(unix.NETLINK_ROUTE, unix.RTM_NEWRULE, func(row []byte) bool {
			if !acceptDefaultPolicyRule(seen, row, family) {
				invalid = true
				return false
			}
			return true
		})
		if err != nil || invalid || !defaultPolicyRulesComplete(seen) {
			return bad
		}
	}
	return nil
}
