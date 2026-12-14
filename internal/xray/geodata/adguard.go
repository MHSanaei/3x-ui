package geodata

import (
	"bufio"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	core "github.com/xtls/xray-core/common/geodata"
	"google.golang.org/protobuf/proto"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
)

const (
	maxAdGuardBytes    = 16 << 20
	maxAdGuardRules    = 400000
	maxAdGuardPatterns = 2048
)

type adGuardRule struct {
	mask                 string
	exception, important bool
}

func parseAdGuardRule(line string) (rule adGuardRule, disabled bool) {
	mask, exception := strings.CutPrefix(line, "@@")
	body, modifiers, modified := strings.Cut(mask, "$")
	if strings.HasPrefix(mask, "/") {
		// A dollar before the closing slash is part of the expression.
		end := strings.LastIndexByte(mask, '/')
		if end <= 1 || end > 1025 {
			return adGuardRule{}, false
		}
		body = mask[:end+1]
		tail := mask[end+1:]
		modifiers, modified = strings.CutPrefix(tail, "$")
		if tail != "" && !modified {
			return adGuardRule{}, false
		}
	}
	rule = adGuardRule{mask: body, exception: exception}
	if !modified {
		return rule, false
	}
	// Hosts records are not Adblock rules and cannot be disabled by badfilter.
	if strings.ContainsAny(body, " \t") {
		return adGuardRule{}, false
	}
	for modifier := range strings.SplitSeq(modifiers, ",") {
		switch {
		case modifier == "badfilter" && !disabled:
			disabled = true
		case modifier == "important" && !rule.important:
			rule.important = true
		default:
			return adGuardRule{}, false
		}
	}
	return rule, disabled
}

type adGuardPattern struct {
	value string
	kind  core.Domain_Type
}

// CompileAdGuard converts the domain-only subset of a DNS filter into a geosite database.
func CompileAdGuard(r io.Reader) ([]byte, error) {
	limited := &io.LimitedReader{R: r, N: maxAdGuardBytes + 1}
	scanner := bufio.NewScanner(limited)
	// Match badfilter against the original rule text before normalizing hostnames.
	disabled := make(map[adGuardRule]bool)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if strings.ContainsRune(line, '\x00') || strings.HasPrefix(line, "<") {
			return nil, errors.New("expected a text filter list")
		}
		if line == "" || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		rule, badfilter := parseAdGuardRule(line)
		if rule.mask == "" {
			continue
		}
		disabled[rule] = disabled[rule] || badfilter
		if len(disabled) > maxAdGuardRules {
			return nil, errors.New("filter list exceeds 400000 rules")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read filter list: %w", err)
	}
	if limited.N == 0 {
		return nil, errors.New("filter list exceeds 16 MiB")
	}

	blocked := make(map[adGuardPattern]bool)
	allowed := make(map[string]bool)
	patternCount, instructions := 0, 0
	for rule, skip := range disabled {
		if skip {
			continue
		}
		host, kind := adGuardDomain(rule.mask)
		if host == "" {
			continue
		}
		if kind == core.Domain_Regex {
			patternCount++
			if patternCount > maxAdGuardPatterns {
				return nil, errors.New("filter list exceeds 2048 wildcard or regular expression rules")
			}
			size := adGuardRegexSize(host)
			if size == 0 || size > 4096 {
				continue
			}
			instructions += size
			if instructions > 131072 {
				return nil, errors.New("filter list exceeds the regular expression complexity limit")
			}
		}
		if rule.exception {
			allowed[host] = allowed[host] || rule.important
		} else {
			pattern := adGuardPattern{host, kind}
			blocked[pattern] = blocked[pattern] || rule.important
		}
	}

	// Avoid blocking exceptions covered by a broader suffix.
	for host, important := range allowed {
		for parent := parentDomain(host); parent != ""; parent = parentDomain(parent) {
			pattern := adGuardPattern{parent, core.Domain_Domain}
			if important || !blocked[pattern] {
				delete(blocked, pattern)
			}
		}
	}
	site := &core.GeoSite{}
	digest := sha256.New()
	patterns := slices.Collect(maps.Keys(blocked))
	slices.SortFunc(patterns, func(a, b adGuardPattern) int {
		if a.value == b.value {
			return int(a.kind - b.kind)
		}
		return strings.Compare(a.value, b.value)
	})
	for _, pattern := range patterns {
		if len(allowed) > 0 && adGuardAllowed(pattern.value, allowed, blocked[pattern]) {
			continue
		}
		site.Domain = append(site.Domain, &core.Domain{Type: pattern.kind, Value: pattern.value})
		digest.Write([]byte{byte(pattern.kind)})
		_, _ = io.WriteString(digest, pattern.value)
	}
	if len(site.Domain) == 0 {
		return nil, errors.New("filter list has no supported blocking rules")
	}
	// Xray's matcher cache is keyed by file and category, even across hot reloads.
	site.Code = fmt.Sprintf("BLOCK-%X", digest.Sum(nil)[:12])
	return proto.Marshal(&core.GeoSiteList{Entry: []*core.GeoSite{site}})
}

func parentDomain(host string) string {
	_, parent, _ := strings.Cut(host, ".")
	return parent
}

func adGuardAllowed(host string, allowed map[string]bool, important bool) bool {
	for ; host != ""; host = parentDomain(host) {
		if priority, ok := allowed[host]; ok && (priority || !important) {
			return true
		}
	}
	return false
}

func adGuardDomain(line string) (string, core.Domain_Type) {
	if strings.HasPrefix(line, "/") {
		return "(?i)" + line[1:len(line)-1], core.Domain_Regex
	}
	kind := core.Domain_Full
	if strings.ContainsAny(line, " \t") {
		before, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(before)
		if len(fields) != 2 || (fields[0] != "0.0.0.0" && fields[0] != "127.0.0.1" && fields[0] != "::") {
			return "", 0
		}
		line = fields[1]
	} else {
		var start string
		switch {
		case strings.HasPrefix(line, "||"):
			start, line = `(?:^|\.)`, line[2:]
		case strings.HasPrefix(line, "|"):
			start, line = "^", line[1:]
		}
		body := strings.TrimSuffix(strings.TrimSuffix(line, "|"), "^")
		anchored := body != line
		if strings.Contains(body, "*") || (start != "" && !anchored) || (start == "" && anchored) {
			return adGuardMask(body, start, anchored), core.Domain_Regex
		}
		if start == `(?:^|\.)` {
			kind = core.Domain_Domain
		}
		line = body
	}
	host := strings.ToLower(strings.TrimSuffix(line, "."))
	if !strings.Contains(host, ".") || strings.Trim(host, "0123456789.") == "" {
		return "", 0
	}
	if normalized, err := netsafe.NormalizeHost(host); err != nil || normalized != host || strings.Contains(host, ":") {
		return "", 0
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > 63 {
			return "", 0
		}
	}
	return host, kind
}

var adGuardMaskChars = regexp.MustCompile(`^[a-z0-9.*-]+$`)

// AdGuard's star can span labels. Escape all other characters before
// translating the mask, and never turn a URL path into a hostname rule.
func adGuardMask(mask, start string, anchored bool) string {
	if len(mask) > 253 || strings.Trim(mask, "*.") == "" {
		return ""
	}
	mask = strings.ToLower(mask)
	if !adGuardMaskChars.MatchString(mask) {
		return ""
	}
	pattern := start + strings.ReplaceAll(regexp.QuoteMeta(mask), `\*`, ".*")
	if anchored {
		pattern += "$"
	}
	return pattern
}

// Count expanded instructions because short counted repetitions can build large
// matchers. Xray uses Go's regexp engine with the same syntax flags.
func adGuardRegexSize(pattern string) int {
	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return 0
	}
	program, err := syntax.Compile(re.Simplify())
	if err != nil {
		return 0
	}
	return len(program.Inst)
}
