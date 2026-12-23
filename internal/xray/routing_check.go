package xray

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	coregeodata "github.com/xtls/xray-core/common/geodata"
	"github.com/xtls/xray-core/infra/conf"

	"github.com/mhsanaei/3x-ui/v3/internal/xray/geodata"
)

// routingRuleKeys are the matchers infra/conf/router.go reads. Ports stay raw because an
// "env:" one only has a value inside the core.
type routingRuleKeys struct {
	Comment     string            `json:"comment"`
	RuleTag     string            `json:"ruleTag"`
	OutboundTag string            `json:"outboundTag"`
	BalancerTag string            `json:"balancerTag"`
	Domain      *conf.StringList  `json:"domain"`
	Domains     *conf.StringList  `json:"domains"`
	IP          conf.StringList   `json:"ip"`
	SourceIP    *conf.StringList  `json:"sourceIP"`
	Source      *conf.StringList  `json:"source"`
	LocalIP     conf.StringList   `json:"localIP"`
	Port        json.RawMessage   `json:"port"`
	SourcePort  json.RawMessage   `json:"sourcePort"`
	LocalPort   json.RawMessage   `json:"localPort"`
	VlessRoute  json.RawMessage   `json:"vlessRoute"`
	Network     conf.NetworkList  `json:"network"`
	User        conf.StringList   `json:"user"`
	InboundTag  conf.StringList   `json:"inboundTag"`
	Protocol    conf.StringList   `json:"protocol"`
	Process     conf.StringList   `json:"process"`
	LocalOS     conf.StringList   `json:"localOS"`
	Attrs       map[string]string `json:"attrs"`
}

// ValidateRouting names the first rule the core would refuse or panic on. It opens no geo file,
// so a database that is not downloaded yet passes; disabled rules never reach the core.
func ValidateRouting(routing []byte) error {
	if len(bytes.TrimSpace(routing)) == 0 {
		return nil
	}
	var section struct {
		Rules []json.RawMessage `json:"rules"`
	}
	if err := json.Unmarshal(routing, &section); err != nil {
		return fmt.Errorf("routing: %w", err)
	}
	tagged := make(map[string]int)
	for i, raw := range section.Rules {
		var panelKeys map[string]any
		if json.Unmarshal(raw, &panelKeys) == nil && panelKeys["enabled"] == false {
			continue
		}
		var rule routingRuleKeys
		err := json.Unmarshal(raw, &rule)
		if err == nil {
			err = rule.check()
		}
		if first, taken := tagged[rule.RuleTag]; err == nil && taken {
			err = fmt.Errorf("ruleTag %q is already used by rule #%d", rule.RuleTag, first)
		}
		if err != nil {
			return fmt.Errorf("routing rule #%d%s: %w", i+1, rule.label(), err)
		}
		if rule.RuleTag != "" {
			tagged[rule.RuleTag] = i + 1
		}
	}
	return nil
}

func (r *routingRuleKeys) label() string {
	name := r.RuleTag
	if name == "" {
		name = r.Comment
	}
	if name == "" {
		return ""
	}
	return " (" + name + ")"
}

// check mirrors parseFieldRule and RoutingRule.BuildCondition, which cannot be called here:
// the first opens geo files and the second panics on a bad attrs pattern.
func (r *routingRuleKeys) check() error {
	if r.OutboundTag == "" && r.BalancerTag == "" {
		return errors.New("it has no outboundTag or balancerTag")
	}
	matchers := len(r.Network) + len(r.User) + len(r.InboundTag) + len(r.Protocol) + len(r.Process) + len(r.LocalOS)

	for _, port := range []struct {
		key   string
		value json.RawMessage
	}{{"port", r.Port}, {"sourcePort", r.SourcePort}, {"localPort", r.LocalPort}, {"vlessRoute", r.VlessRoute}} {
		if len(port.value) == 0 || string(port.value) == "null" {
			continue
		}
		matchers++
		if bytes.Contains(port.value, []byte("env:")) {
			continue
		}
		if err := json.Unmarshal(port.value, new(conf.PortList)); err != nil {
			return fmt.Errorf("%s: %w", port.key, err)
		}
	}

	// The core parses both lists, then builds the matcher of "domains" alone when it is there.
	built := r.Domain
	if r.Domains != nil {
		built = r.Domains
	}
	for _, domains := range []*conf.StringList{r.Domain, r.Domains} {
		if domains == nil {
			continue
		}
		if err := checkRuleDomains(*domains, domains == built); err != nil {
			return err
		}
	}
	if built != nil {
		matchers += len(*built)
	}

	source := r.SourceIP
	if source == nil {
		source = r.Source
	}
	if source == nil {
		source = new(conf.StringList)
	}
	for _, ips := range []struct {
		key    string
		values conf.StringList
	}{{"ip", r.IP}, {"sourceIP", *source}, {"localIP", r.LocalIP}} {
		matchers += len(ips.values)
		plain, err := withoutGeoTokens(ips.key, ips.values, geodata.KindIP, "geoip:", "ext:", "ext-ip:")
		if err != nil {
			return err
		}
		if _, err := coregeodata.ParseIPRules(plain); err != nil {
			return fmt.Errorf("%s: %w", ips.key, err)
		}
	}

	matchers += len(r.Attrs)
	for _, name := range slices.Sorted(maps.Keys(r.Attrs)) {
		if _, err := regexp.Compile(r.Attrs[name]); err != nil {
			return fmt.Errorf("attrs %q: %w", name, err)
		}
	}
	if matchers == 0 {
		return errors.New("it matches nothing, add at least one condition")
	}
	return nil
}

// checkRuleDomains reads a list as the core's parser does; built also compiles its patterns,
// which the core does only for the list it makes a matcher of.
func checkRuleDomains(domains conf.StringList, built bool) error {
	plain, err := withoutGeoTokens("domain", domains, geodata.KindSite, "geosite:", "ext:", "ext-domain:", "ext-site:")
	if err != nil {
		return err
	}
	rules, err := coregeodata.ParseDomainRules(plain, coregeodata.Domain_Substr)
	if err != nil {
		return fmt.Errorf("domain: %w", err)
	}
	if !built {
		return nil
	}
	for _, rule := range rules {
		if custom := rule.GetCustom(); custom.GetType() == coregeodata.Domain_Regex {
			if _, err := regexp.Compile(custom.GetValue()); err != nil {
				return fmt.Errorf("domain: %w", err)
			}
		}
	}
	return nil
}

// withoutGeoTokens checks the spelling of the tokens that name a geo database and returns the
// others, which the core's own parser can take without opening a file.
func withoutGeoTokens(key string, tokens []string, kind geodata.GeoKind, prefixes ...string) ([]string, error) {
	plain := make([]string, 0, len(tokens))
	for _, token := range tokens {
		name := token
		if kind == geodata.KindIP {
			name = strings.TrimLeft(token, "!")
		}
		if !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(name, prefix) }) {
			plain = append(plain, token)
			continue
		}
		if _, err := geodata.ParseReference(token, kind); err != nil {
			return nil, fmt.Errorf("%s %q: %w", key, token, err)
		}
	}
	return plain, nil
}
