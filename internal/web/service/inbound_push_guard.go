package service

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// jsonLeaf is one scalar of a JSON document with the folded key path leading to it.
// Repeated keys each yield a leaf: xray-core binds keys case-folded, and the last wins.
type jsonLeaf struct {
	path  []string
	value string
}

func (l jsonLeaf) endsWith(suffix ...string) bool {
	return len(l.path) >= len(suffix) && slices.Equal(l.path[len(l.path)-len(suffix):], suffix)
}

// foldKey spells a key the way the core's JSON reader matches it, which takes "\u017f" for an "s" too.
func foldKey(key string) string {
	return strings.ToLower(strings.ToUpper(key))
}

// jsonLeaves walks raw token by token, so no repeated key hides behind another.
func jsonLeaves(raw string) []jsonLeaf {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var leaves []jsonLeaf
	var walk func(path []string) bool
	walk = func(path []string) bool {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch tok {
		case json.Delim('{'):
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return false
				}
				name, _ := key.(string)
				if !walk(append(slices.Clone(path), foldKey(name))) {
					return false
				}
			}
			_, err = dec.Token()
			return err == nil
		case json.Delim('['):
			for dec.More() {
				if !walk(append(slices.Clone(path), "[]")) {
					return false
				}
			}
			_, err = dec.Token()
			return err == nil
		}
		leaves = append(leaves, jsonLeaf{path: path, value: fmt.Sprint(tok)})
		return true
	}
	walk(nil)
	return leaves
}

// isEnvRef matches what xray-core expands from the panel's environment: a whole value, or
// one entry of a comma list such as a port list.
func isEnvRef(value string) bool {
	for part := range strings.SplitSeq(value, ",") {
		if strings.HasPrefix(strings.TrimSpace(part), "env:") {
			return true
		}
	}
	return false
}

// validateInboundEnvRefs refuses "env:NAME" anywhere the core would expand it: the panel's
// environment (database DSN, token key) must not reach a config or a load error quoting it.
func validateInboundEnvRefs(inbound *model.Inbound) error {
	found := isEnvRef(inbound.Listen)
	for _, raw := range []string{inbound.Settings, inbound.StreamSettings, inbound.Sniffing} {
		for _, leaf := range jsonLeaves(raw) {
			found = found || isEnvRef(leaf.value)
		}
	}
	if found {
		return common.NewError(`an inbound must not refer to environment variables ("env:")`)
	}
	return nil
}

const fallbackReach = "fallback dest"

// pushReach is one field of a pushed inbound that names a resource on this host.
type pushReach struct {
	field, value string
}

// validatePushedInbound refuses, on a master's push, the fields that reach this host's own
// files, sockets and services; a value the stored row already carries was set here and stays.
func validatePushedInbound(tx *gorm.DB, inbound, stored *model.Inbound) error {
	if (stored == nil || stored.Protocol != inbound.Protocol) && !nodeEligibleProtocols[inbound.Protocol] {
		return wirecodec.WithInboundConfigRejection(common.NewErrorf("%s inbounds cannot be pushed to a node", inbound.Protocol), wirecodec.InboundCapabilityUnsupported)
	}
	return validateHostReaches(tx, inbound, stored)
}

// validateHostReaches is validatePushedInbound for any protocol: what a panel was handed by another one.
func validateHostReaches(tx *gorm.DB, inbound, stored *model.Inbound) error {
	reaches, err := hostReaches(tx, inbound)
	if err != nil {
		return err
	}
	var allowed []pushReach
	if stored != nil {
		if allowed, err = hostReaches(tx, stored); err != nil {
			return err
		}
	}
	// A master leaves out the rules it is told of, and sends the rest.
	var fallbacks []string
	for _, r := range reaches {
		switch {
		case slices.Contains(allowed, r):
		case r.field == fallbackReach:
			fallbacks = append(fallbacks, r.value)
		default:
			return wirecodec.WithInboundConfigRejection(common.NewErrorf("a pushed inbound may not set %s to %q on this node", r.field, r.value), wirecodec.InboundValidationFailed)
		}
	}
	if len(fallbacks) > 0 {
		return fmt.Errorf("a pushed inbound may not set %s to %q on this node: %w", fallbackReach, fallbacks, wirecodec.RefusedFallbacks(fallbacks))
	}
	return nil
}

func hostReaches(tx *gorm.DB, inbound *model.Inbound) ([]pushReach, error) {
	neighbors := sync.OnceValues(func() ([]xrayExpectedListener, error) { return neighborListeners(tx, inbound) })
	var reaches []pushReach
	add := func(field string, leaf jsonLeaf) {
		reaches = append(reaches, pushReach{field: field, value: leaf.value})
	}
	streamLeaves := jsonLeaves(inbound.StreamSettings)
	// A whole object is one reach: a push keeping the type but moving the url or folder
	// is a different reach than the one this node stores.
	object := func(field string, container ...string) {
		var parts []string
		for _, l := range streamLeaves {
			if i := slices.Index(l.path, container[len(container)-1]); i >= len(container)-1 && slices.Equal(l.path[i+1-len(container):i+1], container) {
				parts = append(parts, strings.Join(l.path[i+1:], ".")+"="+l.value)
			}
		}
		slices.Sort(parts)
		reaches = append(reaches, pushReach{field: field, value: strings.Join(parts, ";")})
	}
	for _, leaf := range streamLeaves {
		lower := strings.ToLower(strings.TrimSpace(leaf.value))
		switch {
		case leaf.endsWith("hysteriasettings", "masquerade", "type") && (lower == "file" || lower == "proxy"):
			object("hysteria masquerade", "hysteriasettings", "masquerade")
		case leaf.endsWith("masterkeylog") && lower != "" && lower != "none":
			add("masterKeyLog", leaf)
		case leaf.endsWith("xdrivesettings", "service") && (lower == "local" || lower == "template" || lower == "s3"):
			object("xdrive service", "xdrivesettings")
		case leaf.endsWith("echconfiglist") && strings.Contains(lower, "://"):
			add("echConfigList", leaf)
		case slices.Contains(leaf.path, "finalmask") && leaf.endsWith("type") && lower == "realm":
			add("finalmask", leaf)
		case leaf.endsWith("realitysettings", "target") || leaf.endsWith("realitysettings", "dest"):
			if !isPublicRelayTarget(leaf.value) {
				add("REALITY target", leaf)
			}
		}
	}
	for _, leaf := range jsonLeaves(inbound.Settings) {
		switch {
		case leaf.endsWith("fallbacks", "[]", "dest"):
			if isPublicRelayTarget(leaf.value) {
				continue
			}
			served, err := neighbors()
			if err != nil {
				return nil, err
			}
			if !slices.ContainsFunc(served, func(l xrayExpectedListener) bool { return l.reachedAt(leaf.value) }) {
				add(fallbackReach, leaf)
			}
		case leaf.endsWith("domainfronting", "ip"):
			if ip, err := netip.ParseAddr(strings.TrimSpace(leaf.value)); err == nil && isBlockedIP(net.IP(ip.AsSlice())) {
				add("domainFronting ip", leaf)
			}
		}
	}
	return reaches, nil
}

// isPublicRelayTarget reports whether a relay target dials a public host, not this one: a
// bare port, a unix socket and a loopback or private host all stay on the machine.
func isPublicRelayTarget(target string) bool {
	target = strings.TrimSpace(target)
	if strings.HasPrefix(target, "/") || strings.HasPrefix(target, "@") {
		return false
	}
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	return !namesInternalHost(host)
}

// reachedAt reports whether the core dials l for a fallback dest. It dials a path as it is written, which may lead
// elsewhere than its cleaned form, and a bare port at localhost.
func (l xrayExpectedListener) reachedAt(dest string) bool {
	if path, padded, isSocket := normalizeExpectedUnixListen(dest); isSocket || l.unixPath != "" {
		return isSocket && (padded || path == dest) && path == l.unixPath && padded == l.unixPadded
	}
	host, port, err := net.SplitHostPort(dest)
	if err != nil {
		host, port = "", dest
	}
	if port != strconv.Itoa(int(l.port)) {
		return false
	}
	at, err := netip.ParseAddr(l.listen)
	if err != nil {
		return false
	}
	if host == "" || strings.EqualFold(host, "localhost") {
		return at.IsUnspecified() || at == netip.AddrFrom4([4]byte{127, 0, 0, 1}) || at == netip.IPv6Loopback()
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && (ip.Unmap() == at || at.IsUnspecified() && ip.Unmap().IsLoopback())
}

// bindsSocket reports whether the core, which binds a path as it is written and splits off one file mode, is at
// l's socket with listen.
func (l xrayExpectedListener) bindsSocket(listen string) bool {
	name, mode, _ := strings.Cut(listen, ",")
	return l.unixPath != "" && (l.unixPadded || name == l.unixPath && !strings.Contains(mode, ","))
}

// neighborListeners lists where the other inbounds on the server of inbound take connections, the only local
// fallback dests a master generates. What only a row claims may belong to another program of this host.
func neighborListeners(db *gorm.DB, inbound *model.Inbound) ([]xrayExpectedListener, error) {
	there, err := inboundsOnServer(db, inbound.NodeID, inbound.Id)
	if err != nil {
		return nil, err
	}
	columns := []string{"id", "tag", "listen", "port", "protocol", "node_id", "origin_node_guid"}
	query := db.Where("id <> ? AND enable = ?", inbound.Id, true)
	running := map[string]*xray.InboundConfig{}
	// A server below knows its own reserved ports and what its core serves, and checks what it is pushed itself.
	reserved := map[string]bool{}
	if inbound.NodeID != nil {
		query = query.Where("node_id = ?", *inbound.NodeID)
		columns = append(columns, "settings", "stream_settings")
	} else {
		query = query.Where("node_id IS NULL")
		reserved[strconv.Itoa(reservedAPIPort())] = true
		for _, port := range xrayOwnPorts() {
			reserved[port] = true
		}
		running = runningInbounds()
	}
	var rows []model.Inbound
	if err := query.Select(columns).Find(&rows).Error; err != nil {
		return nil, err
	}
	var listeners []xrayExpectedListener
	for i := range rows {
		ib := &rows[i]
		if !there(ib) || servedOutsideXray(ib.Protocol) {
			continue
		}
		config := running[ib.Tag]
		if inbound.NodeID != nil {
			config = ib.GenXrayInboundConfig()
		}
		if config == nil {
			continue
		}
		for _, l := range expectedXrayListeners(&xray.Config{InboundConfigs: []xray.InboundConfig{*config}}) {
			if l.bindsSocket(configListen(config.Listen)) || l.tcp && !reserved[strconv.Itoa(int(l.port))] {
				listeners = append(listeners, l)
			}
		}
	}
	return listeners, nil
}

// runningInbounds are the inbounds the running core serves, by tag. It drops one whose address it cannot take.
func runningInbounds() map[string]*xray.InboundConfig {
	process := currentXrayProcess()
	if process == nil || !process.IsRunning() {
		return nil
	}
	config := process.GetConfig()
	if config == nil {
		return nil
	}
	running := make(map[string]*xray.InboundConfig, len(config.InboundConfigs))
	for i := range config.InboundConfigs {
		running[config.InboundConfigs[i].Tag] = &config.InboundConfigs[i]
	}
	return running
}
