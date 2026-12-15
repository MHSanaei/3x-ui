package openvpn

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/hamedsanaei/openvpn-go/client"
	"github.com/xtls/xray-core/proxy/trojan"
)

// Manager owns the loopback listener and one single-use runtime per active tag.
type Manager struct {
	opMu       sync.Mutex
	mu         sync.Mutex
	listener   net.Listener
	certPin    string
	secret     [32]byte
	live       map[string]*managedInstance
	candidates map[*Plan]struct{}
	done       chan struct{}
}

type managedSpec struct {
	config   client.Config
	password string
}

// Plan is in-memory metadata paired with a single effective Xray config.
type Plan struct {
	specs map[string]managedSpec
	tags  []string
}

// Redact keeps the same tags and ordering while removing bridge credentials.
func (p *Plan) Redact(raw []byte) json.RawMessage {
	if p == nil {
		return raw
	}
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	for i, item := range entries {
		var entry struct{ Tag string }
		if json.Unmarshal(item, &entry) == nil && slices.Contains(p.tags, entry.Tag) {
			entries[i] = blocked(entry.Tag)
		}
	}
	result, _ := json.Marshal(entries)
	return result
}

// SanitizeOutput removes process-local bridge credentials from diagnostics.
func (p *Plan) SanitizeOutput(out []byte) []byte {
	if p == nil || len(out) == 0 {
		return out
	}
	redacted := out
	for _, spec := range p.specs {
		if spec.password != "" {
			redacted = bytes.ReplaceAll(redacted, []byte(spec.password), []byte("[redacted]"))
		}
	}
	return redacted
}

func blocked(tag string) json.RawMessage {
	item, _ := json.Marshal(map[string]any{"tag": tag, "protocol": "blackhole", "settings": map[string]any{}})
	return item
}

func generateBridgeCert() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:]), nil
}

func (m *Manager) listenerLocked() (int, string, error) {
	if m.listener == nil {
		cert, pin, err := generateBridgeCert()
		if err != nil {
			return 0, "", errors.New("unable to prepare the OpenVPN loopback certificate")
		}
		raw, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", "127.0.0.1:0")
		if err != nil {
			return 0, "", errors.New("unable to open the OpenVPN loopback listener")
		}
		// Loopback TLS avoids Xray's plaintext trojan uplink counter bypass and pins the bridge.
		l := tls.NewListener(raw, &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
		})
		rand.Read(m.secret[:])
		m.listener, m.certPin, m.done = l, pin, make(chan struct{})
		go m.serve(l, m.done)
	}
	return m.listener.Addr().(*net.TCPAddr).Port, m.certPin, nil
}

func (m *Manager) bridgePassword(tag string, settings Settings) string {
	encoded, _ := json.Marshal(settings)
	h := hmac.New(sha256.New, m.secret[:])
	h.Write([]byte(tag))
	h.Write([]byte{0})
	h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil))
}

func bridgeOutbound(tag string, port int, password, certPin string) json.RawMessage {
	item, _ := json.Marshal(map[string]any{
		"tag": tag, "protocol": "trojan",
		"settings": map[string]any{"address": "127.0.0.1", "port": port, "password": password},
		"streamSettings": map[string]any{
			"security": "tls",
			"tlsSettings": map[string]any{
				"serverName":           "127.0.0.1",
				"pinnedPeerCertSha256": certPin,
			},
		},
	})
	return item
}

// Transform prepares the effective outbounds without connecting a VPN peer.
// The caller publishes the returned plan only after it has applied the config.
func (m *Manager) Transform(raw json.RawMessage) (json.RawMessage, *Plan, error) {
	return m.transform(raw, true)
}

// TransformRedacted validates and replaces OpenVPN outbounds without opening a listener.
func (m *Manager) TransformRedacted(raw json.RawMessage) (json.RawMessage, error) {
	result, _, err := m.transform(raw, false)
	return result, err
}

func (m *Manager) transform(raw json.RawMessage, allocateBridge bool) (json.RawMessage, *Plan, error) {
	if len(raw) == 0 {
		return raw, nil, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil, errors.New("Xray outbounds must be an array")
	}
	if !slices.ContainsFunc(entries, IsOutbound) {
		return raw, nil, nil
	}
	p := &Plan{specs: make(map[string]managedSpec)}
	tags := make(map[string]int, len(entries))
	for _, item := range entries {
		var header struct{ Tag string }
		if json.Unmarshal(item, &header) == nil {
			tags[header.Tag]++
		}
	}
	type pendingEntry struct {
		index    int
		outbound configuredOutbound
		config   client.Config
	}
	enabled := allocateBridge && ExperimentalEnabled()
	var pending []pendingEntry
	needsBridge := false
	for i, item := range entries {
		if !IsOutbound(item) {
			continue
		}
		if len(p.tags) >= maxOutbounds {
			return nil, nil, errors.New("too many managed OpenVPN outbounds")
		}
		outbound, config, err := parseOutbound(item)
		if err != nil {
			return nil, nil, fmt.Errorf("OpenVPN outbound %d: %w", i+1, err)
		}
		if tags[outbound.Tag] != 1 {
			return nil, nil, errors.New("managed OpenVPN outbounds require unique tags")
		}
		p.tags = append(p.tags, outbound.Tag)
		if !enabled || outbound.Settings.Disabled {
			entries[i] = blocked(outbound.Tag)
			continue
		}
		needsBridge = true
		pending = append(pending, pendingEntry{index: i, outbound: outbound, config: config})
	}
	if needsBridge {
		m.mu.Lock()
		port, certPin, err := m.listenerLocked()
		if err != nil {
			m.mu.Unlock()
			return nil, nil, err
		}
		for _, entry := range pending {
			tag := entry.outbound.Tag
			password := m.bridgePassword(tag, entry.outbound.Settings)
			p.specs[tag] = managedSpec{config: entry.config, password: password}
			entries[entry.index] = bridgeOutbound(tag, port, password, certPin)
		}
		if m.candidates == nil {
			m.candidates = make(map[*Plan]struct{})
		}
		m.candidates[p] = struct{}{}
		m.mu.Unlock()
	}
	result, err := json.Marshal(entries)
	if err != nil {
		m.Release(p)
		return nil, nil, err
	}
	return result, p, nil
}

// Release drops an abandoned candidate's listener claim without disturbing live runtimes.
func (m *Manager) Release(plan *Plan) {
	if m == nil || plan == nil {
		return
	}
	m.mu.Lock()
	if _, ok := m.candidates[plan]; !ok {
		m.mu.Unlock()
		return
	}
	delete(m.candidates, plan)
	listener, done := m.detachIdleListenerLocked()
	m.mu.Unlock()
	closeListener(listener, done)
}

func (m *Manager) detachIdleListenerLocked() (net.Listener, chan struct{}) {
	if len(m.live) != 0 || len(m.candidates) != 0 || m.listener == nil {
		return nil, nil
	}
	listener, done := m.listener, m.done
	m.listener, m.certPin, m.done = nil, "", nil
	clear(m.secret[:])
	return listener, done
}

func closeListener(listener net.Listener, done chan struct{}) {
	if listener != nil {
		_ = listener.Close()
		<-done
	}
}

// Apply reconciles only after successful Xray application, never in preflight.
func (m *Manager) Apply(plan *Plan) {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	var desired map[string]managedSpec
	if plan != nil {
		desired = plan.specs
	}
	m.mu.Lock()
	var toStop []*managedInstance
	for tag, instance := range m.live {
		if wanted, ok := desired[tag]; ok && wanted.password == instance.spec.password && !instance.shouldRecover() {
			continue
		}
		instance.cancel()
		toStop = append(toStop, instance)
		delete(m.live, tag)
	}
	toStart := make(map[string]managedSpec, len(desired))
	for tag, spec := range desired {
		if m.live[tag] == nil {
			toStart[tag] = spec
		}
	}
	m.mu.Unlock()

	for _, instance := range toStop {
		instance.stop()
	}
	started := make(map[string]*managedInstance, len(toStart))
	for tag, spec := range toStart {
		started[tag] = startInstance(spec)
	}

	m.mu.Lock()
	if m.live == nil && len(started) > 0 {
		m.live = make(map[string]*managedInstance, len(started))
	}
	for tag, instance := range started {
		m.live[tag] = instance
	}
	if plan != nil {
		delete(m.candidates, plan)
	}
	listener, done := m.detachIdleListenerLocked()
	m.mu.Unlock()
	closeListener(listener, done)
}

// Close retires all runtime instances and releases the authenticated listener.
func (m *Manager) Close() {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	toStop := make([]*managedInstance, 0, len(m.live))
	for tag, instance := range m.live {
		instance.cancel()
		toStop = append(toStop, instance)
		delete(m.live, tag)
	}
	clear(m.candidates)
	listener, done := m.listener, m.done
	m.listener, m.certPin, m.done = nil, "", nil
	clear(m.secret[:])
	m.mu.Unlock()

	for _, instance := range toStop {
		instance.stop()
	}
	closeListener(listener, done)
}

// Reconnect replaces the requested single-use runtime without changing Xray.
func (m *Manager) Reconnect(tag string) error {
	m.opMu.Lock()
	defer m.opMu.Unlock()
	m.mu.Lock()
	instance := m.live[tag]
	if instance == nil {
		m.mu.Unlock()
		return errors.New("the OpenVPN outbound is disabled or has not been applied")
	}
	instance.cancel()
	m.mu.Unlock()

	instance.stop()
	replacement := startInstance(instance.spec)
	m.mu.Lock()
	m.live[tag] = replacement
	m.mu.Unlock()
	return nil
}

// TransformProbe uses only previously applied profiles, without dialing new peers.
func (m *Manager) TransformProbe(raw json.RawMessage) (json.RawMessage, *Plan) {
	var entries []json.RawMessage
	if json.Unmarshal(raw, &entries) != nil || !slices.ContainsFunc(entries, IsOutbound) {
		return raw, nil
	}
	plan := &Plan{}
	if m != nil {
		m.mu.Lock()
		defer m.mu.Unlock()
	}
	for index, entry := range entries {
		if !IsOutbound(entry) {
			continue
		}
		var candidate configuredOutbound
		_ = json.Unmarshal(entry, &candidate)
		plan.tags = append(plan.tags, candidate.Tag)
		entries[index] = blocked(candidate.Tag)
		if m == nil || m.listener == nil {
			continue
		}
		if instance := m.live[candidate.Tag]; instance != nil &&
			m.bridgePassword(candidate.Tag, candidate.Settings) == instance.spec.password {
			entries[index] = bridgeOutbound(candidate.Tag, m.listener.Addr().(*net.TCPAddr).Port, instance.spec.password, m.certPin)
		}
	}
	result, _ := json.Marshal(entries)
	return result, plan
}

type Status struct {
	State string `json:"state"`
	Error string `json:"error,omitempty"`
}

func (m *Manager) Statuses() map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make(map[string]Status, len(m.live))
	for tag, instance := range m.live {
		result[tag] = instance.status()
	}
	return result
}

type managedInstance struct {
	spec    managedSpec
	runtime *Runtime
	key     []byte
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	err     error // Published by closing done.
	users   sync.WaitGroup
	slots   chan struct{}
}

func startInstance(spec managedSpec) *managedInstance {
	ctx, cancel := context.WithCancel(context.Background())
	account, _ := (&trojan.Account{Password: spec.password}).AsAccount()
	runtime, err := newManagedRuntime(spec.config)
	i := &managedInstance{
		spec: spec, runtime: runtime, ctx: ctx, cancel: cancel,
		done: make(chan struct{}), key: account.(*trojan.MemoryAccount).Key,
		slots: make(chan struct{}, maxSockets), err: err,
	}
	if err != nil {
		close(i.done)
	} else {
		go func() {
			i.err = runtime.Run(ctx)
			close(i.done)
		}()
	}
	return i
}

func (i *managedInstance) stop() {
	i.cancel()
	<-i.done
	i.users.Wait()
}

func (i *managedInstance) status() Status {
	select {
	case <-i.done:
		return Status{State: "error", Error: failureCode(i.err)}
	default:
	}
	stats := i.runtime.client.Stats()
	i.runtime.adapter.mu.Lock()
	_, err := i.runtime.adapter.packetGeneration()
	i.runtime.adapter.mu.Unlock()
	if err == nil && stats.State == client.StateConnected {
		return Status{State: "connected"}
	}
	state := "connecting"
	if stats.Connections != 0 {
		state = "reconnecting"
	}
	return Status{State: state, Error: string(stats.LastError)}
}

func (i *managedInstance) shouldRecover() bool {
	select {
	case <-i.done:
		return canRecoverFailure(i.err)
	default:
		return false
	}
}

func isRecoverableCode(code client.ErrorCode) bool {
	switch code {
	case client.CodeNetwork, client.CodeTimeout, client.CodePeerRestart, client.CodeCapacity:
		return true
	default:
		return false
	}
}

func canRecoverFailure(err error) bool {
	if err == nil {
		return false
	}
	recoverable, terminal := false, false
	var walk func(error)
	walk = func(e error) {
		if e == nil || terminal {
			return
		}
		if errors.Is(e, errDNSPolicy) || errors.Is(e, client.ErrTunnelCleanup) {
			terminal = true
			return
		}
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				walk(child)
			}
			return
		}
		if inner := errors.Unwrap(e); inner != nil {
			walk(inner)
			return
		}
		var classified *client.Error
		if errors.As(e, &classified) && isRecoverableCode(classified.Code) {
			recoverable = true
			return
		}
		terminal = true
	}
	walk(err)
	return recoverable && !terminal
}

func failureCode(err error) string {
	if errors.Is(err, errDNSPolicy) {
		return "unsupported DNS policy"
	}
	if errors.Is(err, client.ErrTunnelCleanup) {
		return string(client.CodeCleanup)
	}
	var recoverable, terminal client.ErrorCode
	var walk func(error)
	walk = func(e error) {
		if e == nil || terminal != "" {
			return
		}
		if multi, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range multi.Unwrap() {
				walk(child)
			}
			return
		}
		if inner := errors.Unwrap(e); inner != nil {
			walk(inner)
			return
		}
		var classified *client.Error
		if !errors.As(e, &classified) {
			return
		}
		if isRecoverableCode(classified.Code) {
			if recoverable == "" {
				recoverable = classified.Code
			}
			return
		}
		terminal = classified.Code
	}
	walk(err)
	if terminal != "" {
		return string(terminal)
	}
	if recoverable != "" {
		return string(recoverable)
	}
	return "tunnel unavailable"
}

func (m *Manager) admit(key []byte) *managedInstance {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, i := range m.live {
		if subtle.ConstantTimeCompare(key, i.key) != 1 {
			continue
		}
		if i.ctx.Err() != nil {
			return nil
		}
		select {
		case <-i.done:
			return nil
		default:
		}
		select {
		case i.slots <- struct{}{}:
			i.users.Add(1)
			return i
		default:
			return nil
		}
	}
	return nil
}
