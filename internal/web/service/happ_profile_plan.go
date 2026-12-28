package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
)

// happProfileTagSeparator joins a profile's remark with the entity name it owns,
// so every imported outbound, balancer and inbound stays attributable on sight.
const happProfileTagSeparator = " · "

// happProfileConfig is one complete Xray client document from a Happ JSON feed.
// The raw sections are kept verbatim: applying a profile must not drop keys the
// panel has no dedicated field for.
type happProfileConfig struct {
	Remarks          string
	Inbounds         []happInboundSpec
	Outbounds        []happOutboundSpec
	Balancers        []happBalancerSpec
	Rules            []map[string]any
	DNS              json.RawMessage
	BurstObservatory json.RawMessage
	Observatory      json.RawMessage
	DomainStrategy   string
	DomainMatcher    string
}

type happInboundSpec struct {
	Tag      string
	Protocol string
	Port     int
	Sniffing json.RawMessage
}

type happOutboundSpec struct {
	Tag      string
	Protocol string
	Raw      json.RawMessage
}

type happBalancerSpec struct {
	Tag         string
	Selector    []string
	FallbackTag string
	Raw         json.RawMessage
}

// happPlan is the fully namespaced set of panel entities one source's selected
// profiles map onto. It is pure data so a preview and an apply share one path.
type happPlan struct {
	Outbounds []happPlannedOutbound
	Balancers []happPlannedBalancer
	Rules     []happPlannedRule
	Inbounds  []happPlannedInbound
	DNS       json.RawMessage
	// SourceDNS is the first profile's DNS block before geodata filtering, so the
	// applier can recognise (and undo) what an earlier build copied into the panel.
	SourceDNS        json.RawMessage
	BurstObservatory json.RawMessage
	Observatory      json.RawMessage
	DomainStrategy   string
	DomainMatcher    string
	Warnings         []string
}

type happPlannedOutbound struct {
	Tag string
	Raw json.RawMessage
}

type happPlannedBalancer struct {
	Tag string
	Raw json.RawMessage
}

type happPlannedRule struct {
	Hash string
	Rule map[string]any
}

type happPlannedInbound struct {
	Tag            string
	Remark         string
	Protocol       model.Protocol
	Listen         string
	Port           int
	Settings       string
	Sniffing       string
	StreamSettings string
}

// parseHappProfile extracts every section the panel can apply from one profile.
func parseHappProfile(raw json.RawMessage) (*happProfileConfig, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, errors.New("profile is not a JSON object")
	}
	cfg := &happProfileConfig{
		DNS:              doc["dns"],
		BurstObservatory: doc["burstObservatory"],
		Observatory:      doc["observatory"],
	}
	if rawRemarks, ok := doc["remarks"]; ok {
		if err := json.Unmarshal(rawRemarks, &cfg.Remarks); err != nil {
			return nil, errors.New("profile remarks is not a string")
		}
	}
	cfg.Remarks = strings.TrimSpace(cfg.Remarks)
	if cfg.Remarks == "" {
		return nil, errors.New("profile has no remarks")
	}

	var inbounds []json.RawMessage
	if rawInbounds, ok := doc["inbounds"]; ok {
		if err := json.Unmarshal(rawInbounds, &inbounds); err != nil {
			return nil, fmt.Errorf("profile %q: inbounds is not an array: %w", cfg.Remarks, err)
		}
	}
	for i, rawInbound := range inbounds {
		spec, err := parseHappInbound(rawInbound)
		if err != nil {
			return nil, fmt.Errorf("profile %q: inbound %d: %w", cfg.Remarks, i+1, err)
		}
		cfg.Inbounds = append(cfg.Inbounds, spec)
	}

	var outbounds []json.RawMessage
	if rawOutbounds, ok := doc["outbounds"]; ok {
		if err := json.Unmarshal(rawOutbounds, &outbounds); err != nil {
			return nil, fmt.Errorf("profile %q: outbounds is not an array: %w", cfg.Remarks, err)
		}
	}
	for i, rawOutbound := range outbounds {
		spec, err := parseHappOutbound(rawOutbound)
		if err != nil {
			return nil, fmt.Errorf("profile %q: outbound %d: %w", cfg.Remarks, i+1, err)
		}
		cfg.Outbounds = append(cfg.Outbounds, spec)
	}

	var routing map[string]json.RawMessage
	if rawRouting, ok := doc["routing"]; ok && len(rawRouting) > 0 {
		if err := json.Unmarshal(rawRouting, &routing); err != nil {
			return nil, fmt.Errorf("profile %q: routing is not an object: %w", cfg.Remarks, err)
		}
	}
	if rawRules, ok := routing["rules"]; ok {
		var rules []json.RawMessage
		if err := json.Unmarshal(rawRules, &rules); err != nil {
			return nil, fmt.Errorf("profile %q: routing.rules is not an array: %w", cfg.Remarks, err)
		}
		for i, rawRule := range rules {
			var rule map[string]any
			if err := json.Unmarshal(rawRule, &rule); err != nil || rule == nil {
				return nil, fmt.Errorf("profile %q: routing rule %d is not an object", cfg.Remarks, i+1)
			}
			cfg.Rules = append(cfg.Rules, rule)
		}
	}
	if rawBalancers, ok := routing["balancers"]; ok {
		var balancers []json.RawMessage
		if err := json.Unmarshal(rawBalancers, &balancers); err != nil {
			return nil, fmt.Errorf("profile %q: routing.balancers is not an array: %w", cfg.Remarks, err)
		}
		for i, rawBalancer := range balancers {
			spec, err := parseHappBalancer(rawBalancer)
			if err != nil {
				return nil, fmt.Errorf("profile %q: balancer %d: %w", cfg.Remarks, i+1, err)
			}
			cfg.Balancers = append(cfg.Balancers, spec)
		}
	}
	if err := json.Unmarshal(routing["domainStrategy"], &cfg.DomainStrategy); err != nil {
		cfg.DomainStrategy = ""
	}
	if err := json.Unmarshal(routing["domainMatcher"], &cfg.DomainMatcher); err != nil {
		cfg.DomainMatcher = ""
	}
	return cfg, nil
}

func parseHappInbound(raw json.RawMessage) (happInboundSpec, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return happInboundSpec{}, errors.New("inbound is not an object")
	}
	spec := happInboundSpec{Sniffing: doc["sniffing"]}
	_ = json.Unmarshal(doc["tag"], &spec.Tag)
	_ = json.Unmarshal(doc["protocol"], &spec.Protocol)
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.Protocol = strings.TrimSpace(spec.Protocol)
	if spec.Protocol == "" {
		return happInboundSpec{}, errors.New("inbound has no protocol")
	}
	if rawPort, ok := doc["port"]; ok {
		port, err := happJSONPort(rawPort)
		if err != nil {
			return happInboundSpec{}, err
		}
		spec.Port = port
	}
	return spec, nil
}

func parseHappOutbound(raw json.RawMessage) (happOutboundSpec, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return happOutboundSpec{}, errors.New("outbound is not an object")
	}
	spec := happOutboundSpec{Raw: raw}
	_ = json.Unmarshal(doc["tag"], &spec.Tag)
	_ = json.Unmarshal(doc["protocol"], &spec.Protocol)
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.Protocol = strings.TrimSpace(spec.Protocol)
	if spec.Tag == "" {
		return happOutboundSpec{}, errors.New("outbound has no tag")
	}
	if spec.Protocol == "" {
		return happOutboundSpec{}, errors.New("outbound has no protocol")
	}
	return spec, nil
}

func parseHappBalancer(raw json.RawMessage) (happBalancerSpec, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return happBalancerSpec{}, errors.New("balancer is not an object")
	}
	spec := happBalancerSpec{Raw: raw}
	_ = json.Unmarshal(doc["tag"], &spec.Tag)
	_ = json.Unmarshal(doc["fallbackTag"], &spec.FallbackTag)
	spec.Tag = strings.TrimSpace(spec.Tag)
	spec.FallbackTag = strings.TrimSpace(spec.FallbackTag)
	if spec.Tag == "" {
		return happBalancerSpec{}, errors.New("balancer has no tag")
	}
	if rawSelector, ok := doc["selector"]; ok {
		var selector []string
		if err := json.Unmarshal(rawSelector, &selector); err == nil {
			spec.Selector = selector
		}
	}
	return spec, nil
}

func happJSONPort(raw json.RawMessage) (int, error) {
	var port int
	if err := json.Unmarshal(raw, &port); err == nil {
		if port < 0 || port > 65535 {
			return 0, fmt.Errorf("port %d is out of range", port)
		}
		return port, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, errors.New("port is neither a number nor a string")
	}
	port, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || port < 0 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", text)
	}
	return port, nil
}

// happNodeProtocols are the outbound protocols that name a real proxy node; the
// panel inbound is built from the first one of these.
var happNodeProtocols = map[string]bool{
	"vless": true, "vmess": true, "trojan": true, "shadowsocks": true, "ss": true,
	"hysteria": true, "hysteria2": true, "hy2": true, "wireguard": true, "wg": true,
	"masque": true, "tuic": true,
}

// happNodeView is the proxy node a profile's inbound mirrors: its address,
// protocol and the client-side stream settings translated into server-side ones.
type happNodeView struct {
	Stream   map[string]any
	Address  string
	Port     int
	Tag      string
	Protocol string
	Flow     string
	Method   string
}

// happPrimaryNode picks the node that names the profile in the Happ client: the
// tag "proxy" when the provider used it, otherwise the first proxy outbound.
func happPrimaryNode(profile *happProfileConfig) *happNodeView {
	var fallback *happNodeView
	for _, spec := range profile.Outbounds {
		protocol := strings.ToLower(strings.TrimSpace(spec.Protocol))
		if !happNodeProtocols[protocol] {
			continue
		}
		var doc struct {
			Settings map[string]any `json:"settings"`
			Stream   map[string]any `json:"streamSettings"`
		}
		if err := json.Unmarshal(spec.Raw, &doc); err != nil {
			continue
		}
		view := &happNodeView{Stream: doc.Stream, Tag: spec.Tag, Protocol: protocol}
		view.Address, view.Port = happNodeEndpoint(doc.Settings)
		if view.Stream == nil {
			view.Stream = map[string]any{}
		}
		if vnext, ok := doc.Settings["vnext"].([]any); ok && len(vnext) > 0 {
			if first, ok := vnext[0].(map[string]any); ok {
				if users, ok := first["users"].([]any); ok && len(users) > 0 {
					if user, ok := users[0].(map[string]any); ok {
						view.Flow = happString(user["flow"])
					}
				}
			}
		}
		if servers, ok := doc.Settings["servers"].([]any); ok && len(servers) > 0 {
			if first, ok := servers[0].(map[string]any); ok {
				view.Method = happString(first["method"])
			}
		}
		if spec.Tag == "proxy" {
			return view
		}
		if fallback == nil {
			fallback = view
		}
	}
	return fallback
}

func happNodeEndpoint(settings map[string]any) (string, int) {
	if vnext, ok := settings["vnext"].([]any); ok && len(vnext) > 0 {
		if first, ok := vnext[0].(map[string]any); ok {
			return happString(first["address"]), happInt(first["port"])
		}
	}
	// hysteria/masque carry address+port directly; wireguard nests peers.
	if address := happString(settings["address"]); address != "" {
		return address, happInt(settings["port"])
	}
	if peers, ok := settings["peers"].([]any); ok && len(peers) > 0 {
		if first, ok := peers[0].(map[string]any); ok {
			host, port := splitHappEndpoint(happString(first["endpoint"]))
			return host, port
		}
	}
	return "", 0
}

// happInboundStream translates the node's client stream settings into the
// server-side settings of the panel inbound. Client-only values (xmux, extra,
// publicKey) are dropped; keys and the certificate are added at apply time.
func happInboundStream(profile *happProfileConfig, opts happPlanOptions) (string, string) {
	node := happPrimaryNode(profile)
	if node == nil {
		stream := map[string]any{"network": "tcp", "security": "none"}
		return string(happMarshalAny(stream)), "no proxy node in the profile, plain vless tcp"
	}
	if happHysteriaNode(node) {
		return happHysteriaInboundStream(node, opts)
	}
	stream := map[string]any{}
	source := node.Stream
	network := strings.ToLower(happString(source["network"]))
	reason := ""
	switch network {
	case "", "tcp":
		network = "tcp"
		if header, ok := source["header"]; ok {
			stream["tcpSettings"] = map[string]any{"header": header}
		}
	case "raw":
		// The panel still writes the tcp transport; raw settings do not carry over.
		network = "tcp"
	case "ws":
		stream["wsSettings"] = happTransportSettings(source["wsSettings"], false)
	case "httpupgrade":
		stream["httpupgradeSettings"] = happTransportSettings(source["httpupgradeSettings"], false)
	case "xhttp":
		stream["xhttpSettings"] = happTransportSettings(source["xhttpSettings"], true)
	case "grpc":
		settings := map[string]any{}
		if src, ok := source["grpcSettings"].(map[string]any); ok {
			if service := happString(src["serviceName"]); service != "" {
				settings["serviceName"] = service
			}
		}
		if _, ok := settings["serviceName"]; !ok {
			reason = "the node's gRPC service name is empty, inbound uses tcp"
			network = "tcp"
			break
		}
		stream["grpcSettings"] = settings
	default:
		reason = fmt.Sprintf("%s transport is client-only, inbound uses tcp", network)
		network = "tcp"
	}
	stream["network"] = network

	serverName := happNodeServerName(node)
	fingerprint := happNodeFingerprint(source)
	security := strings.ToLower(happString(source["security"]))
	switch security {
	case "reality":
		stream["security"] = "reality"
		stream["realitySettings"] = map[string]any{
			"show":         false,
			"xver":         0,
			"target":       serverName + ":443",
			"serverNames":  []any{serverName},
			"privateKey":   "",
			"minClientVer": "",
			"maxClientVer": "",
			"maxTimediff":  0,
			"shortIds":     []any{},
			"mldsa65Seed":  "",
			"settings": map[string]any{
				"publicKey":     "",
				"fingerprint":   fingerprint,
				"serverName":    serverName,
				"spiderX":       "/",
				"mldsa65Verify": "",
			},
		}
	case "tls":
		tlsSettings, _ := happPanelTLSSettings(opts, source)
		if tlsSettings == nil {
			stream["security"] = "none"
			reason = "the panel has no certificate matching its own host, inbound created without TLS"
			break
		}
		stream["security"] = "tls"
		stream["tlsSettings"] = tlsSettings
	default:
		stream["security"] = "none"
	}
	return string(happMarshalAny(stream)), reason
}

// happInboundProtocol mirrors the provider node's protocol. The feed carries
// complete client configs, so the panel inbound must speak the same protocol.
func happInboundProtocol(profile *happProfileConfig) (model.Protocol, string, string) {
	node := happPrimaryNode(profile)
	if node == nil {
		return model.VLESS, happVlessInboundSettings(), ""
	}
	switch node.Protocol {
	case "vless":
		return model.VLESS, happVlessInboundSettings(), ""
	case "vmess":
		return model.VMESS, `{"clients":[]}`, ""
	case "trojan":
		return model.Trojan, `{"clients":[]}`, ""
	case "shadowsocks", "ss":
		method := node.Method
		if method == "" {
			method = "aes-256-gcm"
		}
		return model.Shadowsocks, fmt.Sprintf(`{"clients":[],"method":%q}`, method), ""
	case "hysteria", "hysteria2", "hy2":
		return model.Hysteria, `{"version":2,"clients":[]}`, ""
	default:
		return model.VLESS, happVlessInboundSettings(), fmt.Sprintf("protocol %q is not supported as a panel inbound, using vless", node.Protocol)
	}
}

func happHysteriaNode(node *happNodeView) bool {
	switch node.Protocol {
	case "hysteria", "hysteria2", "hy2":
		return true
	}
	return false
}

// happHysteriaInboundStream builds the server half of the provider's
// Hysteria2 node: same transport and TLS, but the panel's certificate/domain.
func happHysteriaInboundStream(node *happNodeView, opts happPlanOptions) (string, string) {
	tlsSettings, reason := happPanelTLSSettings(opts, node.Stream)
	if tlsSettings == nil {
		return "", reason
	}
	if _, ok := tlsSettings["alpn"]; !ok {
		tlsSettings["alpn"] = []any{"h3"}
	}
	stream := map[string]any{
		"network":  "hysteria",
		"security": "tls",
		"hysteriaSettings": map[string]any{
			"version":        2,
			"udpIdleTimeout": 60,
		},
		"tlsSettings": tlsSettings,
	}
	return string(happMarshalAny(stream)), ""
}

// happPanelTLSSettings returns a TLS block that serves the panel's own
// certificate and domain, never the provider's SNI or certificate.
func happPanelTLSSettings(opts happPlanOptions, source map[string]any) (map[string]any, string) {
	if opts.TLSCertFile == "" || opts.TLSKeyFile == "" || opts.TLSServerName == "" {
		return nil, "the panel has no certificate matching its own host, inbound TLS is unavailable"
	}
	tlsSettings := map[string]any{
		"serverName":              opts.TLSServerName,
		"minVersion":              "1.2",
		"maxVersion":              "1.3",
		"cipherSuites":            "",
		"rejectUnknownSni":        false,
		"disableSystemRoot":       false,
		"enableSessionResumption": false,
		"certificates": []any{map[string]any{
			"certificateFile": opts.TLSCertFile,
			"keyFile":         opts.TLSKeyFile,
			"oneTimeLoading":  false,
			"usage":           "encipherment",
			"buildChain":      false,
		}},
		"echServerKeys": "",
		"settings": map[string]any{
			"fingerprint":   happNodeFingerprint(source),
			"echConfigList": "",
		},
	}
	if alpn := happStringSlice(source["tlsSettings"], "alpn"); len(alpn) > 0 {
		tlsSettings["alpn"] = alpn
	}
	return tlsSettings, ""
}

// happTransportSettings keeps only the keys the server side reads, so a
// client-only "extra"/"xmux" block cannot leak into the inbound config.
func happTransportSettings(raw any, xhttp bool) map[string]any {
	source, _ := raw.(map[string]any)
	settings := map[string]any{}
	for _, key := range []string{"path", "host"} {
		if value := happString(source[key]); value != "" {
			settings[key] = value
		}
	}
	if xhttp {
		if _, ok := settings["path"]; !ok {
			settings["path"] = "/"
		}
		if value, ok := source["xPaddingBytes"]; ok {
			settings["xPaddingBytes"] = value
		}
	}
	if headers, ok := source["headers"]; ok {
		settings["headers"] = headers
	}
	return settings
}

func happNodeServerName(node *happNodeView) string {
	for _, key := range []string{"realitySettings", "tlsSettings"} {
		if block, ok := node.Stream[key].(map[string]any); ok {
			if name := happString(block["serverName"]); name != "" {
				return name
			}
			if name := happFirstString(block["serverNames"]); name != "" {
				return name
			}
		}
	}
	for _, key := range []string{"xhttpSettings", "wsSettings", "httpupgradeSettings", "grpcSettings"} {
		if block, ok := node.Stream[key].(map[string]any); ok {
			for _, field := range []string{"host", "authority"} {
				if name := happString(block[field]); name != "" {
					return name
				}
			}
		}
	}
	return node.Address
}

func happNodeFingerprint(stream map[string]any) string {
	for _, key := range []string{"realitySettings", "tlsSettings"} {
		if block, ok := stream[key].(map[string]any); ok {
			if fingerprint := happString(block["fingerprint"]); fingerprint != "" {
				return fingerprint
			}
		}
	}
	return "chrome"
}

// happVlessInboundSettings is a vless server inbound with no clients yet: the
// admin attaches clients from the panel, each one becomes a share link. The
// panel strips an empty "fallbacks", so it is omitted here to stay idempotent.
func happVlessInboundSettings() string {
	return `{"clients":[],"decryption":"none","encryption":"none"}`
}

// happInboundSniffing inherits the profile's inbound sniffing, which is what the
// provider's client config uses to route by domain.
func happInboundSniffing(profile *happProfileConfig) string {
	for _, spec := range profile.Inbounds {
		if text := happJSONText(spec.Sniffing); text != "" {
			return text
		}
	}
	return ""
}

func happInboundPort(profile *happProfileConfig) int {
	for _, spec := range profile.Inbounds {
		if spec.Port > 0 {
			return spec.Port
		}
	}
	return 443
}

func happString(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func happInt(value any) int {
	switch number := value.(type) {
	case float64:
		return int(number)
	case int:
		return number
	case int64:
		return int(number)
	}
	return 0
}

func happStringSlice(raw any, key string) []any {
	block, _ := raw.(map[string]any)
	values, _ := block[key].([]any)
	return values
}

func happFirstString(raw any) string {
	values, _ := raw.([]any)
	for _, value := range values {
		if text := happString(value); text != "" {
			return text
		}
	}
	return ""
}

func splitHappEndpoint(endpoint string) (string, int) {
	host, portText, found := strings.Cut(endpoint, ":")
	if !found {
		return endpoint, 0
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return host, 0
	}
	return host, port
}

// happSupportedOutboundProtocol is the set of protocols the panel's Xray
// template may carry; anything else is a client-only pseudo-protocol.
func happSupportedOutboundProtocol(protocol string) bool {
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "freedom", "blackhole", "dns", "loopback", "vless", "vmess", "trojan",
		"shadowsocks", "socks", "http", "wireguard", "hysteria", "masque", "amneziawg":
		return true
	default:
		return false
	}
}

// happPlanOptions carries panel material the plan itself cannot read.
type happPlanOptions struct {
	// SourceNamespace separates two configured sources that reuse profile names.
	// Empty keeps the historical single-source tag shape.
	SourceNamespace string
	TLSCertFile     string
	TLSKeyFile      string
	// TLSServerName is the host the panel certificate actually covers, i.e. the
	// address its links advertise. A provider's SNI would not match the panel
	// certificate, so TLS inbounds use this instead.
	TLSServerName string
	// ValidateTokens reports geosite:/geoip: tokens the installed databases
	// cannot resolve; the core aborts on any of them, so they are dropped.
	// Nil disables the check.
	ValidateTokens happTokenValidator
}

type happTokenValidator func(isIP bool, tokens []string) []GeodataTokenIssue

// buildHappPlan namespaces every selected profile and rewrites the references
// inside it, so profiles that share tags (proxy, AUTO, DIRECT) can coexist.
func buildHappPlan(profiles []*happProfileConfig, opts happPlanOptions) (*happPlan, error) {
	if len(profiles) == 0 {
		return nil, errors.New("no Happ profiles selected")
	}
	plan := &happPlan{}
	usedPrefixes := make(map[string]bool, len(profiles))
	seenOutbounds := make(map[string]bool)
	seenBalancers := make(map[string]bool)
	seenInbounds := make(map[string]bool)
	var burstSubjects, observatorySubjects []string
	var burstBase, observatoryBase json.RawMessage

	for _, profile := range profiles {
		prefix := happProfilePrefix(profile.Remarks, usedPrefixes, opts.SourceNamespace)
		warn := plan.warn
		outboundTags := make(map[string]string, len(profile.Outbounds))
		balancerTags := make(map[string]string, len(profile.Balancers))

		// One client-capable inbound per profile: the panel attaches clients to
		// it and every link it produces is shaped like the provider's node.
		inboundTag := happInboundTag(profile.Remarks, seenInbounds, opts.SourceNamespace)
		inboundTags := make(map[string]string, len(profile.Inbounds))
		for _, spec := range profile.Inbounds {
			if spec.Tag != "" {
				inboundTags[spec.Tag] = inboundTag
			}
		}
		protocol, settings, protocolNote := happInboundProtocol(profile)
		if protocolNote != "" {
			warn("%s: %s", profile.Remarks, protocolNote)
		}
		stream, streamNote := happInboundStream(profile, opts)
		if streamNote != "" {
			warn("%s: %s", profile.Remarks, streamNote)
		}
		if stream == "" {
			// A protocol that cannot be served without TLS (Hysteria2) keeps its
			// outbounds, but gets no inbound/rule rather than an invalid core config.
			warn("%s: inbound skipped because the panel cannot serve its transport", profile.Remarks)
			inboundTag = ""
		} else {
			plan.Inbounds = append(plan.Inbounds, happPlannedInbound{
				Tag:            inboundTag,
				Remark:         inboundTag,
				Protocol:       protocol,
				Port:           happInboundPort(profile),
				Settings:       settings,
				Sniffing:       happInboundSniffing(profile),
				StreamSettings: stream,
			})
		}

		for _, spec := range profile.Outbounds {
			if !happSupportedOutboundProtocol(spec.Protocol) {
				warn("%s: outbound %q uses client-only protocol %q, skipped", profile.Remarks, spec.Tag, spec.Protocol)
				continue
			}
			tag := prefix + spec.Tag
			raw, reason := happRewriteOutbound(spec, tag)
			if reason != "" {
				warn("%s: outbound %q skipped: %s", profile.Remarks, spec.Tag, reason)
				continue
			}
			if seenOutbounds[tag] {
				warn("%s: outbound %q repeats an earlier profile, skipped", profile.Remarks, spec.Tag)
				continue
			}
			seenOutbounds[tag] = true
			outboundTags[spec.Tag] = tag
			plan.Outbounds = append(plan.Outbounds, happPlannedOutbound{Tag: tag, Raw: raw})
		}

		for _, spec := range profile.Balancers {
			tag := prefix + spec.Tag
			if seenBalancers[tag] {
				warn("%s: balancer %q repeats an earlier profile, skipped", profile.Remarks, spec.Tag)
				continue
			}
			raw, reason := happRewriteBalancer(spec, tag, prefix, outboundTags, balancerTags)
			if reason != "" {
				warn("%s: balancer %q skipped: %s", profile.Remarks, spec.Tag, reason)
				continue
			}
			seenBalancers[tag] = true
			balancerTags[spec.Tag] = tag
			plan.Balancers = append(plan.Balancers, happPlannedBalancer{Tag: tag, Raw: raw})
			for _, selector := range spec.Selector {
				if !happAnyOutboundHasPrefix(outboundTags, prefix+selector) {
					warn("%s: balancer %q selector %q matches no imported outbound", profile.Remarks, spec.Tag, selector)
				}
			}
		}

		// The provider's rule set is client-side routing: importing its geosite
		// matchers once per profile makes xray-core take minutes (or die) to
		// build the routing table. Each profile keeps exactly one rule instead —
		// its inbound to its own exit.
		if len(profile.Rules) > 0 {
			plan.warn("provider routing rules are not imported (replicating their geosite matchers per profile makes xray fail to start); each inbound is routed to its profile's balancer")
		}
		if inboundTag != "" {
			rule, reason := happProfileEgressRule(profile, inboundTag, balancerTags, outboundTags)
			if reason != "" {
				warn("%s: %s", profile.Remarks, reason)
			} else if hash, err := happRuleHash(rule); err != nil {
				warn("%s: routing rule skipped: %v", profile.Remarks, err)
			} else {
				plan.Rules = append(plan.Rules, happPlannedRule{Hash: hash, Rule: rule})
			}
		}

		if len(plan.DNS) == 0 && len(profile.DNS) > 0 {
			plan.SourceDNS = profile.DNS
			filtered, droppedTokens := happFilterDNSGeodata(profile.DNS, opts.ValidateTokens)
			if len(droppedTokens) > 0 {
				warn("%s: DNS geodata tokens the panel cannot resolve were removed: %s",
					profile.Remarks, strings.Join(droppedTokens, ", "))
			}
			plan.DNS = filtered
		}
		if plan.DomainStrategy == "" {
			plan.DomainStrategy = profile.DomainStrategy
		}
		if plan.DomainMatcher == "" {
			plan.DomainMatcher = profile.DomainMatcher
		}
		if len(burstBase) == 0 {
			burstBase = profile.BurstObservatory
		}
		if len(observatoryBase) == 0 {
			observatoryBase = profile.Observatory
		}
		burstSubjects = append(burstSubjects, happObservatoryPreviewSubjects(profile.BurstObservatory, prefix)...)
		observatorySubjects = append(observatorySubjects, happObservatoryPreviewSubjects(profile.Observatory, prefix)...)
	}

	plan.BurstObservatory = happObservatoryWithSubjects(burstBase, burstSubjects)
	plan.Observatory = happObservatoryWithSubjects(observatoryBase, observatorySubjects)
	return plan, nil
}

// happProfilePrefix gives each profile a unique tag namespace derived from its
// remark, so two profiles that reuse the same upstream tags never collide.
func happProfilePrefix(remarks string, used map[string]bool, namespace string) string {
	base := strings.TrimSpace(remarks)
	if namespace != "" {
		base = namespace + happProfileTagSeparator + base
	}
	base += happProfileTagSeparator
	prefix := base
	for i := 2; used[prefix]; i++ {
		prefix = base + strconv.Itoa(i) + happProfileTagSeparator
	}
	used[prefix] = true
	return prefix
}

// happInboundTag names the profile's inbound exactly as the Happ client shows
// it, with a suffix only when two profiles of one feed share a remark.
func happInboundTag(remarks string, used map[string]bool, namespace string) string {
	base := strings.TrimSpace(remarks)
	if namespace != "" {
		base = namespace + happProfileTagSeparator + base
	}
	tag := base
	for i := 2; used[tag]; i++ {
		tag = base + " #" + strconv.Itoa(i)
	}
	used[tag] = true
	return tag
}

// happRewriteOutbound renames an outbound into the profile's namespace. A
// loopback belongs to the client's own routing and never reaches the panel.
func happRewriteOutbound(spec happOutboundSpec, tag string) (json.RawMessage, string) {
	if strings.EqualFold(spec.Protocol, "loopback") {
		return nil, "loopback is client-only"
	}
	var outbound map[string]any
	if err := json.Unmarshal(spec.Raw, &outbound); err != nil || outbound == nil {
		return nil, "outbound is not an object"
	}
	outbound["tag"] = tag
	outboundcompat.Upgrade(outbound)
	raw, err := json.Marshal(outbound)
	if err != nil {
		return nil, "outbound cannot be re-encoded"
	}
	return raw, ""
}

func happRewriteBalancer(spec happBalancerSpec, tag, prefix string, outboundTags, balancerTags map[string]string) (json.RawMessage, string) {
	if len(spec.Selector) == 0 {
		return nil, "balancer has no selector"
	}
	var balancer map[string]any
	if err := json.Unmarshal(spec.Raw, &balancer); err != nil || balancer == nil {
		return nil, "balancer is not an object"
	}
	balancer["tag"] = tag
	selector := make([]any, 0, len(spec.Selector))
	for _, entry := range spec.Selector {
		selector = append(selector, prefix+entry)
	}
	balancer["selector"] = selector
	if spec.FallbackTag != "" {
		switch {
		case outboundTags[spec.FallbackTag] != "":
			balancer["fallbackTag"] = outboundTags[spec.FallbackTag]
		case balancerTags[spec.FallbackTag] != "":
			balancer["fallbackTag"] = balancerTags[spec.FallbackTag]
		case happDirectFallback(outboundTags) != "":
			// The provider falls back to a client-only loopback; server-side the
			// closest equivalent is that profile's own direct route.
			balancer["fallbackTag"] = happDirectFallback(outboundTags)
		default:
			delete(balancer, "fallbackTag")
		}
	}
	raw, err := json.Marshal(balancer)
	if err != nil {
		return nil, "balancer cannot be re-encoded"
	}
	return raw, ""
}

func happDirectFallback(outboundTags map[string]string) string {
	for _, name := range []string{"DIRECT", "direct"} {
		if tag := outboundTags[name]; tag != "" {
			return tag
		}
	}
	return ""
}

// happProfileEgressRule sends a profile's inbound to its own exit: the AUTO
// balancer when the provider defined one, otherwise the first usable balancer,
// and the primary node when the profile carries no balancer at all.
func happProfileEgressRule(profile *happProfileConfig, inboundTag string, balancerTags, outboundTags map[string]string) (map[string]any, string) {
	rule := map[string]any{"type": "field", "inboundTag": []any{inboundTag}}
	for _, spec := range profile.Balancers {
		if strings.EqualFold(strings.TrimSpace(spec.Tag), "auto") {
			if tag := balancerTags[spec.Tag]; tag != "" {
				rule["balancerTag"] = tag
				return rule, ""
			}
		}
	}
	for _, spec := range profile.Balancers {
		if tag := balancerTags[spec.Tag]; tag != "" {
			rule["balancerTag"] = tag
			return rule, ""
		}
	}
	if node := happPrimaryNode(profile); node != nil {
		if tag := outboundTags[node.Tag]; tag != "" {
			rule["outboundTag"] = tag
			return rule, ""
		}
	}
	return nil, "no exit was imported for this profile"
}

// happFilterDNSGeodata removes geosite tokens from dns.servers[].domains; a
// server whose whole domain list came from a missing database is dropped rather
// than silently turned into an unscoped fallback.
func happFilterDNSGeodata(raw json.RawMessage, validate happTokenValidator) (json.RawMessage, []string) {
	if validate == nil || len(raw) == 0 {
		return raw, nil
	}
	var dns map[string]any
	if err := json.Unmarshal(raw, &dns); err != nil || dns == nil {
		return raw, nil
	}
	servers, ok := dns["servers"].([]any)
	if !ok {
		return raw, nil
	}
	kept := make([]any, 0, len(servers))
	dropped := make([]string, 0)
	for _, server := range servers {
		object, ok := server.(map[string]any)
		if !ok {
			kept = append(kept, server)
			continue
		}
		if _, scoped := object["domains"].([]any); !scoped {
			kept = append(kept, object)
			continue
		}
		domains, _ := object["domains"].([]any)
		remaining := make([]any, 0, len(domains))
		removed := 0
		for _, item := range domains {
			token, _ := item.(string)
			if token != "" && happTokenUnavailable(validate, false, token) {
				dropped = append(dropped, token)
				removed++
				continue
			}
			remaining = append(remaining, item)
		}
		if removed == 0 {
			kept = append(kept, object)
			continue
		}
		if len(remaining) == 0 {
			// Its whole domain list came from a missing database; keeping the
			// address alone would turn it into an unscoped fallback server.
			continue
		}
		object["domains"] = remaining
		kept = append(kept, object)
	}
	dns["servers"] = kept
	encoded, err := json.Marshal(dns)
	if err != nil {
		return raw, dropped
	}
	return encoded, dropped
}

// happTokenUnavailable reports a token the core would abort on. A missing
// attribute is not one: the core starts and the rule simply matches nothing.
func happTokenUnavailable(validate happTokenValidator, isIP bool, token string) bool {
	for _, issue := range validate(isIP, []string{token}) {
		if issue.Reason != geodataReasonAttributeMissing {
			return true
		}
	}
	return false
}

// happObservatoryWithSubjects keeps the first profile's monitor settings and
// replaces subjectSelector with the namespaced union: the original entries name
// provider tags that no longer exist under those names.
func happObservatoryWithSubjects(base json.RawMessage, subjects []string) json.RawMessage {
	if len(base) == 0 {
		return nil
	}
	merged := happObservatoryObject(base)
	if merged == nil {
		return nil
	}
	merged["subjectSelector"] = happSubjectList(subjects)
	return happMarshalAny(merged)
}

func happSubjectList(subjects []string) []any {
	out := make([]any, 0, len(subjects))
	seen := make(map[string]bool, len(subjects))
	for _, subject := range subjects {
		if subject == "" || seen[subject] {
			continue
		}
		seen[subject] = true
		out = append(out, subject)
	}
	return out
}

func happObservatoryPreviewSubjects(raw json.RawMessage, prefix string) []string {
	subjects := happObservatorySubjects(raw)
	out := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		out = append(out, prefix+subject)
	}
	return out
}

func happObservatoryObject(raw json.RawMessage) map[string]any {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil
	}
	return obj
}

func happObservatorySubjects(raw json.RawMessage) []string {
	obj := happObservatoryObject(raw)
	if obj == nil {
		return nil
	}
	values, _ := obj["subjectSelector"].([]any)
	out := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok && text != "" {
			out = append(out, text)
		}
	}
	return out
}

func (p *happPlan) warn(format string, args ...any) {
	message := format
	if len(args) > 0 {
		message = fmt.Sprintf(format, args...)
	}
	for _, existing := range p.Warnings {
		if existing == message {
			return
		}
	}
	p.Warnings = append(p.Warnings, message)
}

func happRuleHash(rule map[string]any) (string, error) {
	encoded, err := json.Marshal(rule)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func happAnyOutboundHasPrefix(outboundTags map[string]string, selector string) bool {
	for _, tag := range outboundTags {
		if strings.HasPrefix(tag, selector) {
			return true
		}
	}
	return false
}

func happJSONText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	return trimmed
}

func happMarshalAny(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

func deepCopyJSONObject(value map[string]any) (map[string]any, bool) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var copyValue map[string]any
	if err := json.Unmarshal(encoded, &copyValue); err != nil {
		return nil, false
	}
	return copyValue, true
}
