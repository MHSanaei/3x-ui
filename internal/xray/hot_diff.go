package xray

import (
	"bytes"
	"encoding/json"
	"maps"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
)

// HotDiff describes the gRPC API operations needed to bring a running Xray
// instance from one generated config to another without restarting the
// process. It only covers the sections Xray can reload at runtime: inbounds,
// outbounds and routing rules/balancers.
type HotDiff struct {
	TuicRelayChanges   []InboundReplacement
	RemovedInboundTags []string
	AddedInbounds      [][]byte
	RemovedUsers       []UserOp
	AddedUsers         []UserOp
	// DroppedClients are emails an inbound that survives the change stopped
	// serving, including the protocols diffInboundUsers will not diff.
	DroppedClients      []UserOp
	RemovedOutboundTags []string
	AddedOutbounds      [][]byte
	RoutingConfig       []byte // full new routing section; nil when unchanged
}

// InboundReplacement is verified independently of ordinary hot changes.
type InboundReplacement struct {
	Previous *InboundConfig
	Next     *InboundConfig
}

// UserOp is a per-user AlterInbound operation; User is nil for removals, except a
// WireGuard peer's, which is removed by its public key.
type UserOp struct {
	Tag      string
	Protocol string
	Email    string
	User     map[string]any
}

// DropsUsers reports users removed without being re-added under the same tag:
// a disable or a delete, where an edit re-adds the email with new values.
func (d *HotDiff) DropsUsers() bool {
	if len(d.DroppedClients) > 0 {
		return true
	}
	if len(d.RemovedUsers) == 0 {
		return false
	}
	readded := make(map[string]struct{}, len(d.AddedUsers))
	for _, u := range d.AddedUsers {
		readded[u.Tag+"\x00"+u.Email] = struct{}{}
	}
	for _, u := range d.RemovedUsers {
		// A WireGuard session ends with its peer; nothing is left running to drop.
		if u.Protocol == "wireguard" {
			continue
		}
		if _, ok := readded[u.Tag+"\x00"+u.Email]; !ok {
			return true
		}
	}
	return false
}

// DropsServedClients reports whether newCfg stops authorizing a client oldCfg
// served, even when the rest of the change has no hot-apply path.
func DropsServedClients(oldCfg, newCfg *Config) bool {
	if oldCfg == nil || newCfg == nil {
		return false
	}
	if newByTag, tagged := inboundsByTag(newCfg.InboundConfigs); tagged {
		for i := range oldCfg.InboundConfigs {
			oldIb := &oldCfg.InboundConfigs[i]
			if oldIb.TuicRelay {
				continue
			}
			newIb, exists := newByTag[oldIb.Tag]
			if !exists {
				// A removed handler ends its clients' sessions even when another
				// handler still serves the email; an equivalent handler is a rename.
				if len(InboundClientEmails(oldIb)) > 0 && !hasEquivalentHandler(oldIb, newCfg.InboundConfigs) {
					return true
				}
				continue
			}
			if inboundEqualNormalized(oldIb, newIb) {
				continue
			}
			if len(droppedClients(oldIb, newIb)) > 0 {
				return true
			}
		}
	}
	newEmails := ClientEmails(newCfg)
	for email := range ClientEmails(oldCfg) {
		if _, served := newEmails[email]; !served {
			return true
		}
	}
	return false
}

// hasEquivalentHandler recognizes a renamed inbound: same listener and clients under another tag.
func hasEquivalentHandler(old *InboundConfig, inbounds []InboundConfig) bool {
	candidate := *old
	candidate.Tag = ""
	for i := range inbounds {
		other := inbounds[i]
		other.Tag = ""
		if inboundEqualNormalized(&candidate, &other) {
			return true
		}
	}
	return false
}

// Empty reports whether the diff contains no operations.
func (d *HotDiff) Empty() bool {
	return len(d.TuicRelayChanges) == 0 && len(d.RemovedInboundTags) == 0 &&
		len(d.AddedInbounds) == 0 &&
		len(d.RemovedUsers) == 0 &&
		len(d.AddedUsers) == 0 &&
		len(d.RemovedOutboundTags) == 0 &&
		len(d.AddedOutbounds) == 0 &&
		d.RoutingConfig == nil
}

// ComputeHotDiff compares two generated configs and returns the API operations
// that transform a running instance from oldCfg to newCfg. ok is false when
// the change touches anything that has no runtime reload API (log, dns,
// policy, ...) and therefore requires a full process restart.
func ComputeHotDiff(oldCfg, newCfg *Config) (*HotDiff, bool) {
	if oldCfg == nil || newCfg == nil {
		return nil, false
	}

	// Sections without a reload API must be semantically identical.
	// Comparison is whitespace-insensitive: a template save that merely
	// reformats the JSON (frontend textarea, API clients) must not be
	// mistaken for a real change that forces a restart.
	static := []struct {
		name     string
		old, new json_util.RawMessage
	}{
		{"log", oldCfg.LogConfig, newCfg.LogConfig},
		{"dns", oldCfg.DNSConfig, newCfg.DNSConfig},
		{"transport", oldCfg.Transport, newCfg.Transport},
		{"policy", oldCfg.Policy, newCfg.Policy},
		{"api", oldCfg.API, newCfg.API},
		{"stats", oldCfg.Stats, newCfg.Stats},
		{"reverse", oldCfg.Reverse, newCfg.Reverse},
		{"fakedns", oldCfg.FakeDNS, newCfg.FakeDNS},
		{"observatory", oldCfg.Observatory, newCfg.Observatory},
		{"burstObservatory", oldCfg.BurstObservatory, newCfg.BurstObservatory},
		{"metrics", oldCfg.Metrics, newCfg.Metrics},
		{"geodata", oldCfg.Geodata, newCfg.Geodata},
		{"env", oldCfg.Env, newCfg.Env},
	}
	for _, section := range static {
		if !rawEqualNormalized(section.old, section.new) {
			logger.Debug("hot diff: section [", section.name, "] changed and has no reload API")
			return nil, false
		}
	}

	diff := &HotDiff{}

	if ok := diffInbounds(oldCfg, newCfg, diff); !ok {
		logger.Debug("hot diff: inbound change is not API-applicable")
		return nil, false
	}
	if ok := diffOutbounds(oldCfg, newCfg, diff); !ok {
		logger.Debug("hot diff: outbound change is not API-applicable (default outbound or tags)")
		return nil, false
	}
	if ok := diffRouting(oldCfg, newCfg, diff); !ok {
		logger.Debug("hot diff: routing change is not API-applicable (domainStrategy or section shape)")
		return nil, false
	}

	return diff, true
}

// diffInbounds fills diff with inbound removals/additions (a changed inbound
// becomes remove+add). The api inbound carries the gRPC server the panel is
// talking through, so any change touching it forces a restart.
func diffInbounds(oldCfg, newCfg *Config, diff *HotDiff) bool {
	oldByTag, ok := inboundsByTag(oldCfg.InboundConfigs)
	if !ok {
		return false
	}
	newByTag, ok := inboundsByTag(newCfg.InboundConfigs)
	if !ok {
		return false
	}

	apiTag := apiTagFromConfig(newCfg.API)

	for i := range oldCfg.InboundConfigs {
		oldIb := &oldCfg.InboundConfigs[i]
		newIb, exists := newByTag[oldIb.Tag]
		if exists && inboundEqualNormalized(oldIb, newIb) {
			continue
		}
		if oldIb.Tag == apiTag || oldIb.Tag == "api" {
			return false
		}
		if oldIb.TuicRelay && (!exists || newIb.TuicRelay) {
			diff.TuicRelayChanges = append(diff.TuicRelayChanges, InboundReplacement{Previous: oldIb, Next: newIb})
			continue
		}
		if exists && (inboundHasReverseClient(oldIb) || inboundHasReverseClient(newIb)) {
			logger.Debug("hot diff: inbound [", oldIb.Tag, "] carries a reverse-tagged client, forcing a full restart instead of a hot swap")
			return false
		}
		if exists && !oldIb.TuicRelay {
			diff.DroppedClients = append(diff.DroppedClients, droppedClients(oldIb, newIb)...)
		}
		if exists && diffInboundUsers(oldIb, newIb, diff) {
			continue
		}
		if exists && (inboundUsesReality(oldIb) || inboundUsesReality(newIb)) {
			logger.Debug("hot diff: inbound [", oldIb.Tag, "] REALITY configuration changed; a gRPC remove+add does not reliably rebuild the REALITY authenticator, forcing a full restart")
			return false
		}
		if exists && (InboundUsesTproxy(oldIb) || InboundUsesTproxy(newIb)) {
			logger.Debug("hot diff: inbound [", oldIb.Tag, "] is a TPROXY target; a gRPC add reports success but does not reliably bind a working listener, forcing a full restart instead of a hot swap")
			return false
		}
		if exists && (inboundUsesSocksAccounts(oldIb) || inboundUsesSocksAccounts(newIb)) {
			logger.Debug("hot diff: inbound [", oldIb.Tag, "] is a password-auth SOCKS5 inbound (e.g. the AmneziaWG relay); a gRPC remove+add reports success but was observed in production to silently drop an account, forcing a full restart instead of a hot swap")
			return false
		}
		diff.RemovedInboundTags = append(diff.RemovedInboundTags, oldIb.Tag)
		if exists {
			raw, err := json.Marshal(newIb)
			if err != nil {
				return false
			}
			diff.AddedInbounds = append(diff.AddedInbounds, raw)
		}
	}
	for i := range newCfg.InboundConfigs {
		newIb := &newCfg.InboundConfigs[i]
		if _, exists := oldByTag[newIb.Tag]; exists {
			continue
		}
		if newIb.Tag == apiTag || newIb.Tag == "api" {
			return false
		}
		if newIb.TuicRelay {
			diff.TuicRelayChanges = append(diff.TuicRelayChanges, InboundReplacement{Next: newIb})
			continue
		}
		if InboundUsesTproxy(newIb) {
			logger.Debug("hot diff: new inbound [", newIb.Tag, "] is a TPROXY target (e.g. internal/amneziawg's Xray egress bridge); a gRPC add reports success but does not reliably bind a working listener, forcing a full restart instead of a hot add")
			return false
		}
		if inboundUsesSocksAccounts(newIb) {
			logger.Debug("hot diff: new inbound [", newIb.Tag, "] is a password-auth SOCKS5 inbound (e.g. the AmneziaWG relay); forcing a full restart instead of a hot add, same reasoning as the existing-inbound case above")
			return false
		}
		raw, err := json.Marshal(newIb)
		if err != nil {
			return false
		}
		diff.AddedInbounds = append(diff.AddedInbounds, raw)
	}
	return true
}

// ClientEmails returns every configured client email across cfg's inbounds.
func ClientEmails(cfg *Config) map[string]struct{} {
	emails := make(map[string]struct{})
	if cfg == nil {
		return emails
	}
	for i := range cfg.InboundConfigs {
		addInboundClientEmails(emails, &cfg.InboundConfigs[i])
	}
	return emails
}

// InboundClientEmails returns every configured client email in one inbound.
func InboundClientEmails(inbound *InboundConfig) map[string]struct{} {
	emails := make(map[string]struct{})
	addInboundClientEmails(emails, inbound)
	return emails
}

func addInboundClientEmails(dst map[string]struct{}, inbound *InboundConfig) {
	// TUIC ends its own clients' sessions, so its relay must not count as serving them.
	if inbound == nil || inbound.TuicRelay {
		return
	}
	var settings struct {
		Clients []struct {
			Email string
		}
	}
	if err := json.Unmarshal(inbound.Settings, &settings); err != nil {
		return
	}
	for _, client := range settings.Clients {
		if client.Email != "" {
			dst[client.Email] = struct{}{}
		}
	}
}

// droppedClients lists the emails an inbound present in both configs stopped
// serving, whatever its protocol: settings.clients is the shape they all share.
func droppedClients(oldIb, newIb *InboundConfig) []UserOp {
	oldClients, _, ok := splitSettingsClients(oldIb.Settings)
	if !ok {
		return nil
	}
	newClients, _, ok := splitSettingsClients(newIb.Settings)
	if !ok {
		return nil
	}
	var dropped []UserOp
	for email := range oldClients {
		if _, still := newClients[email]; !still {
			dropped = append(dropped, UserOp{Tag: newIb.Tag, Protocol: newIb.Protocol, Email: email})
		}
	}
	return dropped
}

// InboundUserOps returns the per-user ops that bring a running inbound from oldIb
// to newIb; ok is false when only rebuilding its handler can apply the change.
func InboundUserOps(oldIb, newIb *InboundConfig) (*HotDiff, bool) {
	diff := &HotDiff{}
	if inboundEqualNormalized(oldIb, newIb) {
		return diff, true
	}
	if !diffInboundUsers(oldIb, newIb, diff) {
		return nil, false
	}
	return diff, true
}

var userDiffableProtocols = map[string]struct{}{"vless": {}, "vmess": {}, "trojan": {}, "hysteria": {}, "masque": {}, "shadowsocks": {}}

// diffInboundUsers emits AlterInbound ops for changes to users or WireGuard peers
// while keeping the existing handler and listener.
func diffInboundUsers(oldIb, newIb *InboundConfig, diff *HotDiff) bool {
	if oldIb.Port != newIb.Port || oldIb.Protocol != newIb.Protocol || oldIb.Tag != newIb.Tag {
		return false
	}
	if !rawEqualNormalized(oldIb.Listen, newIb.Listen) ||
		!rawEqualNormalized(oldIb.StreamSettings, newIb.StreamSettings) ||
		!rawEqualNormalized(oldIb.Sniffing, newIb.Sniffing) {
		return false
	}
	if oldIb.Protocol == "wireguard" {
		return diffWireguardPeers(oldIb, newIb, diff)
	}
	if _, ok := userDiffableProtocols[oldIb.Protocol]; !ok {
		return false
	}
	oldClients, oldRest, ok := splitSettingsClients(oldIb.Settings)
	if !ok {
		return false
	}
	newClients, newRest, ok := splitSettingsClients(newIb.Settings)
	if !ok {
		return false
	}
	if !bytes.Equal(oldRest, newRest) {
		return false
	}
	cipher := ""
	if newIb.Protocol == "shadowsocks" {
		cipher = shadowsocksSettingsMethod(newRest)
	}
	var vlessTestseed []uint32
	var vlessFlow string
	if newIb.Protocol == "vless" {
		vlessTestseed = vlessSettingsTestseed(newRest)
		var flowOK bool
		vlessFlow, flowOK = vlessSettingsFlow(newRest)
		if !flowOK {
			return false
		}
	}
	for email, oldC := range oldClients {
		newC, exists := newClients[email]
		if exists && bytes.Equal(oldC.norm, newC.norm) {
			continue
		}
		diff.RemovedUsers = append(diff.RemovedUsers, UserOp{Tag: oldIb.Tag, Protocol: oldIb.Protocol, Email: email})
		if exists {
			user, ok := prepareInboundHotUser(newIb.Protocol, newC.user, cipher, vlessTestseed, vlessFlow)
			if !ok {
				return false
			}
			diff.AddedUsers = append(diff.AddedUsers, UserOp{Tag: oldIb.Tag, Protocol: oldIb.Protocol, Email: email, User: user})
		}
	}
	for email, newC := range newClients {
		if _, exists := oldClients[email]; !exists {
			user, ok := prepareInboundHotUser(newIb.Protocol, newC.user, cipher, vlessTestseed, vlessFlow)
			if !ok {
				return false
			}
			diff.AddedUsers = append(diff.AddedUsers, UserOp{Tag: oldIb.Tag, Protocol: oldIb.Protocol, Email: email, User: user})
		}
	}
	return true
}

// shadowsocksSettingsMethod reads the inbound-level method: 2022 clients carry
// none, and AddUser needs it to pick the account type the running inbound expects.
func shadowsocksSettingsMethod(rest []byte) string {
	var settings struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(rest, &settings) != nil {
		return ""
	}
	return settings.Method
}

// vlessSettingsTestseed reads the inbound-level testseed that Xray-core's config
// loader applies to clients whose own testseed has fewer than four values.
func vlessSettingsTestseed(rest []byte) []uint32 {
	members, ok := decodeJSONObject(rest)
	if !ok {
		return nil
	}
	lastIdx := -1
	for i, m := range members {
		if strings.EqualFold(m.key, "testseed") {
			lastIdx = i
		}
	}
	if lastIdx < 0 {
		return nil
	}
	seed, err := parseVLESSTestseedJSON(members[lastIdx].val)
	if err != nil {
		return nil
	}
	return seed
}

// VLESSSettingsFlow reads the top-level settings.flow inherited by empty client flows.
func VLESSSettingsFlow(raw json_util.RawMessage) (string, bool) {
	return vlessSettingsFlow(raw)
}

func vlessSettingsFlow(raw []byte) (string, bool) {
	members, ok := decodeJSONObject(raw)
	if !ok {
		return "", false
	}
	var (
		found bool
		flow  string
	)
	for _, m := range members {
		if !strings.EqualFold(m.key, "flow") {
			continue
		}
		if found || m.key != "flow" {
			return "", false
		}
		trimmed := bytes.TrimSpace(m.val)
		if bytes.Equal(trimmed, []byte("null")) {
			found = true
			continue
		}
		var val string
		if json.Unmarshal(trimmed, &val) != nil {
			return "", false
		}
		flow = val
		found = true
	}
	return flow, true
}

// resolveVLESSUserFlow verifies canonical lowercase flow on a VLESS user and reports root inheritance.
func resolveVLESSUserFlow(user map[string]any, rootFlow string) (applyRoot bool, ok bool) {
	var (
		hasFlow bool
		flow    string
	)
	for k, v := range user {
		if !strings.EqualFold(k, "flow") {
			continue
		}
		if k != "flow" || hasFlow {
			return false, false
		}
		s, isStr := v.(string)
		if !isStr {
			return false, false
		}
		flow = s
		hasFlow = true
	}
	return rootFlow != "" && flow == "", true
}

func prepareInboundHotUser(protocol string, user map[string]any, cipher string, vlessTestseed []uint32, vlessFlow string) (map[string]any, bool) {
	applyFlow := ""
	if protocol == "vless" {
		applyRoot, ok := resolveVLESSUserFlow(user, vlessFlow)
		if !ok {
			return nil, false
		}
		if applyRoot {
			applyFlow = vlessFlow
		}
	}
	out := userWithInboundDefaults(user, cipher, vlessTestseed)
	if applyFlow == "" {
		return out, true
	}
	cloned := maps.Clone(out)
	cloned["flow"] = applyFlow
	return cloned, true
}

func userWithInboundDefaults(user map[string]any, cipher string, vlessTestseed []uint32) map[string]any {
	needsCipher := cipher != ""
	needsTestseed := len(vlessTestseed) >= 4 && len(parseVLESSTestseed(lookupVLESSTestseedValue(user))) < 4
	if !needsCipher && !needsTestseed {
		return user
	}
	cloned := maps.Clone(user)
	if needsCipher {
		cloned["cipher"] = cipher
	}
	if needsTestseed {
		for k := range cloned {
			if strings.EqualFold(k, "testseed") {
				delete(cloned, k)
			}
		}
		cloned["testseed"] = vlessTestseed
	}
	return cloned
}

type clientEntry struct {
	user map[string]any
	norm []byte
}

// splitSettingsClients indexes settings.clients by email and returns the rest of
// the settings in canonical form; ok is false when a client has no unique email.
func splitSettingsClients(raw json_util.RawMessage) (map[string]clientEntry, []byte, bool) {
	if len(raw) == 0 {
		return nil, nil, false
	}
	settings := map[string]any{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&settings); err != nil {
		return nil, nil, false
	}
	clientsRaw, hasClients := settings["clients"].([]any)
	if !hasClients {
		return nil, nil, false
	}
	clients := make(map[string]clientEntry, len(clientsRaw))
	for _, c := range clientsRaw {
		obj, ok := c.(map[string]any)
		if !ok {
			return nil, nil, false
		}
		email, _ := obj["email"].(string)
		if email == "" {
			return nil, nil, false
		}
		if _, dup := clients[email]; dup {
			return nil, nil, false
		}
		norm, err := json.Marshal(obj)
		if err != nil {
			return nil, nil, false
		}
		clients[email] = clientEntry{user: obj, norm: norm}
	}
	delete(settings, "clients")
	rest, err := json.Marshal(settings)
	if err != nil {
		return nil, nil, false
	}
	return clients, rest, true
}

func inboundUsesReality(ib *InboundConfig) bool {
	if ib == nil || len(ib.StreamSettings) == 0 {
		return false
	}
	var stream struct {
		Security string `json:"security"`
	}
	if err := json.Unmarshal(ib.StreamSettings, &stream); err != nil {
		return false
	}
	return stream.Security == "reality"
}

// InboundUsesTproxy: a sockopt.tproxy inbound (the tunnel protocol's TProxy
// mode) hot-adds over gRPC "successfully" but binds no listener — restart.
func InboundUsesTproxy(ib *InboundConfig) bool {
	if ib == nil || len(ib.StreamSettings) == 0 {
		return false
	}
	var stream struct {
		Sockopt struct {
			Tproxy string `json:"tproxy"`
		} `json:"sockopt"`
	}
	if err := json.Unmarshal(ib.StreamSettings, &stream); err != nil {
		return false
	}
	return stream.Sockopt.Tproxy != "" && stream.Sockopt.Tproxy != "off"
}

// inboundUsesSocksAccounts reports whether an inbound is a password-auth
// SOCKS5 inbound. AmneziaWG generates this shape through
// injectAmneziawgnetSocks in internal/web/service/xray.go.
// The panel, per-node and MTProto egress bridges use "noauth" without
// per-account identity, so this check does not affect those bridges.
//
// Real production incident, not a theoretical concern: a single client
// edit under an AmneziaWG inbound left this inbound's settings unchanged in
// every way relevant to accounts.user was already correct in the freshly
// regenerated config, yet the account for a peer whose email contained
// non-ASCII characters silently vanished from the running Xray process
// after a gRPC remove+add hot swap -- while a full process restart (reading
// the same JSON straight from disk) always produced the correct account
// list. socks isn't in userDiffableProtocols (that only covers vless/vmess/
// trojan, which use a wholly different clients+email shape, not
// accounts+user), so without this check any settings drift on this inbound
// -- even one unrelated to the account list itself -- falls through to the
// generic remove+add path and can reproduce the same silent drop. Forcing a
// full restart here is the same defensive choice already made above for
// REALITY and TPROXY.
func inboundUsesSocksAccounts(ib *InboundConfig) bool {
	if ib == nil || ib.Protocol != "socks" || len(ib.Settings) == 0 {
		return false
	}
	var settings struct {
		Auth string `json:"auth"`
	}
	if err := json.Unmarshal(ib.Settings, &settings); err != nil {
		return false
	}
	return settings.Auth == "password"
}

func inboundHasReverseClient(ib *InboundConfig) bool {
	if ib == nil {
		return false
	}
	var settings struct {
		Clients []struct {
			Reverse json.RawMessage `json:"reverse"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(ib.Settings, &settings); err != nil {
		return false
	}
	for _, c := range settings.Clients {
		if len(c.Reverse) == 0 {
			continue
		}
		var tag any
		if err := json.Unmarshal(c.Reverse, &tag); err != nil || tag == nil {
			continue
		}
		return true
	}
	return false
}

// diffOutbounds fills diff with outbound removals/additions keyed by tag.
// The first outbound is xray's default handler and the API can only append,
// so any change to its identity or content forces a restart. Reordering of
// the remaining outbounds is ignored — routing addresses them by tag.
func diffOutbounds(oldCfg, newCfg *Config, diff *HotDiff) bool {
	oldOut, ok := parseOutbounds(oldCfg.OutboundConfigs)
	if !ok {
		return false
	}
	newOut, ok := parseOutbounds(newCfg.OutboundConfigs)
	if !ok {
		return false
	}

	if (len(oldOut) == 0) != (len(newOut) == 0) {
		return false
	}
	if len(oldOut) > 0 {
		if oldOut[0].tag != newOut[0].tag || !oldOut[0].equal(newOut[0]) {
			return false
		}
	}

	oldByTag := make(map[string]outboundEntry, len(oldOut))
	for _, e := range oldOut {
		oldByTag[e.tag] = e
	}
	newByTag := make(map[string]outboundEntry, len(newOut))
	for _, e := range newOut {
		newByTag[e.tag] = e
	}

	for _, oldE := range oldOut {
		newE, exists := newByTag[oldE.tag]
		if exists && oldE.equal(newE) {
			continue
		}
		// A kernel WireGuard handler must not be replaced or removed through the
		// API: the core can allocate a device before registering it, or leak it.
		if oldE.wireGuardMode.requiresCold() || (exists && newE.wireGuardMode.requiresCold()) {
			logger.Debug("hot diff: kernel WireGuard outbound [", oldE.tag, "] forces a restart")
			return false
		}
		diff.RemovedOutboundTags = append(diff.RemovedOutboundTags, oldE.tag)
		if exists {
			diff.AddedOutbounds = append(diff.AddedOutbounds, newE.raw)
		}
	}
	for _, newE := range newOut {
		if _, exists := oldByTag[newE.tag]; !exists {
			if newE.wireGuardMode.requiresCold() {
				logger.Debug("hot diff: kernel WireGuard outbound [", newE.tag, "] forces a restart")
				return false
			}
			diff.AddedOutbounds = append(diff.AddedOutbounds, newE.raw)
		}
	}
	return true
}

// diffRouting decides whether the routing change is limited to rules and
// balancers — the only parts RoutingService.AddRule can replace at runtime.
// domainStrategy/domainMatcher and any other key in the section are fixed at
// process start.
func diffRouting(oldCfg, newCfg *Config, diff *HotDiff) bool {
	if bytes.Equal(oldCfg.RouterConfig, newCfg.RouterConfig) {
		return true
	}
	// No routing section at start likely means no router feature (and no
	// RoutingService) in the running instance — only a restart can add it.
	if len(oldCfg.RouterConfig) == 0 || len(newCfg.RouterConfig) == 0 {
		return false
	}
	oldRest, ok := routingWithoutReloadable(oldCfg.RouterConfig)
	if !ok {
		return false
	}
	newRest, ok := routingWithoutReloadable(newCfg.RouterConfig)
	if !ok {
		return false
	}
	if !bytes.Equal(oldRest, newRest) {
		return false
	}
	diff.RoutingConfig = newCfg.RouterConfig
	return true
}

// routingWithoutReloadable returns the routing section normalized with the
// runtime-reloadable keys removed, for comparing the restart-only remainder.
func routingWithoutReloadable(raw []byte) ([]byte, bool) {
	parsed := map[string]any{}
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&parsed); err != nil {
			return nil, false
		}
	}
	delete(parsed, "rules")
	delete(parsed, "balancers")
	out, err := json.Marshal(parsed)
	if err != nil {
		return nil, false
	}
	return out, true
}

// inboundEqualNormalized compares two inbounds ignoring JSON formatting in
// their raw sections, so a reformatted template does not read as a changed
// inbound.
func inboundEqualNormalized(a, b *InboundConfig) bool {
	return a.Port == b.Port &&
		a.Protocol == b.Protocol &&
		a.Tag == b.Tag &&
		rawEqualNormalized(a.Listen, b.Listen) &&
		rawEqualNormalized(a.Settings, b.Settings) &&
		rawEqualNormalized(a.StreamSettings, b.StreamSettings) &&
		rawEqualNormalized(a.Sniffing, b.Sniffing)
}

// rawEqualNormalized reports whether two raw JSON values are semantically
// equal: whitespace, object key order and an explicit `null` versus an
// absent section are all ignored. UI editors rebuild objects on save (new
// key order) and emit `null` for switched-off sections — none of that is a
// reason to restart the core. Number precision is preserved via json.Number,
// so genuinely different values never compare equal. Unparsable values only
// compare equal byte-for-byte.
func rawEqualNormalized(a, b json_util.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	na, ok := canonicalJSON(a)
	if !ok {
		return false
	}
	nb, ok := canonicalJSON(b)
	if !ok {
		return false
	}
	return bytes.Equal(na, nb)
}

type vlessLiveClientKey struct {
	id          string
	flow        string
	reverseJSON string
	level       int64
	seed        [4]uint32
	hasSeed     bool
}

// xrayEffectiveInboundEqual reports whether two inbound configs are equivalent to
// Xray-core, ignoring panel-only client/stream metadata and client slice order for VLESS.
func xrayEffectiveInboundEqual(a, b *InboundConfig) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Port != b.Port || a.Protocol != b.Protocol || a.Tag != b.Tag {
		return false
	}
	if !rawEqualNormalized(a.Listen, b.Listen) || !rawEqualNormalized(a.Sniffing, b.Sniffing) {
		return false
	}
	if !strings.EqualFold(a.Protocol, "vless") {
		return inboundEqualNormalized(a, b)
	}
	if !rawEqualNormalized(stripPanelStreamMetadata(a.StreamSettings), stripPanelStreamMetadata(b.StreamSettings)) {
		return false
	}
	aRest, aClients, aOK := canonicalVLESSSettingsForLiveMatch(a.Settings)
	if !aOK || bytes.Equal(a.Settings, b.Settings) {
		return aOK
	}
	bRest, bClients, bOK := canonicalVLESSSettingsForLiveMatch(b.Settings)
	if !bOK || !bytes.Equal(aRest, bRest) || len(aClients) != len(bClients) {
		return false
	}
	for email, aKey := range aClients {
		if bKey, ok := bClients[email]; !ok || aKey != bKey {
			return false
		}
	}
	return true
}

func stripPanelStreamMetadata(raw json_util.RawMessage) json_util.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var stream map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&stream) != nil || stream == nil {
		return raw
	}
	if tlsSettings, ok := stream["tlsSettings"].(map[string]any); ok {
		delete(tlsSettings, "settings")
	}
	if realitySettings, ok := stream["realitySettings"].(map[string]any); ok {
		delete(realitySettings, "settings")
	}
	delete(stream, "externalProxy")
	out, err := json.Marshal(stream)
	if err != nil {
		return raw
	}
	return out
}

func canonicalVLESSSettingsForLiveMatch(raw json_util.RawMessage) ([]byte, map[string]vlessLiveClientKey, bool) {
	if len(raw) == 0 {
		return nil, nil, false
	}
	members, ok := decodeJSONObject(raw)
	if !ok {
		return nil, nil, false
	}
	var (
		rawClients json.RawMessage
		hasClients bool
		hasFlow    bool
		rootFlow   string
	)
	restMap := make(map[string]any, len(members))
	for _, m := range members {
		if strings.EqualFold(m.key, "users") {
			return nil, nil, false
		}
		if strings.EqualFold(m.key, "clients") {
			if hasClients || m.key != "clients" {
				return nil, nil, false
			}
			rawClients = m.val
			hasClients = true
			continue
		}
		if strings.EqualFold(m.key, "flow") {
			if hasFlow || m.key != "flow" {
				return nil, nil, false
			}
			trimmed := bytes.TrimSpace(m.val)
			if !bytes.Equal(trimmed, []byte("null")) {
				if json.Unmarshal(trimmed, &rootFlow) != nil {
					return nil, nil, false
				}
			}
			hasFlow = true
		}
		var decoded any
		dec := json.NewDecoder(bytes.NewReader(m.val))
		dec.UseNumber()
		if dec.Decode(&decoded) != nil {
			return nil, nil, false
		}
		if _, dup := restMap[m.key]; dup {
			return nil, nil, false
		}
		restMap[m.key] = decoded
	}
	if !hasClients || bytes.Equal(bytes.TrimSpace(rawClients), []byte("null")) {
		return nil, nil, false
	}
	var rawClientItems []json.RawMessage
	if json.Unmarshal(rawClients, &rawClientItems) != nil {
		return nil, nil, false
	}
	var inboundSeed []uint32
	if mayContainTestseedKey(raw) {
		inboundSeed = vlessSettingsTestseed(raw)
	}
	delete(restMap, "encryption")
	rest, err := json.Marshal(restMap)
	if err != nil {
		return nil, nil, false
	}
	clients := make(map[string]vlessLiveClientKey, len(rawClientItems))
	for _, rawClient := range rawClientItems {
		email, key, ok := parseCanonicalVLESSLiveClient(rawClient, rootFlow, inboundSeed)
		if !ok {
			return nil, nil, false
		}
		if _, dup := clients[email]; dup {
			return nil, nil, false
		}
		clients[email] = key
	}
	return rest, clients, true
}

func parseCanonicalVLESSLiveClient(raw []byte, rootFlow string, inboundSeed []uint32) (string, vlessLiveClientKey, bool) {
	members, ok := decodeJSONObject(raw)
	if !ok {
		return "", vlessLiveClientKey{}, false
	}
	var (
		email, id, flow string
		level           int64
		reverseRaw      json.RawMessage
		seedRaw         any
		seen            uint8
	)
	const (
		seenEmail uint8 = 1 << iota
		seenID
		seenFlow
		seenLevel
		seenReverse
		seenTestseed
	)
	for _, m := range members {
		switch {
		case strings.EqualFold(m.key, "email"):
			if m.key != "email" || seen&seenEmail != 0 || json.Unmarshal(m.val, &email) != nil {
				return "", vlessLiveClientKey{}, false
			}
			seen |= seenEmail
		case strings.EqualFold(m.key, "id"):
			if m.key != "id" || seen&seenID != 0 || json.Unmarshal(m.val, &id) != nil {
				return "", vlessLiveClientKey{}, false
			}
			seen |= seenID
		case strings.EqualFold(m.key, "flow"):
			if m.key != "flow" || seen&seenFlow != 0 || json.Unmarshal(m.val, &flow) != nil {
				return "", vlessLiveClientKey{}, false
			}
			seen |= seenFlow
		case strings.EqualFold(m.key, "level"):
			if m.key != "level" || seen&seenLevel != 0 || json.Unmarshal(m.val, &level) != nil {
				return "", vlessLiveClientKey{}, false
			}
			seen |= seenLevel
		case strings.EqualFold(m.key, "reverse"):
			if m.key != "reverse" || seen&seenReverse != 0 {
				return "", vlessLiveClientKey{}, false
			}
			reverseRaw = m.val
			seen |= seenReverse
		case strings.EqualFold(m.key, "testseed"):
			if m.key != "testseed" || seen&seenTestseed != 0 || json.Unmarshal(m.val, &seedRaw) != nil {
				return "", vlessLiveClientKey{}, false
			}
			seen |= seenTestseed
		}
	}
	if email == "" {
		return "", vlessLiveClientKey{}, false
	}
	effFlow := flow
	if effFlow == "" {
		effFlow = rootFlow
	}
	key := vlessLiveClientKey{id: id, flow: effFlow, level: level}
	if len(reverseRaw) > 0 && !bytes.Equal(bytes.TrimSpace(reverseRaw), []byte("null")) {
		if normRev, ok := canonicalJSON(json_util.RawMessage(reverseRaw)); ok {
			key.reverseJSON = string(normRev)
		} else {
			key.reverseJSON = string(reverseRaw)
		}
	}
	seed := parseVLESSTestseed(seedRaw)
	if len(seed) < 4 && len(inboundSeed) >= 4 {
		seed = inboundSeed
	}
	if len(seed) >= 4 {
		key.seed = [4]uint32{seed[0], seed[1], seed[2], seed[3]}
		key.hasSeed = true
	}
	return email, key, true
}

// canonicalJSON renders a JSON value in canonical form: sorted object keys,
// no insignificant whitespace, exact number digits (json.Number). Empty
// input and JSON null both canonicalize to nil.
func canonicalJSON(raw json_util.RawMessage) ([]byte, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if value == nil {
		return nil, true
	}
	out, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	return out, true
}

// inboundsByTag indexes inbounds by tag; ok is false when a tag is empty or
// duplicated, since such handlers can't be addressed through the API.
func inboundsByTag(inbounds []InboundConfig) (map[string]*InboundConfig, bool) {
	byTag := make(map[string]*InboundConfig, len(inbounds))
	for i := range inbounds {
		tag := inbounds[i].Tag
		if tag == "" {
			return nil, false
		}
		if _, dup := byTag[tag]; dup {
			return nil, false
		}
		byTag[tag] = &inbounds[i]
	}
	return byTag, true
}

type outboundEntry struct {
	tag           string
	raw           []byte // original JSON, used for AddOutbound
	norm          []byte // canonical JSON, used for change detection
	wireGuardMode wireGuardTunMode
}

func (e outboundEntry) equal(other outboundEntry) bool {
	// Canonical JSON loses the order of case aliases that can change the decoded mode.
	return e.wireGuardMode == other.wireGuardMode && bytes.Equal(e.norm, other.norm)
}

// parseOutbounds splits the outbounds array into per-entry raw/normalized
// JSON. ok is false when the array is unparsable or an entry has an empty or
// duplicate tag — those can't be addressed through the API.
func parseOutbounds(raw json_util.RawMessage) ([]outboundEntry, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, false
	}
	entries := make([]outboundEntry, 0, len(elems))
	seen := make(map[string]struct{}, len(elems))
	for _, elem := range elems {
		var meta outboundJSON
		if err := json.Unmarshal(elem, &meta); err != nil {
			return nil, false
		}
		if meta.Tag == "" {
			return nil, false
		}
		if _, dup := seen[meta.Tag]; dup {
			return nil, false
		}
		seen[meta.Tag] = struct{}{}
		norm, ok := canonicalJSON(json_util.RawMessage(elem))
		if !ok {
			return nil, false
		}
		entries = append(entries, outboundEntry{tag: meta.Tag, raw: elem, norm: norm, wireGuardMode: meta.wireGuardMode()})
	}
	return entries, true
}

// apiTagFromConfig extracts api.tag from the api section, defaulting to "api".
func apiTagFromConfig(api json_util.RawMessage) string {
	var parsed struct {
		Tag string `json:"tag"`
	}
	if len(api) > 0 && json.Unmarshal(api, &parsed) == nil && parsed.Tag != "" {
		return parsed.Tag
	}
	return "api"
}

// InboundTestseed returns the settings.testseed of a VLESS inbound, or nil when
// the inbound is not VLESS or has no valid testseed.
func InboundTestseed(protocol, settings string) []uint32 {
	if !strings.EqualFold(protocol, "vless") || !mayContainTestseedKey([]byte(settings)) {
		return nil
	}
	return vlessSettingsTestseed([]byte(settings))
}

// WithTestseed gives a VLESS user without its own testseed the inbound one, as
// Xray-core's config loader does on a restart. The input map is not changed.
func WithTestseed(user map[string]any, testseed []uint32) map[string]any {
	return userWithInboundDefaults(user, "", testseed)
}

// WithInboundTestseed is WithTestseed for callers that hold only the settings;
// the settings are not read when the user has an unambiguous valid testseed.
func WithInboundTestseed(protocol, settings string, user map[string]any) map[string]any {
	if !strings.EqualFold(protocol, "vless") {
		return user
	}
	if len(parseVLESSTestseed(lookupVLESSTestseedValue(user))) >= 4 {
		return user
	}
	return WithTestseed(user, InboundTestseed(protocol, settings))
}
