package geodata

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	core "github.com/xtls/xray-core/common/geodata"
)

type adGuardRules map[adGuardPattern]bool

func (rules adGuardRules) overrides(pattern adGuardPattern, important bool) bool {
	priority, exists := rules[pattern]
	return exists && (priority || !important)
}

type adGuardException struct {
	re        *regexp.Regexp
	important bool
}

// Apply exceptions inside this list. An earlier "direct" route would also
// bypass unrelated lists and the administrator's own routing rules.
func (blocked adGuardRules) except(allowed adGuardRules, budget *adGuardRegexBudget) error {
	var expressions []adGuardException
	children := make(map[string][]adGuardPattern)
	for pattern, priority := range allowed {
		if pattern.kind == core.Domain_Regex {
			expressions = append(expressions, adGuardException{regexp.MustCompile(pattern.value), priority})
			continue
		}
		for parent := parentDomain(pattern.value); parent != ""; parent = parentDomain(parent) {
			_, suffix := blocked[adGuardPattern{parent, core.Domain_Domain}]
			_, subdomains := blocked[adGuardPattern{parent, adGuardSubdomains}]
			if suffix || subdomains {
				children[parent] = append(children[parent], pattern)
			}
		}
	}

	const maxComparisons = 16_000_000
	comparisons := 0
	rewrites := make(adGuardRules)
	for pattern, important := range blocked {
		if allowed.overrides(pattern, important) {
			delete(blocked, pattern)
			continue
		}
		if pattern.kind == core.Domain_Regex {
			if len(allowed) == 0 {
				continue
			}
			// RE2 cannot subtract arbitrary expressions. Omit a conflicting mask
			// when it would block an explicit exception.
			re := regexp.MustCompile(pattern.value)
			comparisons += len(allowed)
			if comparisons > maxComparisons {
				return errors.New("too many AdGuard pattern comparisons")
			}
			for exception, priority := range allowed {
				if (exception.kind == core.Domain_Full || exception.kind == core.Domain_Domain) && (priority || !important) && re.MatchString(exception.value) {
					delete(blocked, pattern)
					break
				}
			}
			continue
		}
		host := pattern.value
		if allowed.includesDomain(host, important) {
			delete(blocked, pattern)
			continue
		}
		comparisons += len(expressions)
		if comparisons > maxComparisons {
			return errors.New("too many AdGuard pattern comparisons")
		}
		if matchesException(expressions, host, important) {
			delete(blocked, pattern)
			continue
		}
		if pattern.kind == core.Domain_Full {
			continue
		}
		exact := pattern.kind == adGuardSubdomains || allowed.overrides(adGuardPattern{host, core.Domain_Full}, important)
		if allowed.overrides(adGuardPattern{host, adGuardSubdomains}, important) {
			delete(blocked, pattern)
			if !exact {
				rewrites[adGuardPattern{host, core.Domain_Full}] = important
			}
			continue
		}
		var exclude suffixExclusions
		for _, child := range children[host] {
			if important && !allowed[child] {
				continue
			}
			relative := strings.TrimSuffix(child.value, "."+host)
			if !exclude.add(relative, child.kind) {
				return errors.New("AdGuard suffix exceptions too complex")
			}
		}
		if exact || exclude.count > 0 {
			delete(blocked, pattern)
			re := exclude.pattern(host, exact)
			ok, err := budget.accept(re)
			if err != nil {
				return err
			}
			if !ok {
				return errors.New("AdGuard suffix exceptions too complex")
			}
			rewrites[adGuardPattern{re, core.Domain_Regex}] = important
		}
	}
	maps.Copy(blocked, rewrites)
	return nil
}

func (rules adGuardRules) includesDomain(host string, important bool) bool {
	for name := host; name != ""; name = parentDomain(name) {
		if rules.overrides(adGuardPattern{name, core.Domain_Domain}, important) ||
			(name != host && rules.overrides(adGuardPattern{name, adGuardSubdomains}, important)) {
			return true
		}
	}
	return false
}

func matchesException(expressions []adGuardException, host string, important bool) bool {
	for _, exception := range expressions {
		if (exception.important || !important) && exception.re.MatchString(host) {
			return true
		}
	}
	return false
}

// Walk the literal names right-to-left. Each branch accepts the first
// differing character, which expresses a suffix exclusion without lookahead.
type suffixExclusions struct {
	children      map[byte]*suffixExclusions
	exact, suffix bool
	count         int
}

func (root *suffixExclusions) add(host string, kind core.Domain_Type) bool {
	node := root
	for i := len(host) - 1; i >= 0; i-- {
		if node.children == nil {
			node.children = make(map[byte]*suffixExclusions)
		}
		c := host[i]
		if node.children[c] == nil {
			root.count++
			if root.count > 512 {
				return false
			}
			node.children[c] = new(suffixExclusions)
		}
		node = node.children[c]
	}
	node.exact = node.exact || kind != adGuardSubdomains
	node.suffix = node.suffix || kind != core.Domain_Full
	return true
}

func (node *suffixExclusions) pattern(host string, excludeApex bool) string {
	prefix := ".+"
	if node.count > 0 {
		prefix = node.alternatives()
	}
	prefix = "(?:" + prefix + `\.)`
	if !excludeApex {
		prefix += "?"
	}
	return "^" + prefix + regexp.QuoteMeta(host) + "$"
}

func (node *suffixExclusions) alternatives() string {
	if len(node.children) == 0 && !node.suffix {
		return ".+"
	}
	var choices []string
	keys := slices.Sorted(maps.Keys(node.children))
	// A suffix exception also excludes any remaining prefix ending in a dot.
	if node.suffix && !slices.Contains(keys, byte('.')) {
		keys = append(keys, '.')
	}
	for _, c := range keys {
		if c == '.' && node.suffix {
			continue
		}
		choices = append(choices, node.children[c].alternatives()+regexp.QuoteMeta(string(c)))
	}
	choices = append(choices, ".*[^"+strings.ReplaceAll(string(keys), "-", `\-`)+"]")
	pattern := "(?:" + strings.Join(choices, "|") + ")"
	if !node.exact {
		pattern += "?"
	}
	return pattern
}
