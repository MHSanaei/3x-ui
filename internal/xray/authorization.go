package xray

import (
	"crypto/sha256"
	"encoding/json"
	"slices"

	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
)

// A credential is scoped to a handler. Email is the runtime removal selector,
// but is not part of the authentication identity.
type authorizationKey struct {
	protocol, kind string
	digest, peer   [32]byte
}

type authorizationUser struct {
	keys     []authorizationKey
	revision uint64
}

type (
	inboundAuthorization map[string]authorizationUser    // email -> possible grants
	runtimeAuthorization map[string]inboundAuthorization // handler tag -> users
)

func credentialKey(protocol, kind, value string) authorizationKey {
	return authorizationKey{protocol: protocol, kind: kind, digest: sha256.Sum256([]byte(value))}
}

func userAuthorizationKey(protocol string, user map[string]any) (authorizationKey, bool) {
	field := ""
	switch protocol {
	case "vmess", "vless":
		field = "id"
	case "trojan", "shadowsocks":
		field = "password"
	case "hysteria":
		field = "auth"
	case "masque":
		if password, err := masqueUserPassword(user); err == nil && password != "" {
			return credentialKey(protocol, "password", password), true
		}
	case "wireguard":
		public, _ := user["publicKey"].(string)
		if public == "" {
			return authorizationKey{}, false
		}
		psk, _ := user["preSharedKey"].(string)
		key := credentialKey(protocol, "peer", normalizedPeerKey(public)+"\x00"+normalizedPeerKey(psk))
		key.peer = peerSelector(public)
		return key, true
	}
	value, _ := user[field].(string)
	if field == "" || value == "" {
		return authorizationKey{}, false
	}
	return credentialKey(protocol, field, value), true
}

func normalizedPeerKey(value string) string {
	if hex, err := wgutil.KeyToHex(value); err == nil {
		return hex
	}
	return value
}

func peerSelector(public string) [32]byte {
	return sha256.Sum256([]byte(normalizedPeerKey(public)))
}

func handlerAuthorization(inbound *InboundConfig) inboundAuthorization {
	users := make(inboundAuthorization)
	if inbound.Tag == "" {
		return users
	}
	var settings struct {
		Clients  []map[string]any
		Peers    []map[string]any
		Accounts []map[string]any
	}
	if json.Unmarshal(inbound.Settings, &settings) != nil {
		return users
	}
	for _, entries := range [][]map[string]any{settings.Clients, settings.Peers} {
		for _, entry := range entries {
			if key, ok := userAuthorizationKey(inbound.Protocol, entry); ok {
				email, _ := entry["email"].(string)
				users.add(email, key)
			}
		}
	}
	for _, account := range settings.Accounts {
		user, _ := account["user"].(string)
		pass, _ := account["pass"].(string)
		if user != "" || pass != "" {
			email, _ := account["email"].(string)
			users.add(email, credentialKey(inbound.Protocol, "account", user+"\x00"+pass))
		}
	}
	return users
}

func (users inboundAuthorization) add(email string, key authorizationKey) {
	entry := users[email]
	if !slices.Contains(entry.keys, key) {
		entry.keys = append(entry.keys, key)
	}
	users[email] = entry
}

func configAuthorization(config *Config) runtimeAuthorization {
	authorization := make(runtimeAuthorization)
	if config != nil {
		for i := range config.InboundConfigs {
			inbound := &config.InboundConfigs[i]
			authorization[inbound.Tag] = handlerAuthorization(inbound)
		}
	}
	return authorization
}

func grantSet(users inboundAuthorization) map[authorizationKey]struct{} {
	grants := make(map[authorizationKey]struct{}, len(users))
	for _, user := range users {
		for _, key := range user.keys {
			grants[key] = struct{}{}
		}
	}
	return grants
}

// AuthorizationLoss compares possible live grants to the desired handler
// roster. An extra live grant absent from the config snapshot cannot be
// reliably removed by a hot diff computed from that snapshot.
func (p *Process) AuthorizationLoss(desired *Config, configUnchanged bool) (lost, outsideSnapshot bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.config == nil || desired == nil || configUnchanged && p.liveAuthorization == nil {
		return false, false
	}
	live := p.liveAuthorization
	if live == nil {
		live = configAuthorization(p.config)
	}
	next := configAuthorization(desired)
	prior := make(map[string]*InboundConfig, len(p.config.InboundConfigs))
	for i := range p.config.InboundConfigs {
		inbound := &p.config.InboundConfigs[i]
		prior[inbound.Tag] = inbound
	}
	for tag, users := range live {
		inbound := prior[tag]
		wanted, exists := next[tag]
		if !exists && inbound != nil && hasEquivalentHandler(inbound, desired.InboundConfigs) {
			// An equivalent renamed handler grants exactly the old configured
			// roster. Dynamically added credentials still have to match it.
			wanted = handlerAuthorization(inbound)
		}
		desiredKeys := grantSet(wanted)
		var snapshot inboundAuthorization
		for email, user := range users {
			for _, key := range user.keys {
				if _, allowed := desiredKeys[key]; allowed {
					continue
				}
				lost = true
				if p.liveAuthorization == nil {
					return true, false
				}
				if snapshot == nil && inbound != nil {
					snapshot = handlerAuthorization(inbound)
				}
				if !slices.Contains(snapshot[email].keys, key) {
					return true, true
				}
			}
		}
	}
	return lost, false
}

func (p *Process) authorizationLocked() runtimeAuthorization {
	if p.liveAuthorization == nil {
		p.liveAuthorization = configAuthorization(p.config)
	}
	return p.liveAuthorization
}

// RecordServedUser retains successful and possibly applied additions. Only
// confirmed removal can take a grant out of the live inventory.
func (p *Process) RecordServedUser(tag, protocol string, user map[string]any) {
	email, _ := user["email"].(string)
	if p == nil || tag == "" || email == "" {
		return
	}
	key, ok := userAuthorizationKey(protocol, user)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recordServedEmailLocked(email)
	if ok {
		inbounds := p.authorizationLocked()
		if inbounds[tag] == nil {
			inbounds[tag] = make(inboundAuthorization)
		}
		inbounds[tag].add(email, key)
		p.bumpAuthorizationRevision(inbounds[tag], email)
	}
}

func (p *Process) bumpAuthorizationRevision(users inboundAuthorization, email string) {
	entry := users[email]
	p.authorizationRevision++
	entry.revision = p.authorizationRevision
	users[email] = entry
}

// ConfirmUserRemoval returns a completion callback for a successful RPC.
// Keep a grant if an overlapping add produced newer evidence for the email.
func (p *Process) ConfirmUserRemoval(tag, email string) func() {
	if p == nil || tag == "" || email == "" {
		return func() {}
	}
	p.mu.Lock()
	revision := p.authorizationLocked()[tag][email].revision
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		users := p.authorizationLocked()[tag]
		if users[email].revision == revision {
			delete(users, email)
		}
	}
}

// ConfirmPeerRemoval tracks removal by public key, keeping other devices
// under the same email and additions that may have overlapped the removal.
func (p *Process) ConfirmPeerRemoval(tag, public string) func() {
	if p == nil {
		return func() {}
	}
	p.mu.RLock()
	revision := p.authorizationRevision
	p.mu.RUnlock()
	selector := peerSelector(public)
	return func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		users := p.authorizationLocked()[tag]
		for email, user := range users {
			if user.revision > revision {
				continue
			}
			user.keys = slices.DeleteFunc(user.keys, func(key authorizationKey) bool { return key.peer == selector })
			if len(user.keys) == 0 {
				delete(users, email)
			} else {
				users[email] = user
			}
		}
	}
}

func (p *Process) ForgetInboundAuthorization(tag string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.authorizationLocked(), tag)
}
