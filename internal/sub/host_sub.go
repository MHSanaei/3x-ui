package sub

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
)

// hostBinding is how a client's host binding applies to one inbound.
type hostBinding int

const (
	hostBindingNone   hostBinding = iota // nothing bound here: the inbound's own hosts apply
	hostBindingClosed                    // bound, but no bound host survives: render nothing
	hostBindingBound                     // render only the returned bound hosts of this inbound
)

// clientHostBinding resolves the client's bound host rules against one inbound. A deleted bound host
// closes only the inbound it served; ids that resolve to no inbound at all fail closed everywhere.
func (s *SubService) clientHostBinding(inbound *model.Inbound, client model.Client) (hostBinding, []*model.Host) {
	ids := model.EffectiveClientHostRuleIds(client)
	db := s.db()
	if len(ids) == 0 || db == nil {
		return hostBindingNone, nil
	}
	if err := s.loadBoundHosts(ids); err != nil {
		logger.Warning("SubService - clientHostBinding:", err)
		s.hostRulesErr = err
		return hostBindingClosed, nil
	}
	var here []*model.Host
	known, servedHere := false, false
	for _, id := range ids {
		if h := s.boundHosts[id]; h != nil {
			known = true
			if h.InboundId == inbound.Id {
				here = append(here, h)
			}
		} else if inboundId, deleted := s.deletedHostInbound[id]; deleted {
			known = true
			servedHere = servedHere || inboundId == inbound.Id
		}
	}
	switch {
	case len(here) > 0:
		return hostBindingBound, here
	case !known || servedHere:
		return hostBindingClosed, nil
	}
	return hostBindingNone, nil
}

// loadBoundHosts reads the host rows of ids this request has not read yet, and for a deleted one
// the inbound it served.
func (s *SubService) loadBoundHosts(ids []int) error {
	var missing []int
	for _, id := range ids {
		if _, read := s.boundHosts[id]; !read {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	var rows []*model.Host
	if err := s.db().Where("id IN ?", missing).Find(&rows).Error; err != nil {
		return err
	}
	read := make(map[int]*model.Host, len(missing))
	for _, row := range rows {
		read[row.Id] = row
	}
	gone := slices.DeleteFunc(missing, func(id int) bool { return read[id] != nil })
	var tombstones []model.HostTombstone
	if len(gone) > 0 {
		if err := s.db().Where("host_id IN ?", gone).Find(&tombstones).Error; err != nil {
			return err
		}
	}
	if s.boundHosts == nil {
		s.boundHosts = map[int]*model.Host{}
		s.deletedHostInbound = map[int]int{}
	}
	maps.Copy(s.boundHosts, read)
	for _, id := range gone {
		s.boundHosts[id] = nil
	}
	for _, tomb := range tombstones {
		s.deletedHostInbound[tomb.HostId] = tomb.InboundId
	}
	return nil
}

// clientHostEndpoints returns the endpoints of the client's usable bound hosts on this inbound, or
// baseEps when nothing is bound here; (nil, true) fails closed, and the caller still accounts the client.
func (s *SubService) clientHostEndpoints(inbound *model.Inbound, client model.Client, format string, baseEps []map[string]any) ([]map[string]any, bool) {
	state, hosts := s.clientHostBinding(inbound, client)
	switch state {
	case hostBindingNone:
		return baseEps, false
	case hostBindingClosed:
		return nil, true
	}
	defaultDest := s.resolveInboundAddress(inbound)
	var eps []map[string]any
	for _, h := range hosts {
		if h.IsDisabled || slices.Contains(h.ExcludeFromSubTypes, format) {
			continue
		}
		eps = append(eps, s.hostEndpointMaps(h, defaultDest, inbound.Port)...)
	}
	return eps, true
}

// clientHostVariants narrows the hosts-first variants of an inbound to the client's bound hosts;
// closed reports a binding that leaves this client nothing to render on the inbound.
func (s *SubService) clientHostVariants(inbound *model.Inbound, client model.Client, format string) (variants []subscriptionHostVariant, closed bool) {
	all := s.subscriptionHostVariants(inbound, format)
	state, hosts := s.clientHostBinding(inbound, client)
	switch state {
	case hostBindingNone:
		return all, len(all) == 0
	case hostBindingClosed:
		return nil, true
	}
	for _, v := range all {
		if v.host != nil && slices.ContainsFunc(hosts, func(h *model.Host) bool { return h.Id == v.host.Id }) {
			variants = append(variants, v)
		}
	}
	return variants, len(variants) == 0
}

// hostEndpoints returns the externalProxy-shaped endpoints of the inbound's enabled hosts for format, nil without any;
// closed reports that all of them are excluded from format, so the inbound renders nothing there.
func (s *SubService) hostEndpoints(inbound *model.Inbound, format string) (eps []map[string]any, closed bool) {
	hosts := s.hostsForInbound(inbound)
	if len(hosts) == 0 {
		return nil, s.hostRulesErr != nil
	}
	defaultDest := s.resolveInboundAddress(inbound)
	enabled := 0
	for _, h := range hosts {
		if h.IsDisabled {
			continue
		}
		enabled++
		if slices.Contains(h.ExcludeFromSubTypes, format) {
			continue
		}
		eps = append(eps, s.hostEndpointMaps(h, defaultDest, inbound.Port)...)
	}
	return eps, enabled > 0 && len(eps) == 0
}

// hostEndpointMaps is one host's externalProxy entries: a CIDR address expands into RandomCount
// random addresses from the range, any other address is a single entry.
func (s *SubService) hostEndpointMaps(h *model.Host, defaultDest string, defaultPort int) []map[string]any {
	shared := s.sharedHostSni(h)
	if IsCIDR(h.Address) {
		count := max(h.RandomCount, 1)
		if ips, err := RandomIPsFromCIDR(h.Address, count); err == nil && len(ips) > 0 {
			eps := make([]map[string]any, 0, len(ips))
			for i, ip := range ips {
				hCopy := *h
				hCopy.Address = ip
				if len(ips) > 1 {
					if h.Remark != "" {
						hCopy.Remark = fmt.Sprintf("%s - %d", h.Remark, i+1)
					} else {
						hCopy.Remark = fmt.Sprintf("%d", i+1)
					}
				}
				hCopy.Sni = endpointSni(h, shared)
				eps = append(eps, hostToExternalProxyMap(&hCopy, defaultDest, defaultPort))
			}
			return eps
		}
	}

	hCopy := *h
	hCopy.Sni = endpointSni(h, shared)
	return []map[string]any{hostToExternalProxyMap(&hCopy, defaultDest, defaultPort)}
}

// endpointSni is the SNI one endpoint of h advertises: the request's shared pick, a fresh random
// entry of a multi-SNI pool, or the single SNI; the address and blank overrides apply later.
func endpointSni(h *model.Host, shared string) string {
	switch {
	case shared != "":
		return shared
	case len(h.Snis) > 1:
		return randomSni(h.Snis)
	}
	return h.Sni
}

// sharedHostSni picks one SNI per host group, pool and request, so every endpoint of the group with
// that pool carries the same one; "" when h does not share.
func (s *SubService) sharedHostSni(h *model.Host) string {
	if !h.SniSharedRandom || len(h.Snis) < 2 {
		return ""
	}
	key := hostOrderGroupID(h) + " " + strings.Join(h.Snis, ",")
	if sni, ok := s.sharedGroupSni[key]; ok {
		return sni
	}
	if s.sharedGroupSni == nil {
		s.sharedGroupSni = make(map[string]string)
	}
	sni := randomSni(h.Snis)
	s.sharedGroupSni[key] = sni
	return sni
}

func randomSni(snis []string) string {
	idx, err := rand.Int(rand.Reader, big.NewInt(int64(len(snis))))
	if err != nil {
		return snis[0]
	}
	return snis[idx.Int64()]
}

// hostToExternalProxyMap projects a Host onto the externalProxy entry shape the
// raw/json/clash renderers already consume. Address/port fall back to the
// inbound's own when the host leaves them blank (override-only host).
func hostToExternalProxyMap(h *model.Host, defaultDest string, defaultPort int) map[string]any {
	dest := h.Address
	if dest == "" {
		dest = defaultDest
	}
	port := h.Port
	if port == 0 {
		port = defaultPort
	}
	ep := map[string]any{
		"forceTls": hostSecurityToForceTls(h.Security),
		"dest":     dest,
		"port":     float64(port),
		"remark":   h.Remark,
		// Marks this as a host (not a legacy externalProxy) entry so host-only
		// behaviors (e.g. reality SNI/fp override) apply without touching the
		// legacy externalProxy path. Not emitted into output.
		"isHost": true,
	}
	sni := h.Sni
	if h.OverrideSniFromAddress {
		sni = dest
	}
	if h.KeepSniBlank {
		ep["keepSniBlank"] = true
	} else if sni != "" {
		ep["sni"] = sni
	}
	if h.Fingerprint != "" {
		ep["fingerprint"] = h.Fingerprint
	}
	if h.CipherSuites != "" {
		ep["cipherSuites"] = h.CipherSuites
	}
	if len(h.Alpn) > 0 {
		ep["alpn"] = stringsToAnySlice(h.Alpn)
	}
	if len(h.PinnedPeerCertSha256) > 0 {
		ep["pinnedPeerCertSha256"] = stringsToAnySlice(h.PinnedPeerCertSha256)
	}
	if h.EchConfigList != "" {
		ep["echConfigList"] = h.EchConfigList
	}
	if h.VerifyPeerCertByName != "" {
		ep["verifyPeerCertByName"] = h.VerifyPeerCertByName
	}
	if h.AllowInsecure {
		ep["allowInsecure"] = true
	}
	if h.HostHeader != "" {
		ep["hostHeader"] = h.HostHeader
	}
	if h.Path != "" {
		ep["path"] = h.Path
	}
	if h.MihomoIpVersion != "" {
		ep["mihomoIpVersion"] = h.MihomoIpVersion
	}
	if h.MihomoX25519 {
		ep["mihomoX25519"] = true
	}
	if h.SockoptParams != "" {
		ep["sockoptParams"] = h.SockoptParams
	}
	if h.MuxParams != "" {
		ep["muxParams"] = h.MuxParams
	}
	if h.FinalMask != "" {
		ep["finalMask"] = h.FinalMask
	}
	if h.VlessRoute != "" {
		ep["vlessRoute"] = h.VlessRoute
	}
	if h.ServerDescription != "" {
		ep["serverDescription"] = h.ServerDescription
	}
	return ep
}

// hostMuxOverride returns a host's muxParams when it is valid JSON, else "".
// Used to override the JSON outbound's mux for that host.
func hostMuxOverride(ep map[string]any) string {
	mp, ok := ep["muxParams"].(string)
	if ok && mp != "" && json.Valid([]byte(mp)) {
		return mp
	}
	return ""
}

// applyHostStreamOverrides injects a host's free-JSON stream overrides into the
// per-host stream the JSON/Clash renderers build: sockoptParams (re-added since
// the base stream strips sockopt) and finalMask. No-op for legacy externalProxy
// entries (which never carry these keys), so existing output is unchanged.
func applyHostStreamOverrides(ep map[string]any, stream map[string]any) {
	if hh, ok := ep["hostHeader"].(string); ok && hh != "" {
		for _, key := range []string{"wsSettings", "httpupgradeSettings", "xhttpSettings"} {
			if ts, ok := stream[key].(map[string]any); ok && ts != nil {
				ts["host"] = hh
			}
		}
		if request := httpHeaderRequest(stream); request != nil {
			headers, _ := request["headers"].(map[string]any)
			headers = maps.Clone(headers)
			maps.DeleteFunc(headers, func(name string, _ any) bool { return strings.EqualFold(name, "host") })
			if headers == nil {
				headers = map[string]any{}
			}
			headers["Host"] = []any{hh}
			request["headers"] = headers
		}
	}
	if p, ok := ep["path"].(string); ok && p != "" {
		for _, key := range []string{"wsSettings", "httpupgradeSettings", "xhttpSettings"} {
			if ts, ok := stream[key].(map[string]any); ok && ts != nil {
				ts["path"] = p
			}
		}
		if request := httpHeaderRequest(stream); request != nil {
			request["path"] = []any{p}
		}
	}
	if sp, ok := ep["sockoptParams"].(string); ok && sp != "" {
		var sockopt map[string]any
		if json.Unmarshal([]byte(sp), &sockopt) == nil && len(sockopt) > 0 {
			stream["sockopt"] = sockopt
		}
	}
	// Host finalmask: merge the host's masks into the stream's finalmask. The JSON renderer
	// sends it; Clash leaves out a node whose masks mihomo would have to undo.
	if masks := hostFinalMask(ep); masks != nil {
		if merged := mergeHostFinalMask(stream["finalmask"], masks); len(merged) > 0 {
			stream["finalmask"] = merged
		}
	}
	// Reality SNI override (host only): the stream is already in client form, and xray
	// refuses a reality client carrying the server-side serverNames list (#6690).
	if isHostEndpoint(ep) {
		if sec, _ := stream["security"].(string); sec == "reality" {
			if rs, ok := stream["realitySettings"].(map[string]any); ok && rs != nil {
				if sni, ok := externalProxySNI(ep); ok {
					rs["serverName"] = sni
				}
				if fp, ok := ep["fingerprint"].(string); ok && fp != "" {
					rs["fingerprint"] = fp
				}
			}
		}
	}
}

// httpHeaderRequest returns the request of a TCP "http" header, which has a host and a path as
// WebSocket does; nil for every other stream.
func httpHeaderRequest(stream map[string]any) map[string]any {
	tcp, _ := stream["tcpSettings"].(map[string]any)
	header, _ := tcp["header"].(map[string]any)
	if kind, _ := header["type"].(string); kind != "http" {
		return nil
	}
	request, _ := header["request"].(map[string]any)
	if request == nil {
		request = map[string]any{}
		header["request"] = request
	}
	return request
}

// hostSecurityToForceTls maps Host.Security onto the externalProxy forceTls
// vocabulary. "reality"/"same"/"" all keep the inbound's base security ("same")
// — reality parameters can only come from the inbound itself.
func hostSecurityToForceTls(security string) string {
	switch security {
	case "tls", "none":
		return security
	default:
		return "same"
	}
}

func stringsToAnySlice(in []string) []any {
	out := make([]any, 0, len(in))
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// injectExternalProxy rewrites the inbound's StreamSettings so its externalProxy
// array is exactly eps. Host endpoints win over any legacy externalProxy.
func injectExternalProxy(inbound *model.Inbound, eps []map[string]any) {
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	if stream == nil {
		stream = map[string]any{}
	}
	arr := make([]any, len(eps))
	for i := range eps {
		arr[i] = eps[i]
	}
	stream["externalProxy"] = arr
	if b, err := json.Marshal(stream); err == nil {
		inbound.StreamSettings = string(b)
	}
}

// linkFromHosts renders a (possibly multi-line) raw link for one client using
// the given host endpoints. It renders ONLY the hosts: an empty eps yields ""
// (no legacy fallback) — the caller decides when to take the legacy path. That
// separation is what makes the zero-hosts fallback mutation-testable.
func (s *SubService) linkFromHosts(inbound *model.Inbound, client model.Client, eps []map[string]any) string {
	if len(eps) == 0 {
		return ""
	}
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	transport, _ := stream["network"].(string)
	// Clone each ep before expanding its remark template: the eps slice is
	// shared across all clients of this inbound, so the rendered (per-client)
	// remark must not leak into the next client's links.
	rendered := make([]map[string]any, len(eps))
	for i, ep := range eps {
		cp := maps.Clone(ep)
		s.renderHostRemark(inbound, client, cp, transport)
		rendered[i] = cp
	}
	clone := *inbound
	injectExternalProxy(&clone, rendered)
	return s.GetLink(&clone, client.Email)
}

// renderHostRemark expands a host endpoint's {{VAR}} remark template for one
// client in place and marks it final, so the downstream link/proxy/config
// renderers emit it verbatim (via endpointRemark) instead of re-composing it.
// No-op for non-host endpoints (legacy externalProxy / synthetic default), so
// their output stays byte-identical.
func (s *SubService) renderHostRemark(inbound *model.Inbound, client model.Client, ep map[string]any, transport string) {
	if !isHostEndpoint(ep) {
		return
	}
	tmpl, _ := ep["remark"].(string)
	security := inboundSecurity(inbound)
	if forced, _ := ep["forceTls"].(string); forced == "tls" || forced == "none" {
		security = forced
	}
	ep["remark"] = s.genHostRemark(inbound, client, tmpl, transport, security)
	ep["remarkFinal"] = true
}

// endpointRemark returns the remark to stamp on an endpoint's link/proxy/config
// entry. A host endpoint whose template was pre-expanded by renderHostRemark
// carries remarkFinal and is used verbatim; every other entry flows through the
// standard genRemark composition unchanged.
func (s *SubService) endpointRemark(inbound *model.Inbound, email string, ep map[string]any, transport string) string {
	if ep != nil {
		if final, _ := ep["remarkFinal"].(bool); final {
			r, _ := ep["remark"].(string)
			return r
		}
	}
	var extra string
	if ep != nil {
		extra, _ = ep["remark"].(string)
	}
	return s.genRemark(inbound, email, extra, transport)
}

// applyEndpointHostPath overrides the transport host header / path for a host
// endpoint. It is a no-op for legacy externalProxy entries (which never carry
// hostHeader/path) and only replaces keys the transport already emits, so it
// cannot add spurious params to e.g. a tcp link.
func applyEndpointHostPath(e ShareEndpoint, params map[string]string) {
	if e.ep == nil {
		return
	}
	if h, ok := e.ep["hostHeader"].(string); ok && h != "" {
		if _, exists := params["host"]; exists {
			params["host"] = h
		} else if _, obfs := params["plugin"]; obfs {
			params["plugin"] = httpObfsPlugin(h)
		}
	}
	if p, ok := e.ep["path"].(string); ok && p != "" {
		if _, exists := params["host"]; exists {
			params["path"] = p
		}
	}
}

// isHostEndpoint reports whether ep was synthesized from a Host (vs a legacy
// externalProxy entry), so host-only overrides stay off the legacy path.
func isHostEndpoint(ep map[string]any) bool {
	v, _ := ep["isHost"].(bool)
	return v
}

// applyEndpointRealityParams overrides a reality link's SNI + fingerprint from a
// host (reality's pbk/sid are inherited from the inbound, so they aren't touched).
// Host-only: legacy externalProxy reality links are unchanged.
func applyEndpointRealityParams(e ShareEndpoint, params map[string]string, security string) {
	if security != "reality" || e.ep == nil || !isHostEndpoint(e.ep) {
		return
	}
	if sni, ok := externalProxySNI(e.ep); ok {
		params["sni"] = sni
	}
	if fp, ok := e.ep["fingerprint"].(string); ok && fp != "" {
		params["fp"] = fp
	}
	if hostX25519Only(e.ep) {
		delete(params, "support-x25519mlkem768")
	}
}

// applyEndpointRealityObj is applyEndpointRealityParams for the VMess object form.
func applyEndpointRealityObj(e ShareEndpoint, obj map[string]any, security string) {
	if security != "reality" || e.ep == nil || !isHostEndpoint(e.ep) {
		return
	}
	if sni, ok := externalProxySNI(e.ep); ok {
		obj["sni"] = sni
	}
	if fp, ok := e.ep["fingerprint"].(string); ok && fp != "" {
		obj["fp"] = fp
	}
}

// hostX25519Only reports whether a host asks Mihomo for a plain X25519 reality
// hello instead of the ML-KEM one Xray-core 26.9.8+ requires.
func hostX25519Only(ep map[string]any) bool {
	v, _ := ep["mihomoX25519"].(bool)
	return v
}

// applyEndpointAllowInsecure adds allowInsecure=1 to a TLS/Reality link when the
// host opts into skipping cert verification. No-op for legacy externalProxy
// entries (which never carry the key) and for plaintext endpoints.
func applyEndpointAllowInsecure(e ShareEndpoint, params map[string]string, security string) {
	if (security == "tls" || security == "reality") && endpointAllowsInsecure(e) {
		params["allowInsecure"] = "1"
	}
}

func endpointAllowsInsecure(e ShareEndpoint) bool {
	insecure, _ := e.ep["allowInsecure"].(bool)
	return insecure
}

// applyEndpointFinalMask merges a host's Final Mask into the raw link's fm
// param, mirroring the applyHostStreamOverrides merge on the JSON/Clash path.
func applyEndpointFinalMask(e ShareEndpoint, params map[string]string) {
	if merged, ok := endpointFinalMask(e, params["fm"], params["type"]); ok {
		params["fm"] = merged
	}
}

// applyEndpointFinalMaskObj is applyEndpointFinalMask for the VMess object form.
func applyEndpointFinalMaskObj(e ShareEndpoint, obj map[string]any) {
	baseFm, _ := obj["fm"].(string)
	network, _ := obj["net"].(string)
	if merged, ok := endpointFinalMask(e, baseFm, network); ok {
		obj["fm"] = merged
	}
}

// hostFinalMask decodes the Final Mask a host stores as JSON text, or returns nil without one.
func hostFinalMask(ep map[string]any) map[string]any {
	raw, _ := ep["finalMask"].(string)
	var masks map[string]any
	if raw == "" || json.Unmarshal([]byte(raw), &masks) != nil || len(masks) == 0 {
		return nil
	}
	return masks
}

// mergeHostFinalMask adds the masks of a host to those its inbound's clients run; like its other
// fields, the host's QUIC params replace the inbound's.
func mergeHostFinalMask(base any, host map[string]any) map[string]any {
	maskcompat.UpgradeLegacyUDPHop(host)
	merged := mergeFinalMask(base, host)
	if quicParams, _ := host["quicParams"].(map[string]any); len(quicParams) > 0 {
		merged["quicParams"] = quicParams
	}
	return merged
}

func endpointFinalMask(e ShareEndpoint, baseFm, network string) (string, bool) {
	if e.ep == nil {
		return "", false
	}
	masks := hostFinalMask(e.ep)
	if masks == nil {
		return "", false
	}
	var base any
	if baseFm != "" {
		var baseMap map[string]any
		if json.Unmarshal([]byte(baseFm), &baseMap) == nil {
			base = baseMap
		}
	}
	merged := mergeHostFinalMask(base, masks)
	streamcompat.ReplaceRefusedValues(map[string]any{"network": network, "finalmask": merged})
	return marshalFinalMask(merged)
}

// applyEndpointHostPathObj is applyEndpointHostPath for the VMess object form.
func applyEndpointHostPathObj(e ShareEndpoint, obj map[string]any) {
	if e.ep == nil {
		return
	}
	if h, ok := e.ep["hostHeader"].(string); ok && h != "" {
		if _, exists := obj["host"]; exists {
			obj["host"] = h
		}
	}
	// gRPC keeps its service name in "path" and mKCP its seed; only a transport with a host has a path.
	if p, ok := e.ep["path"].(string); ok && p != "" {
		if _, exists := obj["host"]; exists {
			obj["path"] = p
		}
	}
}
