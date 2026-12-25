package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// xrayPreflightReason renders the fixed, secret-free reason for a failed
// preflight config test. The category message never quotes configuration or
// core output. When the core rejected the candidate, one provable fact is
// added: geodata the candidate actively names but that is absent from the
// effective asset folder and outside the panel's on-demand downloads. Only
// allowlisted filenames are rendered verbatim; custom names collapse into a
// count so untrusted strings never reach a diagnostic.
func xrayPreflightReason(err error, cfg *xray.Config) string {
	category := xray.ConfigTestRejected
	var failure *xray.ConfigTestFailure
	if errors.As(err, &failure) {
		category = failure.Category
	}
	if category != xray.ConfigTestRejected {
		return category.String()
	}
	if detail := xrayMissingGeodataDetail(cfg); detail != "" {
		return category.String() + "; the asset folder is missing geodata it names: " + detail
	}
	return category.String()
}

// xrayMissingGeodataDetail names the candidate's missing geodata. Allowlisted
// filenames join the detail verbatim; every other missing asset is counted
// without its name.
func xrayMissingGeodataDetail(cfg *xray.Config) string {
	named := xrayNamedGeodata(cfg)
	var known []string
	unnamed := 0
	for name := range named {
		if xrayAssetExists(name) || fetchedOnDemand(name) {
			continue
		}
		if _, allowlisted := geofileAllowlist[name]; allowlisted {
			known = append(known, name)
		} else {
			unnamed++
		}
	}
	slices.Sort(known)
	if unnamed == 1 {
		known = append(known, "1 unnamed custom asset")
	} else if unnamed > 1 {
		known = append(known, fmt.Sprintf("%d unnamed custom assets", unnamed))
	}
	return strings.Join(known, ", ")
}

// xrayNamedGeodata walks the candidate's routing, DNS, transport, outbound and
// sniffing JSON for geodata the core would load during the config test:
// explicit ext assets and the default databases behind geoip:/geosite:
// tokens. The geodata schedule section is not walked — an asset only listed
// there is not in use, and an unused asset must not be reported as missing.
func xrayNamedGeodata(cfg *xray.Config) map[string]struct{} {
	named := map[string]struct{}{}
	add := func(name string) {
		if name != "" {
			named[name] = struct{}{}
		}
	}
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for _, field := range value {
				visit(field)
			}
		case []any:
			for _, entry := range value {
				visit(entry)
			}
		case string:
			prefix, rule, found := strings.Cut(value, ":")
			if !found {
				return
			}
			// The core strips any leading "!" of a rule before it reads the prefix.
			switch strings.ToLower(strings.TrimLeft(prefix, "!")) {
			case "ext", "ext-ip", "ext-domain", "ext-site":
				if name, _, ok := strings.Cut(rule, ":"); ok {
					add(name)
				}
			case "geoip":
				add("geoip.dat")
			case "geosite":
				add("geosite.dat")
			}
		}
	}
	scan := func(raw []byte) {
		var value any
		if json.Unmarshal(raw, &value) == nil {
			visit(value)
		}
	}
	if cfg == nil {
		return named
	}
	for _, raw := range [][]byte{cfg.RouterConfig, cfg.DNSConfig, cfg.Transport, cfg.OutboundConfigs} {
		scan(raw)
	}
	for _, inbound := range cfg.InboundConfigs {
		scan(inbound.StreamSettings)
		// domainsExcluded and ipsExcluded take the same geo tokens as a routing rule.
		scan(inbound.Sniffing)
	}
	return named
}
