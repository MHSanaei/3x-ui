package runtime

import (
	"errors"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// NodeEgressResolver finds the proxy a pinned node is reached through. An empty URL means a direct
// connection; an error means the node must not be contacted at all.
type NodeEgressResolver interface {
	NodeEgressProxyURL(nodeID int, outboundTag string) (string, error)
}

type Manager struct {
	local Runtime

	mu                  sync.RWMutex
	remotes             map[int]*Remote
	overrides           map[int]Runtime // test-only: forces RuntimeFor to return a stub
	localOverride       Runtime         // test-only: forces RuntimeFor(nil) to return a stub
	egressResolver      NodeEgressResolver
	stagedConfigEnabled func() bool
}

func NewManager(localDeps LocalDeps, stageEnabled ...func() bool) *Manager {
	m := &Manager{
		local:   NewLocal(localDeps),
		remotes: make(map[int]*Remote),
	}
	if len(stageEnabled) > 0 {
		m.stagedConfigEnabled = stageEnabled[0]
	}
	return m
}

// SetRuntimeOverride makes RuntimeFor(nodeID) return rt instead of building a
// real Remote. Test seam for exercising node-dispatch paths without a network
// node; pass nil rt to clear.
func (m *Manager) SetRuntimeOverride(nodeID int, rt Runtime) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rt == nil {
		delete(m.overrides, nodeID)
		return
	}
	if m.overrides == nil {
		m.overrides = make(map[int]Runtime)
	}
	m.overrides[nodeID] = rt
}

// SetLocalRuntimeOverride makes RuntimeFor(nil) return rt instead of the real
// local runtime. Test seam for exercising the local dispatch path (MTProto
// sidecar, local Xray) without a running child process; pass nil rt to clear.
func (m *Manager) SetLocalRuntimeOverride(rt Runtime) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.localOverride = rt
}

func (m *Manager) SetNodeEgressResolver(r NodeEgressResolver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.egressResolver = r
}

func (m *Manager) NodeEgressProxyURL(nodeID int, outboundTag string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.egressResolver == nil {
		return "", nil
	}
	return m.egressResolver.NodeEgressProxyURL(nodeID, outboundTag)
}

func (m *Manager) RuntimeFor(nodeID *int) (Runtime, error) {
	if nodeID == nil {
		m.mu.RLock()
		if m.localOverride != nil {
			rt := m.localOverride
			m.mu.RUnlock()
			return rt, nil
		}
		m.mu.RUnlock()
		return m.local, nil
	}
	m.mu.RLock()
	if rt, ok := m.overrides[*nodeID]; ok {
		m.mu.RUnlock()
		return rt, nil
	}
	if rt, ok := m.remotes[*nodeID]; ok && rt.dbGeneration == database.ConnectionGeneration() {
		m.mu.RUnlock()
		return rt, nil
	}
	m.mu.RUnlock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if rt, ok := m.remotes[*nodeID]; ok && rt.dbGeneration == database.ConnectionGeneration() {
		return rt, nil
	}
	n, err := loadNode(*nodeID)
	if err != nil {
		return nil, err
	}
	if !n.Enable {
		return nil, errors.New("node " + n.Name + " is disabled")
	}
	rt := NewRemote(n, m.egressResolver, m.stagedConfigEnabled)
	m.remotes[*nodeID] = rt
	return rt, nil
}

func (m *Manager) Local() Runtime { return m.local }

func (m *Manager) RemoteFor(node *model.Node) (*Remote, error) {
	return m.remoteFor(node, nil)
}

// RemoteForVerified checks local binding state before installing a remote.
// The verifier must not call Manager.
func (m *Manager) RemoteForVerified(node *model.Node, verify func() error) (*Remote, error) {
	return m.remoteFor(node, verify)
}

func (m *Manager) remoteFor(node *model.Node, verify func() error) (*Remote, error) {
	if node == nil {
		return nil, errors.New("node is nil")
	}
	node = withOpenToken(node)
	matches := func(rt *Remote) bool {
		return rt.dbGeneration == database.ConnectionGeneration() &&
			sameRemoteIdentity(rt.node, node) && (verify == nil || rt.node.CreatedAt == node.CreatedAt)
	}
	m.mu.RLock()
	if rt, ok := m.remotes[node.Id]; ok {
		if matches(rt) {
			m.mu.RUnlock()
			return rt, nil
		}
		m.mu.RUnlock()
	} else {
		m.mu.RUnlock()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if rt, ok := m.remotes[node.Id]; ok {
		if matches(rt) {
			return rt, nil
		}
	}
	if verify != nil {
		if err := verify(); err != nil {
			return nil, err
		}
	}
	if previous := m.remotes[node.Id]; previous != nil {
		previous.invalidateSnapshotIdentity()
	}
	rt := NewRemote(node, m.egressResolver, m.stagedConfigEnabled)
	m.remotes[node.Id] = rt
	return rt, nil
}

func cloneRemoteNode(n *model.Node) *model.Node {
	if n == nil {
		return nil
	}
	clone := *n
	if n.InboundTags != nil {
		clone.InboundTags = append([]string(nil), n.InboundTags...)
	}
	return &clone
}

// withOpenToken gives the stored and the decrypted row of one node the same identity.
// A token that cannot be opened stays as it is, for the request to report.
func withOpenToken(n *model.Node) *model.Node {
	if n == nil {
		return nil
	}
	token, err := nodetoken.Decrypt(n.Id, n.ApiToken)
	if err != nil || token == n.ApiToken {
		return n
	}
	opened := cloneRemoteNode(n)
	opened.ApiToken = token
	return opened
}

func sameRemoteIdentity(a, b *model.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Id == b.Id &&
		a.Guid == b.Guid &&
		a.Scheme == b.Scheme &&
		a.Address == b.Address &&
		a.Port == b.Port &&
		a.BasePath == b.BasePath &&
		a.ApiToken == b.ApiToken &&
		a.AllowPrivateAddress == b.AllowPrivateAddress &&
		a.TlsVerifyMode == b.TlsVerifyMode &&
		a.PinnedCertSha256 == b.PinnedCertSha256 &&
		a.OutboundTag == b.OutboundTag
}

// SameNodeEnrollment compares the configured peer binding across heartbeat observations.
// SameNodeBinding reports whether b still represents the same node row and remote target.
func SameNodeBinding(a, b *model.Node) bool {
	if a == nil || b == nil || a.Enable != b.Enable || a.CreatedAt != b.CreatedAt {
		return false
	}
	sampled := *a
	sampled.Guid = b.Guid // A heartbeat can learn the GUID without changing the binding.
	return sameRemoteIdentity(&sampled, b)
}

// SameNodeEnrollment reports whether b is still the same enabled node enrollment.
func SameNodeEnrollment(a, b *model.Node) bool {
	return b != nil && b.Enable && SameNodeBinding(a, b)
}

// SameNodeSnapshotScope checks the peer identity and inbound selection sampled by a poll.
func SameNodeSnapshotScope(a, b *model.Node) bool {
	return a != nil && b != nil && sameRemoteIdentity(a, b) && a.Guid == b.Guid &&
		(b.UptimeSecs == 0 || b.UptimeSecs >= a.UptimeSecs) &&
		a.InboundSyncMode == b.InboundSyncMode && slices.Equal(a.InboundTags, b.InboundTags)
}

// InvalidateNodeSnapshot fences in-flight snapshots after a detected peer restart or GUID change.
func (m *Manager) InvalidateNodeSnapshot(id int) {
	m.mu.RLock()
	rt := m.remotes[id]
	m.mu.RUnlock()
	if rt != nil {
		rt.invalidateSnapshotIdentity()
	}
}

// InvalidateNode forgets everything cached for a node, its pooled HTTP client too:
// only a later call for that node would prune it, and a deleted node never makes one.
func (m *Manager) InvalidateNode(nodeID int) {
	m.mu.Lock()
	if rt := m.remotes[nodeID]; rt != nil {
		rt.invalidateSnapshotIdentity()
		delete(m.remotes, nodeID)
	}
	m.mu.Unlock()
	nodeClientsMu.Lock()
	dropNodeClients(nodeID, "")
	nodeClientsMu.Unlock()
}

func loadNode(id int) (*model.Node, error) {
	db := database.GetDB()
	n := &model.Node{}
	if err := db.Model(model.Node{}).Where("id = ?", id).First(n).Error; err != nil {
		return nil, err
	}
	return n, nil
}

var (
	managerMu sync.RWMutex
	manager   *Manager
)

func SetManager(m *Manager) {
	managerMu.Lock()
	defer managerMu.Unlock()
	manager = m
}

func GetManager() *Manager {
	managerMu.RLock()
	defer managerMu.RUnlock()
	return manager
}

func (r *Remote) invalidateSnapshotIdentity() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snapshotEpochs.identity++
	r.supportsProtobuf = false
	clear(r.inboundRetries)
	r.nextInboundReconcileID = 0
	r.forgetSnapshotBudget()
}

// NodeSupportsProtobuf reports whether the cached Remote for node has
// negotiated Protobuf support for the current node identity.
func (m *Manager) NodeSupportsProtobuf(node *model.Node) bool {
	if m == nil || node == nil {
		return false
	}
	m.mu.RLock()
	rt := m.remotes[node.Id]
	m.mu.RUnlock()
	if rt == nil || !sameRemoteIdentity(rt.node, node) {
		return false
	}
	return rt.nodeSupportsProtobuf()
}

// RecordNodeCaps updates capability state on an existing matching Remote so
// heartbeats and Remote RPCs share negotiated format without caching drafts.
func (m *Manager) RecordNodeCaps(node *model.Node, h http.Header) {
	if m == nil || node == nil || node.Id <= 0 {
		return
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.remotes[node.Id]
	if rt == nil || rt.node.Guid != node.Guid || !SameNodeEnrollment(node, rt.node) {
		return
	}
	rt.recordCaps(h)
}

// ClearNodeProtobufSupport drops Protobuf preference on an existing matching Remote.
func (m *Manager) ClearNodeProtobufSupport(node *model.Node) {
	if m == nil || node == nil || node.Id <= 0 {
		return
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	rt := m.remotes[node.Id]
	if rt == nil || rt.node.Guid != node.Guid || !SameNodeEnrollment(node, rt.node) {
		return
	}
	rt.clearProtobufSupport()
}

// NodeOnlineTagAliases returns the deployed tag bindings learned for this peer.
func (m *Manager) NodeOnlineTagAliases(node *model.Node) map[string]string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	remote := m.remotes[node.Id]
	if remote == nil {
		return nil
	}
	remote.mu.RLock()
	defer remote.mu.RUnlock()
	if !sameRemoteIdentity(remote.node, node) {
		return nil
	}
	return maps.Clone(remote.adoptedAliases)
}
