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

// Internal only. Lower this to a regex after applying literal exceptions.
const adGuardSubdomains core.Domain_Type = -1

type adGuardPattern struct {
	value string
	kind  core.Domain_Type
}

// AdGuardStats describes the inputs and resulting matchers for one successful import.
type AdGuardStats struct {
	Code     string `json:"code"`
	Accepted int    `json:"accepted"`
	Skipped  int    `json:"skipped"`
	Active   int    `json:"active"`
}

// CompileAdGuard emits one geosite category, empty when supported rules leave no active blocks.
func CompileAdGuard(r io.Reader) ([]byte, AdGuardStats, error) {
	var stats AdGuardStats
	lines := 0
	limited := &io.LimitedReader{R: r, N: maxAdGuardBytes + 1}
	scanner := bufio.NewScanner(limited)
	// Match badfilter against the original rule text before normalizing hostnames.
	disabled := make(map[adGuardRule]bool)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if strings.ContainsRune(line, '\x00') || strings.HasPrefix(line, "<") {
			return nil, stats, errors.New("expected a text filter list")
		}
		if line == "" || strings.HasPrefix(line, "!") || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "[") {
			continue
		}
		lines++
		rule, badfilter := parseAdGuardRule(line)
		if rule.mask == "" {
			continue
		}
		disabled[rule] = disabled[rule] || badfilter
		if len(disabled) > maxAdGuardRules {
			return nil, stats, errors.New("filter list exceeds 400000 rules")
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, stats, fmt.Errorf("read filter list: %w", err)
	}
	if limited.N == 0 {
		return nil, stats, errors.New("filter list exceeds 16 MiB")
	}

	blocked := make(adGuardRules)
	allowed := make(adGuardRules)
	var budget adGuardRegexBudget
	for rule, skip := range disabled {
		if skip {
			continue
		}
		pattern, err := rule.pattern(&budget)
		if err != nil {
			return nil, stats, err
		}
		if pattern.value == "" {
			continue
		}
		rules := blocked
		if rule.exception {
			rules = allowed
		}
		rules[pattern] = rules[pattern] || rule.important
	}

	// Count distinct enabled rules, including exceptions, before resolving overlaps.
	stats.Accepted = len(blocked) + len(allowed)
	stats.Skipped = lines - stats.Accepted
	if stats.Accepted == 0 {
		// Only validate disabled masks when they are the sole evidence of a real list.
		recognized := false
		for rule, skip := range disabled {
			if !skip {
				continue
			}
			pattern, err := rule.pattern(&budget)
			if err != nil {
				return nil, stats, err
			}
			recognized = recognized || pattern.value != ""
		}
		if !recognized {
			return nil, stats, errors.New("filter list has no supported rules")
		}
	}
	if err := blocked.except(allowed, &budget); err != nil {
		return nil, stats, err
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
		site.Domain = append(site.Domain, &core.Domain{Type: pattern.kind, Value: pattern.value})
		digest.Write([]byte{byte(pattern.kind)})
		_, _ = io.WriteString(digest, pattern.value)
	}
	// Xray's matcher cache is keyed by file and category, even across hot reloads.
	site.Code = adGuardCategory(digest.Sum(nil))
	stats.Code, stats.Active = site.Code, len(site.Domain)
	data, err := proto.Marshal(&core.GeoSiteList{Entry: []*core.GeoSite{site}})
	return data, stats, err
}

func (r adGuardRule) pattern(budget *adGuardRegexBudget) (adGuardPattern, error) {
	host, kind := adGuardDomain(r.mask)
	if host != "" && kind == core.Domain_Regex {
		if ok, err := budget.accept(host); !ok {
			return adGuardPattern{}, err
		}
	}
	return adGuardPattern{host, kind}, nil
}

func adGuardCategory(sum []byte) string { return fmt.Sprintf("BLOCK-%X", sum[:12]) }

var emptyAdGuardCategory = strings.ToLower(adGuardCategory(sha256.New().Sum(nil)))

func parentDomain(host string) string {
	_, parent, _ := strings.Cut(host, ".")
	return parent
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
		if start == `(?:^|\.)` && anchored && strings.HasPrefix(body, "*.") && strings.Count(body, "*") == 1 {
			if base, k := adGuardDomain("||" + body[2:] + "^"); base != "" && k == core.Domain_Domain {
				return base, adGuardSubdomains
			}
		}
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

type adGuardRegexBudget struct {
	count, instructions int
}

func (b *adGuardRegexBudget) accept(pattern string) (bool, error) {
	b.count++
	if b.count > maxAdGuardPatterns {
		return false, errors.New("filter list exceeds 2048 wildcard or regular expression rules")
	}
	size := adGuardRegexSize(pattern)
	if size == 0 || size > 4096 {
		return false, nil
	}
	b.instructions += size
	if b.instructions > 131072 {
		return false, errors.New("filter list exceeds the regular expression complexity limit")
	}
	return true, nil
}
