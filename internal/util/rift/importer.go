package rift

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	yaml "github.com/goccy/go-yaml"
	"github.com/goccy/go-yaml/ast"
	yamllexer "github.com/goccy/go-yaml/lexer"
	yamlparser "github.com/goccy/go-yaml/parser"
	yamltoken "github.com/goccy/go-yaml/token"

	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
)

// ImportResult carries the converted routing/DNS config plus a human-readable summary.
type ImportResult struct {
	DetectedFormat string               `json:"detectedFormat" example:"happ_json"`
	Routing        *RemoteRoutingConfig `json:"routing,omitempty"`
	DNS            *RemoteDNSConfig     `json:"dns,omitempty"`
	Stats          string               `json:"stats" example:"Standard: 2 direct, 1 proxy, 1 block, 2 IPs + DNS"`
	Warnings       []string             `json:"warnings,omitempty"`
}

// flexStringList accepts a JSON string array or a comma/newline-delimited string.
type flexStringList []string

func (f *flexStringList) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		*f = nil
		return nil
	}
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		*f = out
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		parts := strings.FieldsFunc(single, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';'
		})
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		*f = out
		return nil
	}
	return errors.New("expected string array or delimited string")
}

// flexBool accepts a JSON boolean or a string ("true"/"false"/"1"/"0").
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	if strings.TrimSpace(string(data)) == "null" {
		*b = false
		return nil
	}
	var v bool
	if err := json.Unmarshal(data, &v); err == nil {
		*b = flexBool(v)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		lower := strings.ToLower(strings.TrimSpace(s))
		switch lower {
		case "true", "1":
			*b = true
			return nil
		case "false", "0", "":
			*b = false
			return nil
		default:
			return fmt.Errorf("invalid boolean string %q", s)
		}
	}
	return errors.New("expected boolean or boolean string")
}

type happImportDoc struct {
	Name              string         `json:"Name"`
	RouteOrder        string         `json:"RouteOrder"`
	RouteOrderL       string         `json:"routeOrder"`
	RouteOrderS       string         `json:"route_order"`
	DirectSites       flexStringList `json:"DirectSites"`
	ProxySites        flexStringList `json:"ProxySites"`
	BlockSites        flexStringList `json:"BlockSites"`
	DirectIp          flexStringList `json:"DirectIp"`
	ProxyIp           flexStringList `json:"ProxyIp"`
	BlockIp           flexStringList `json:"BlockIp"`
	DirectL           flexStringList `json:"directSites"`
	ProxyL            flexStringList `json:"proxySites"`
	BlockL            flexStringList `json:"blockSites"`
	DirectIpL         flexStringList `json:"directIp"`
	ProxyIpL          flexStringList `json:"proxyIp"`
	BlockIpL          flexStringList `json:"blockIp"`
	DirectS           flexStringList `json:"direct_sites"`
	ProxyS            flexStringList `json:"proxy_sites"`
	BlockS            flexStringList `json:"block_sites"`
	DirectIpS         flexStringList `json:"direct_ip"`
	ProxyIpS          flexStringList `json:"proxy_ip"`
	BlockIpS          flexStringList `json:"block_ip"`
	RemoteDns         string         `json:"RemoteDns"`
	DirectDns         string         `json:"DirectDns"`
	RemoteDnsS        string         `json:"remote_dns"`
	DirectDnsS        string         `json:"direct_dns"`
	RemoteDNSDomain   string         `json:"RemoteDNSDomain"`
	RemoteDNSIP       string         `json:"RemoteDNSIP"`
	DomesticDNSDomain string         `json:"DomesticDNSDomain"`
	DomesticDNSIP     string         `json:"DomesticDNSIP"`
	GlobalProxy       flexBool       `json:"GlobalProxy"`
	GlobalProxyS      flexBool       `json:"global_proxy"`
}

type clashImportGroup struct {
	Name     string   `yaml:"name"`
	Type     string   `yaml:"type"`
	Filter   string   `yaml:"filter"`
	Proxies  []string `yaml:"proxies"`
	Interval int      `yaml:"interval"`
}

type clashImportDoc struct {
	ProxyGroups []clashImportGroup `yaml:"proxy-groups"`
	Rules       []string           `yaml:"rules"`
	DNS         *struct {
		EnhancedMode      string         `yaml:"enhanced-mode"`
		DefaultNameserver []string       `yaml:"default-nameserver"`
		Nameserver        []string       `yaml:"nameserver"`
		NameserverPolicy  map[string]any `yaml:"nameserver-policy"`
	} `yaml:"dns"`
}

// NormalizeGitHubBlobURL converts a GitHub web blob URL to its raw.githubusercontent.com equivalent.
func NormalizeGitHubBlobURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	if strings.EqualFold(u.Host, "github.com") {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 5 && parts[2] == "blob" {
			return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s/%s",
				parts[0], parts[1], parts[3], strings.Join(parts[4:], "/"))
		}
	}
	return raw
}

// ImportRoutingSource accepts a public HTTPS URL, a happ://routing/onadd/... deeplink,
// a Happ DEFAULT.JSON document, a Clash/Mihomo YAML config, or a Rift RemoteConfig JSON.
func ImportRoutingSource(ctx context.Context, raw string) (*ImportResult, error) {
	input := strings.TrimSpace(raw)
	if input == "" {
		return nil, errors.New("import source is empty")
	}
	if len(input) > MaxRemoteConfigBytes*2 {
		return nil, fmt.Errorf("import source exceeds %d byte limit", MaxRemoteConfigBytes*2)
	}

	if strings.HasPrefix(strings.ToLower(input), "https://") {
		fetchURL := NormalizeGitHubBlobURL(input)
		if err := ValidatePublicHTTPSURL(fetchURL); err != nil {
			return nil, fmt.Errorf("invalid import URL: %w", err)
		}
		body, err := fetchPublicText(ctx, fetchURL, MaxRemoteConfigBytes*2)
		if err != nil {
			return nil, err
		}
		input = strings.TrimSpace(body)
	}

	// 1. happ://routing/onadd/<base64> (standard base64 may contain '/')
	if strings.HasPrefix(strings.ToLower(input), "happ://routing/") {
		payloadB64, ok := extractHappRoutingPayload(input)
		if !ok {
			return nil, errors.New("malformed happ://routing deeplink")
		}
		decoded, err := DecodeBase64Flexible(payloadB64)
		if err != nil {
			return nil, fmt.Errorf("failed to decode happ deeplink: %w", err)
		}
		res, err := parseHappJSON(decoded)
		if err != nil {
			return nil, err
		}
		res.DetectedFormat = "happ_deeplink"
		return res, nil
	}

	// 2. JSON: either Rift RemoteConfig or Happ DEFAULT.JSON
	if strings.HasPrefix(input, "{") {
		res, isRift, err := tryParseRiftJSON([]byte(input))
		if isRift {
			return res, err
		}
		return parseHappJSON([]byte(input))
	}

	// 3. Clash / Mihomo YAML (or raw Clash rule lines)
	return parseClashYAML(input)
}

func fetchPublicText(ctx context.Context, rawURL string, maxBytes int64) (string, error) {
	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: &http.Transport{DialContext: netsafe.SSRFGuardedDialContext},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return ValidatePublicHTTPSURL(req.URL.String())
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "3x-ui-rift-importer/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("remote server returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", err
	}
	if int64(len(data)) > maxBytes {
		return "", fmt.Errorf("remote file exceeds %d byte limit", maxBytes)
	}
	return string(data), nil
}

func tryParseRiftJSON(data []byte) (*ImportResult, bool, error) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(data, &probe) != nil {
		return nil, false, nil
	}
	_, hasRouting := probe["routing"]
	_, hasVersion := probe["version"]
	if !hasRouting && !hasVersion {
		return nil, false, nil
	}
	rc, err := ValidateRemoteConfigJSON(string(data), MaxRemoteConfigBytes)
	if err != nil {
		return nil, true, fmt.Errorf("invalid Rift RemoteConfig JSON: %w", err)
	}
	if rc == nil || (rc.Routing == nil && rc.DNS == nil) {
		return nil, true, errors.New("Rift RemoteConfig JSON contains neither routing nor dns")
	}
	return &ImportResult{
		DetectedFormat: "rift_json",
		Routing:        rc.Routing,
		DNS:            rc.DNS,
		Stats:          "Imported Rift RemoteConfig JSON",
	}, true, nil
}

func parseHappJSON(data []byte) (*ImportResult, error) {
	var doc happImportDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid Happ JSON: %w", err)
	}
	direct := dedupeCleanAll(mergeSlices(doc.DirectSites, doc.DirectL, doc.DirectS))
	proxy := dedupeCleanAll(mergeSlices(doc.ProxySites, doc.ProxyL, doc.ProxyS))
	block := dedupeCleanAll(mergeSlices(doc.BlockSites, doc.BlockL, doc.BlockS))
	directIPs := dedupeCleanAll(mergeSlices(doc.DirectIp, doc.DirectIpL, doc.DirectIpS))
	proxyIPs := dedupeCleanAll(mergeSlices(doc.ProxyIp, doc.ProxyIpL, doc.ProxyIpS))
	blockIPs := dedupeCleanAll(mergeSlices(doc.BlockIp, doc.BlockIpL, doc.BlockIpS))

	total := len(direct) + len(proxy) + len(block) + len(directIPs) + len(proxyIPs) + len(blockIPs)
	if total == 0 {
		return nil, errors.New("JSON contains no Happ routing rules (DirectSites/ProxySites/BlockSites/DirectIp/ProxyIp/BlockIp)")
	}
	if total > MaxRules {
		return nil, fmt.Errorf("imported Happ rules (%d) exceed Rift limit (%d)", total, MaxRules)
	}

	routeOrder := firstNonEmpty(doc.RouteOrder, doc.RouteOrderL, doc.RouteOrderS, "block-proxy-direct")

	std := &StandardRoutingConfig{
		RouteOrder: routeOrder,
		Direct:     direct,
		Proxy:      proxy,
		Block:      block,
		DirectIPs:  directIPs,
		ProxyIPs:   proxyIPs,
		BlockIPs:   blockIPs,
	}

	remoteDNS := firstNonEmpty(doc.RemoteDNSDomain, doc.RemoteDNSIP, doc.RemoteDns, doc.RemoteDnsS)
	directDNS := firstNonEmpty(doc.DomesticDNSDomain, doc.DomesticDNSIP, doc.DirectDns, doc.DirectDnsS)
	var dnsCfg *RemoteDNSConfig
	if remoteDNS != "" || directDNS != "" {
		dnsCfg = &RemoteDNSConfig{
			Remote: remoteDNS,
			Direct: directDNS,
		}
		if err := ValidateDNS(dnsCfg); err != nil {
			return nil, fmt.Errorf("imported Happ DNS failed validation: %w", err)
		}
	}

	var warnings []string
	if bool(doc.GlobalProxy) || bool(doc.GlobalProxyS) {
		warnings = append(warnings, "GlobalProxy=true is not mapped into Standard routing; set Default routing mode to Global in General tab if desired")
	}

	stats := fmt.Sprintf("Standard: %d direct, %d proxy, %d block, %d IPs",
		len(direct), len(proxy), len(block), len(directIPs)+len(proxyIPs)+len(blockIPs))
	if dnsCfg != nil {
		stats += " + DNS"
	}

	return &ImportResult{
		DetectedFormat: "happ_json",
		Routing: &RemoteRoutingConfig{
			Standard: std,
		},
		DNS:      dnsCfg,
		Stats:    stats,
		Warnings: warnings,
	}, nil
}

func mergeSlices(lists ...[]string) []string {
	total := 0
	for _, l := range lists {
		total += len(l)
	}
	out := make([]string, 0, total)
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func extractHappRoutingPayload(raw string) (string, bool) {
	rest := raw[len("happ://routing/"):]
	// Format is happ://routing/<action>/<base64>; split only on the first '/'.
	slash := strings.IndexByte(rest, '/')
	if slash < 0 || slash+1 >= len(rest) {
		return "", false
	}
	payload := strings.TrimSpace(rest[slash+1:])
	if payload == "" {
		return "", false
	}
	return payload, true
}

var nonIDChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func slugGroupID(name string, idx int) string {
	s := strings.ToLower(strings.TrimSpace(nonIDChars.ReplaceAllString(name, "_")))
	s = strings.Trim(s, "_")
	if s == "" {
		s = fmt.Sprintf("group_%d", idx+1)
	}
	if reservedGroupIDs[s] {
		s = "grp_" + s
	}
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

func normalizeClashDNSDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "geosite:") || strings.HasPrefix(lower, "domain:") ||
		strings.HasPrefix(lower, "full:") || strings.HasPrefix(lower, "regexp:") {
		return s
	}
	if strings.HasPrefix(s, "+.") {
		return "domain:" + strings.TrimPrefix(s, "+.")
	}
	if strings.HasPrefix(s, "*.") {
		return "domain:" + strings.TrimPrefix(s, "*.")
	}
	return "full:" + s
}

func firstDNSServerFromAny(v any) string {
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	case []any:
		for _, item := range val {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

const (
	maxYAMLAliasRefs = 64
	maxYAMLDepth     = 32
)

// checkYAMLFlowNesting rejects deeply nested flow collections in O(N) using go-yaml's own flat lexer.
func checkYAMLFlowNesting(text string, maxDepth int) error {
	tokens := yamllexer.Tokenize(text)
	depth := 0
	for _, tk := range tokens {
		switch tk.Type {
		case yamltoken.SequenceStartType, yamltoken.MappingStartType:
			depth++
			if depth > maxDepth {
				return fmt.Errorf("Clash YAML exceeds maximum nesting depth (%d)", maxDepth)
			}
		case yamltoken.SequenceEndType, yamltoken.MappingEndType:
			if depth > 0 {
				depth--
			}
		}
	}
	return nil
}

type yamlAliasGuard struct {
	anchorDepth int
	nodeDepth   int
	anchors     int
	aliases     int
	err         error
}

func (g *yamlAliasGuard) Visit(node ast.Node) ast.Visitor {
	if g.err != nil || node == nil {
		return nil
	}
	switch n := node.(type) {
	case *ast.AnchorNode:
		g.anchors++
		if g.anchors > maxYAMLAliasRefs {
			g.err = fmt.Errorf("Clash YAML exceeds %d anchors", maxYAMLAliasRefs)
			return nil
		}
		g.anchorDepth++
		ast.Walk(g, n.Value)
		g.anchorDepth--
		return nil
	case *ast.AliasNode:
		if g.anchorDepth > 0 {
			g.err = errors.New("Clash YAML forbids nested anchor/alias expansion")
			return nil
		}
		g.aliases++
		if g.aliases > maxYAMLAliasRefs {
			g.err = fmt.Errorf("Clash YAML exceeds %d anchor/alias references", maxYAMLAliasRefs)
			return nil
		}
	case *ast.MappingNode:
		g.nodeDepth++
		if g.nodeDepth > maxYAMLDepth {
			g.err = fmt.Errorf("Clash YAML exceeds maximum nesting depth (%d)", maxYAMLDepth)
			return nil
		}
		for _, v := range n.Values {
			ast.Walk(g, v)
		}
		g.nodeDepth--
		return nil
	case *ast.SequenceNode:
		g.nodeDepth++
		if g.nodeDepth > maxYAMLDepth {
			g.err = fmt.Errorf("Clash YAML exceeds maximum nesting depth (%d)", maxYAMLDepth)
			return nil
		}
		for _, v := range n.Values {
			ast.Walk(g, v)
		}
		g.nodeDepth--
		return nil
	}
	return g
}

func checkClashYAMLAliasSafety(text string) error {
	if err := checkYAMLFlowNesting(text, maxYAMLDepth); err != nil {
		return err
	}
	file, err := yamlparser.ParseBytes([]byte(text), 0)
	if err != nil {
		// Bare rule lists without valid YAML syntax fall through to the line fallback below.
		return nil
	}
	guard := &yamlAliasGuard{}
	for _, doc := range file.Docs {
		if doc != nil && doc.Body != nil {
			ast.Walk(guard, doc.Body)
			if guard.err != nil {
				return guard.err
			}
		}
	}
	return nil
}

func parseClashYAML(text string) (*ImportResult, error) {
	if err := checkClashYAMLAliasSafety(text); err != nil {
		return nil, err
	}
	var doc clashImportDoc
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		// Fallback: treat input as bare Clash rule lines (e.g. GEOSITE,ru,DIRECT)
		lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
		for _, l := range lines {
			l = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "-"))
			if l == "" || strings.HasPrefix(l, "#") {
				continue
			}
			if strings.Count(l, ",") >= 1 {
				doc.Rules = append(doc.Rules, l)
			}
		}
		if len(doc.Rules) == 0 {
			return nil, fmt.Errorf("invalid Clash YAML: %w", err)
		}
	}

	if len(doc.ProxyGroups) == 0 && len(doc.Rules) == 0 {
		return nil, errors.New("YAML contains neither proxy-groups nor rules")
	}

	nameToID := make(map[string]string, len(doc.ProxyGroups))
	groups := make([]GroupedGroupSpec, 0, len(doc.ProxyGroups))
	usedIDs := make(map[string]bool)
	var warnings []string

	for i, cg := range doc.ProxyGroups {
		if len(groups) >= MaxGroups {
			warnings = append(warnings, fmt.Sprintf("Proxy groups truncated at %d", MaxGroups))
			break
		}
		name := strings.TrimSpace(cg.Name)
		if name == "" {
			continue
		}
		gType := strings.ToLower(strings.TrimSpace(cg.Type))
		switch gType {
		case "select", "url-test", "fallback":
		case "load-balance":
			gType = "url-test"
		default:
			gType = "select"
		}
		baseID := slugGroupID(name, i)
		id := baseID
		for suffix := 2; usedIDs[id] || reservedGroupIDs[strings.ToLower(id)]; suffix++ {
			id = fmt.Sprintf("%s_%d", baseID, suffix)
		}
		usedIDs[id] = true
		nameToID[name] = id
		nodes := dedupeClean(cg.Proxies, 256)
		defaultChoice := ""
		if len(nodes) > 0 {
			defaultChoice = nodes[0]
		}
		groups = append(groups, GroupedGroupSpec{
			ID:          id,
			Name:        name,
			Type:        gType,
			Nodes:       nodes,
			Filter:      strings.TrimSpace(cg.Filter),
			Default:     defaultChoice,
			IntervalSec: cg.Interval,
		})
	}

	groupedMode := len(groups) > 0
	groupedRules := make([]GroupedRuleSpec, 0, len(doc.Rules))
	std := &StandardRoutingConfig{RouteOrder: "block-proxy-direct"}
	stdCount := 0
	skippedByType := make(map[string]int)
	skippedTotal := 0

	appendStandard := func(action, expr string, isIP bool) {
		switch action {
		case "DIRECT":
			if isIP {
				std.DirectIPs = append(std.DirectIPs, expr)
			} else {
				std.Direct = append(std.Direct, expr)
			}
		case "PROXY":
			if isIP {
				std.ProxyIPs = append(std.ProxyIPs, expr)
			} else {
				std.Proxy = append(std.Proxy, expr)
			}
		case "BLOCK":
			if isIP {
				std.BlockIPs = append(std.BlockIPs, expr)
			} else {
				std.Block = append(std.Block, expr)
			}
		}
		stdCount++
	}

	for _, rawLine := range doc.Rules {
		parts := strings.Split(strings.TrimSpace(rawLine), ",")
		if len(parts) < 2 {
			skippedTotal++
			skippedByType["MALFORMED"]++
			continue
		}
		rType := strings.ToUpper(strings.TrimSpace(parts[0]))
		val := strings.TrimSpace(parts[1])
		target := ""
		var matchExprs []string
		isIP := false

		if rType == "MATCH" {
			if len(parts) >= 3 {
				target = strings.TrimSpace(parts[2])
			} else {
				target = val
			}
			if target == "" {
				skippedTotal++
				skippedByType["MALFORMED"]++
				continue
			}
			matchExprs = []string{"ip_cidr:0.0.0.0/0", "ip_cidr:::/0"}
			isIP = true
		} else {
			if len(parts) < 3 {
				skippedTotal++
				skippedByType[rType]++
				continue
			}
			target = strings.TrimSpace(parts[2])
			if val == "" || target == "" {
				skippedTotal++
				skippedByType["MALFORMED"]++
				continue
			}
			switch rType {
			case "GEOSITE":
				matchExprs = []string{"geosite:" + val}
			case "GEOIP":
				matchExprs = []string{"geoip:" + val}
				isIP = true
			case "DOMAIN":
				matchExprs = []string{"full:" + val}
			case "DOMAIN-SUFFIX":
				matchExprs = []string{"domain:" + val}
			case "DOMAIN-KEYWORD":
				matchExprs = []string{"keyword:" + val}
			case "IP-CIDR", "IP-CIDR6":
				matchExprs = []string{"ip_cidr:" + val}
				isIP = true
			case "PROCESS-NAME":
				matchExprs = []string{"process_name:" + val}
			default:
				skippedTotal++
				skippedByType[rType]++
				continue
			}
		}

		upperTarget := strings.ToUpper(target)
		if upperTarget == "REJECT" || upperTarget == "REJECT-DROP" {
			upperTarget = "BLOCK"
		}
		mappedID, isGroup := nameToID[target]
		isBuiltin := upperTarget == "DIRECT" || upperTarget == "PROXY" || upperTarget == "BLOCK"

		for _, expr := range matchExprs {
			if groupedMode {
				if len(groupedRules) >= MaxRules {
					skippedTotal++
					skippedByType["OVER_LIMIT"]++
					continue
				}
				switch {
				case isGroup:
					groupedRules = append(groupedRules, GroupedRuleSpec{Match: expr, Target: mappedID})
				case isBuiltin:
					groupedRules = append(groupedRules, GroupedRuleSpec{Match: expr, Target: upperTarget})
				default:
					skippedTotal++
					skippedByType["UNKNOWN_TARGET"]++
				}
			} else {
				if stdCount >= MaxRules {
					skippedTotal++
					skippedByType["OVER_LIMIT"]++
					continue
				}
				if isBuiltin {
					appendStandard(upperTarget, expr, isIP)
				} else {
					skippedTotal++
					skippedByType["CUSTOM_TARGET"]++
				}
			}
		}
	}

	routing := &RemoteRoutingConfig{}
	keptRules := stdCount
	if groupedMode {
		routing.PreferredMode = "grouped"
		routing.Grouped = &GroupedRoutingConfig{
			Groups: groups,
			Rules:  groupedRules,
		}
		keptRules = len(groupedRules)
	} else {
		routing.PreferredMode = "standard"
		routing.Standard = std
	}

	if err := ValidateRouting(routing); err != nil {
		return nil, fmt.Errorf("imported Clash routing failed validation: %w", err)
	}

	var dnsCfg *RemoteDNSConfig
	if doc.DNS != nil {
		d := &RemoteDNSConfig{}
		if len(doc.DNS.Nameserver) > 0 {
			cand := strings.TrimSpace(doc.DNS.Nameserver[0])
			if err := validateDNSServerValue(cand); err != nil {
				warnings = append(warnings, fmt.Sprintf("Skipped unsupported remote DNS %q (%v)", cand, err))
			} else {
				d.Remote = cand
				if len(doc.DNS.Nameserver) > 1 {
					warnings = append(warnings, fmt.Sprintf("Kept primary remote DNS %s (%d additional nameservers omitted)", d.Remote, len(doc.DNS.Nameserver)-1))
				}
			}
		}
		if len(doc.DNS.DefaultNameserver) > 0 {
			cand := strings.TrimSpace(doc.DNS.DefaultNameserver[0])
			if err := validateDNSServerValue(cand); err != nil {
				warnings = append(warnings, fmt.Sprintf("Skipped unsupported direct DNS %q (%v)", cand, err))
			} else {
				d.Direct = cand
				if len(doc.DNS.DefaultNameserver) > 1 {
					warnings = append(warnings, fmt.Sprintf("Kept primary direct DNS %s (%d additional default-nameservers omitted)", d.Direct, len(doc.DNS.DefaultNameserver)-1))
				}
			}
		}
		enhMode := strings.TrimSpace(doc.DNS.EnhancedMode)
		if strings.EqualFold(enhMode, "fake-ip") {
			t := true
			d.FakeDNS = &t
		} else if enhMode != "" {
			warnings = append(warnings, fmt.Sprintf("Unsupported DNS enhanced-mode %q ignored (only fake-ip maps to FakeDNS)", enhMode))
		}
		if len(doc.DNS.NameserverPolicy) > 0 {
			keys := make([]string, 0, len(doc.DNS.NameserverPolicy))
			for k := range doc.DNS.NameserverPolicy {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			skippedPolicy := 0
			for idx, k := range keys {
				if len(d.Rules) >= MaxDNSRules {
					warnings = append(warnings, fmt.Sprintf("DNS policy rules truncated at %d", MaxDNSRules))
					break
				}
				srv := firstDNSServerFromAny(doc.DNS.NameserverPolicy[k])
				if srv == "" || validateDNSServerValue(srv) != nil {
					skippedPolicy++
					continue
				}
				var domains []string
				for _, part := range strings.Split(k, ",") {
					if expr := normalizeClashDNSDomain(part); expr != "" {
						domains = append(domains, expr)
					}
				}
				if len(domains) == 0 {
					skippedPolicy++
					continue
				}
				d.Rules = append(d.Rules, RemoteDNSRule{
					ID:      fmt.Sprintf("clash_dns_%d", idx+1),
					Enabled: true,
					Domains: domains,
					Server:  srv,
				})
			}
			if skippedPolicy > 0 {
				warnings = append(warnings, fmt.Sprintf("Skipped %d unsupported or empty nameserver-policy entries", skippedPolicy))
			}
		}
		if d.Remote != "" || d.Direct != "" || d.FakeDNS != nil || len(d.Rules) > 0 {
			if err := ValidateDNS(d); err != nil {
				return nil, fmt.Errorf("imported Clash DNS failed validation: %w", err)
			}
			dnsCfg = d
		}
	}

	stats := fmt.Sprintf("Clash YAML: %d groups, %d rules", len(groups), keptRules)
	if skippedTotal > 0 {
		types := make([]string, 0, len(skippedByType))
		for k := range skippedByType {
			types = append(types, k)
		}
		sort.Strings(types)
		parts := make([]string, 0, len(types))
		for _, k := range types {
			parts = append(parts, fmt.Sprintf("%s (%d)", k, skippedByType[k]))
		}
		msg := fmt.Sprintf("Skipped %d unsupported rules: %s", skippedTotal, strings.Join(parts, ", "))
		warnings = append(warnings, msg)
		stats += fmt.Sprintf(" (%d skipped)", skippedTotal)
	}

	return &ImportResult{
		DetectedFormat: "clash_yaml",
		Routing:        routing,
		DNS:            dnsCfg,
		Stats:          stats,
		Warnings:       warnings,
	}, nil
}

func dedupeClean(items []string, limit int) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		s := strings.TrimSpace(raw)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func dedupeCleanAll(items []string) []string {
	return dedupeClean(items, 0)
}
