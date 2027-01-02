package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/crypto/nodetoken"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/json_util"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netproxy"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/version"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec/nodepb"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"

	"google.golang.org/protobuf/proto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type HeartbeatPatch struct {
	Online            *xray.NodeOnlineReport
	OnlineReportBytes int
	SupportsOnline    bool
	Status            string
	// ProbedAt is when the probe began (unix seconds), and orders the results.
	ProbedAt           int64
	LatencyMs          int
	XrayVersion        string
	PanelVersion       string
	Guid               string
	CpuPct             float64
	MemPct             float64
	UptimeSecs         uint64
	UnavailableMetrics []string
	Telemetry          *model.NodeTelemetry
	// NetUp/NetDown are the node's current interface throughput (bytes/sec),
	// summed over non-virtual interfaces, read from its status response.
	NetUp     uint64
	NetDown   uint64
	LastError string
	// XrayState and XrayError come from the remote /panel/api/server/status when the
	// panel API is reachable. They allow distinguishing panel connectivity from
	// Xray core health on the node.
	XrayState string
	XrayError string

	capsHeader        string
	capsObserved      bool
	protoRejected     bool
	configLimitHeader string
	instance          string
	// apart are the enabled nodes with this Guid that are known to be another server, a clone.
	apart []int
}

type NodeService struct{}

// FetchCertFingerprint connects to the node over HTTPS without verifying the
// certificate and returns the leaf certificate's SHA-256 as base64, so the UI
// can offer a "fetch and pin current certificate" action.
func (s *NodeService) FetchCertFingerprint(ctx context.Context, n *model.Node) (string, error) {
	if n.OutboundTag == "" {
		return fetchCertFingerprint(ctx, n, "")
	}
	var fingerprint string
	var err error
	if refused := s.withOutboundBridge(n.Id, n.OutboundTag, func(proxyURL string) {
		fingerprint, err = fetchCertFingerprint(ctx, n, proxyURL)
	}); refused != nil {
		return "", refused
	}
	return fingerprint, err
}

func fetchCertFingerprint(ctx context.Context, n *model.Node, proxyURL string) (string, error) {
	addr, err := netsafe.NormalizeHost(n.Address)
	if err != nil {
		return "", err
	}
	scheme := n.Scheme
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	if scheme != "https" {
		return "", common.NewError("certificate pinning is only available for https nodes")
	}
	if n.Port <= 0 || n.Port > 65535 {
		return "", common.NewError("node port must be 1-65535")
	}
	probeURL := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(addr, strconv.Itoa(n.Port)),
		Path:   normalizeBasePath(n.BasePath) + "panel/api/server/status",
	}
	req, err := http.NewRequestWithContext(
		netsafe.ContextWithAllowPrivate(ctx, n.AllowPrivateAddress),
		http.MethodGet, probeURL.String(), nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Transport: &http.Transport{DialContext: netsafe.SSRFGuardedDialContext}}
	if proxyURL != "" {
		if client, err = netproxy.NewHTTPClient(proxyURL, 0); err != nil {
			return "", err
		}
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		return "", common.NewError("the connection outbound cannot read a certificate")
	}
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // lgtm[go/disabled-certificate-check]
	// The pin must be the certificate of the host asked, not of wherever it redirects.
	client.CheckRedirect = runtime.NoCrossHostRedirect
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return "", netsafe.WithoutRequestURL(err)
	}
	defer resp.Body.Close()
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return "", common.NewError("node did not present a TLS certificate")
	}
	sum := sha256.Sum256(resp.TLS.PeerCertificates[0].Raw)
	return base64.StdEncoding.EncodeToString(sum[:]), nil
}

// decryptToken exposes plaintext to callers. Failures blank only this token
// and surface through LastError instead of dropping the node row.
func decryptToken(n *model.Node) {
	if n == nil || n.ApiToken == "" {
		return
	}
	pt, err := nodetoken.Decrypt(n.Id, n.ApiToken)
	if err != nil {
		n.ApiToken = ""
		if n.LastError == "" {
			n.LastError = "token decrypt failed: " + err.Error()
		}
		return
	}
	n.ApiToken = pt
}

// ListOperational returns nodes ordered by id with decrypted API tokens,
// skipping dashboard inbound and client statistics queries.
func (s *NodeService) ListOperational() ([]*model.Node, error) {
	return listOperationalNodes(database.GetDB())
}

func listOperationalNodes(db *gorm.DB) ([]*model.Node, error) {
	var nodes []*model.Node
	err := db.Model(model.Node{}).Order("id asc").Find(&nodes).Error
	if err != nil || len(nodes) == 0 {
		return nodes, err
	}
	for _, n := range nodes {
		decryptToken(n)
	}
	return nodes, nil
}

func (s *NodeService) onlineEmailsByGuid() map[string]map[string]struct{} {
	svc := InboundService{}
	byGuid := svc.GetOnlineClientsByGuid()
	out := make(map[string]map[string]struct{}, len(byGuid))
	for guid, emails := range byGuid {
		set := make(map[string]struct{}, len(emails))
		for _, email := range emails {
			set[email] = struct{}{}
		}
		out[guid] = set
	}
	return out
}

// effectiveNodeGuid is a node's stable online/inbound attribution key: its
// reported panelGuid, or a master-local synthetic node-id fallback when the node
// has no GUID yet (old build) or its GUID is ambiguous. ambiguous comes from
// ambiguousNodeGuids.
func effectiveNodeGuid(n *model.Node, ambiguous map[string]struct{}) string {
	if n.Guid == "" {
		return synthNodeGuid(n.Id)
	}
	if n.Id > 0 {
		if _, bad := ambiguous[n.Guid]; bad {
			return synthNodeGuid(n.Id)
		}
	}
	return n.Guid
}

// ambiguousNodeGuids returns the panelGuids a node must not be attributed under
// directly, because doing so would merge two distinct identities: a GUID
// reported by more than one of this master's direct nodes (cloned node servers
// ship the same panelGuid in their copied settings), or a GUID equal to the
// master's own panelGuid (a node cloned from the master). A node holding such a
// GUID falls back to its node-unique synthNodeGuid. Transitive sub-nodes (Id 0)
// carry distinct descendant GUIDs by construction and are excluded.
func ambiguousNodeGuids(nodes []*model.Node, selfGuid string) map[string]struct{} {
	counts := make(map[string]int, len(nodes))
	for _, n := range nodes {
		if n.Id > 0 && n.Guid != "" {
			counts[n.Guid]++
		}
	}
	ambiguous := make(map[string]struct{})
	for guid, c := range counts {
		if c > 1 {
			ambiguous[guid] = struct{}{}
		}
	}
	if selfGuid != "" {
		if _, ok := counts[selfGuid]; ok {
			ambiguous[selfGuid] = struct{}{}
		}
	}
	return ambiguous
}

// effectiveNodeKey returns one node's attribution key without a preloaded node
// list — its panelGuid when that GUID uniquely identifies it among the master's
// nodes and differs from the master's own, otherwise its node-unique
// synthNodeGuid. Same rule as effectiveNodeGuid + ambiguousNodeGuids, for the
// write paths that handle a single node (online tree, IP attribution).
func effectiveNodeKey(node *model.Node) string {
	if node == nil {
		return ""
	}
	masterGuid, _ := (&SettingService{}).GetPanelGuid()
	key, _ := effectiveNodeKeyWithDB(database.GetDB(), node, masterGuid)
	return key
}

func effectiveNodeKeyWithDB(db *gorm.DB, node *model.Node, masterGuid string) (string, error) {
	if node.Guid == "" || node.Guid == masterGuid {
		return synthNodeGuid(node.Id), nil
	}
	var sameGuid int64
	err := db.Model(&model.Node{}).Where("guid = ?", node.Guid).Count(&sameGuid).Error
	if sameGuid > 1 {
		return synthNodeGuid(node.Id), err
	}
	return node.Guid, err
}

func (s *NodeService) GetById(id int) (*model.Node, error) {
	db := database.GetDB()
	n := &model.Node{}
	if err := db.Model(model.Node{}).Where("id = ?", id).First(n).Error; err != nil {
		return nil, err
	}
	decryptToken(n)
	return n, nil
}

func (s *NodeService) GetViewById(id int) (*NodeView, error) {
	n, err := s.GetById(id)
	if err != nil {
		return nil, err
	}
	return toNodeView(n), nil
}

// NodeForImport is the node an exported inbound is made on again, nil for this panel. Node ids differ between
// panels, so the server it ran on decides; only an export that does not name it goes by the id.
func (s *NodeService) NodeForImport(exported *model.Inbound) (*int, error) {
	if exported.NodeID == nil || *exported.NodeID <= 0 {
		return nil, nil
	}
	id, server := *exported.NodeID, exported.OriginNodeGuid
	var nodes []model.Node
	if err := database.GetDB().Select("id", "guid").Where("id = ? OR guid = ?", id, server).Find(&nodes).Error; err != nil {
		return nil, err
	}
	named := server != "" && server != model.SyntheticNodeGuid(id)
	var there []int
	for _, n := range nodes {
		if n.Id == id && (!named || n.Guid == server) {
			return &id, nil
		}
		if named && n.Guid == server {
			there = append(there, n.Id)
		}
	}
	// Of several clones none can be told to be the one.
	if len(there) != 1 {
		return nil, nil
	}
	return &there[0], nil
}

func normalizeBasePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if !strings.HasSuffix(p, "/") {
		p = p + "/"
	}
	return p
}

func (s *NodeService) normalize(n *model.Node) error {
	n.Name = strings.TrimSpace(n.Name)
	n.ApiToken = strings.TrimSpace(n.ApiToken)
	if n.Name == "" {
		return common.NewError("node name is required")
	}
	addr, err := netsafe.NormalizeHost(n.Address)
	if err != nil {
		return common.NewError(err.Error())
	}
	n.Address = addr
	if n.Port <= 0 || n.Port > 65535 {
		return common.NewError("node port must be 1-65535")
	}
	if n.Scheme != "http" && n.Scheme != "https" {
		n.Scheme = "https"
	}
	if n.TlsVerifyMode != "skip" && n.TlsVerifyMode != "pin" && n.TlsVerifyMode != "mtls" {
		n.TlsVerifyMode = "verify"
	}
	if n.TlsVerifyMode == "mtls" && n.Scheme != "https" {
		return common.NewError("mtls requires the node scheme to be https")
	}
	n.PinnedCertSha256 = strings.TrimSpace(n.PinnedCertSha256)
	if n.InboundSyncMode != "selected" {
		n.InboundSyncMode = "all"
		n.InboundTags = nil
	} else {
		seen := make(map[string]struct{}, len(n.InboundTags))
		tags := make([]string, 0, len(n.InboundTags))
		for _, tag := range n.InboundTags {
			tag = strings.TrimSpace(tag)
			if tag == "" {
				continue
			}
			if _, ok := seen[tag]; ok {
				continue
			}
			seen[tag] = struct{}{}
			tags = append(tags, tag)
		}
		n.InboundTags = tags
	}
	if n.TlsVerifyMode == "pin" {
		if _, err := runtime.DecodeCertPin(n.PinnedCertSha256); err != nil {
			return common.NewError(err.Error())
		}
	}
	n.BasePath = normalizeBasePath(n.BasePath)
	return nil
}

func (s *NodeService) Create(n *model.Node) error {
	if err := s.normalize(n); err != nil {
		return err
	}
	enable, plaintext := n.Enable, n.ApiToken
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		// The id-bound ciphertext can only be produced after insertion. Never put
		// plaintext in the initial tuple: PostgreSQL WAL would retain it.
		if nodetoken.Enabled() {
			n.ApiToken = ""
			defer func() { n.ApiToken = plaintext }()
		}
		if err := refuseTakenNodeName(tx, n.Id, n.Name); err != nil {
			return err
		}
		if err := tx.Create(n).Error; err != nil {
			return err
		}
		// GORM drops a false for its default on insert, so a node added disabled came up enabled.
		if !enable {
			if err := tx.Model(n).UpdateColumn("enable", false).Error; err != nil {
				return err
			}
		}
		if !nodetoken.Enabled() {
			return nil
		}
		enc, err := nodetoken.Encrypt(n.Id, plaintext)
		if err != nil {
			return err
		}
		if enc == plaintext {
			return nil // off-mode / empty token: nothing to rewrite
		}
		// DB column gets ciphertext; the in-memory struct keeps plaintext so the
		// create response echoes the same usable value GetById would return.
		return tx.Model(model.Node{}).Where("id = ?", n.Id).Update("api_token", enc).Error
	})
}

func refuseTakenNodeName(tx *gorm.DB, id int, name string) error {
	var taken int64
	if err := tx.Model(&model.Node{}).Where("name = ? AND id <> ?", name, id).Count(&taken).Error; err != nil || taken == 0 {
		return err
	}
	return common.NewErrorf("another node is already named %q", name)
}

func (s *NodeService) CreateFromRequest(req *NodeMutationRequest) (*NodeView, error) {
	if err := req.validateCredentials(true); err != nil {
		return nil, err
	}
	n := req.toNode(nil)
	n.Id = 0
	if err := s.Create(n); err != nil {
		return nil, err
	}
	if n.Enable && n.OutboundTag != "" {
		xrayState.noteConfigChange()
	}
	return toNodeView(n), nil
}

// nodeSelectionGrew reports a save that starts managing inbounds the panel has
// not imported yet; the sweep must wait for the next clean sync to adopt them.
func nodeSelectionGrew(existing, in *model.Node) bool {
	if in.InboundSyncMode != "selected" {
		return existing.InboundSyncMode == "selected"
	}
	old := make(map[string]struct{}, len(existing.InboundTags))
	for _, tag := range existing.InboundTags {
		old[tag] = struct{}{}
	}
	for _, tag := range in.InboundTags {
		if _, ok := old[tag]; !ok {
			return true
		}
	}
	return false
}

// onlyAddsSelectedTags reports a save that leaves an enabled node as it was and selects more of
// its inbounds: there is nothing to push, the next clean snapshot imports them (#7841).
func onlyAddsSelectedTags(current, next *model.Node) bool {
	if current.InboundSyncMode != "selected" || next.InboundSyncMode != "selected" ||
		current.Name != next.Name || current.Remark != next.Remark ||
		!runtime.SameNodeEnrollment(current, next) || !nodeSelectionGrew(current, next) {
		return false
	}
	return !slices.ContainsFunc(current.InboundTags, func(tag string) bool {
		return !slices.Contains(next.InboundTags, tag)
	})
}

func (s *NodeService) UpdateFromRequest(id int, req *NodeMutationRequest) error {
	if err := req.validateCredentials(false); err != nil {
		return err
	}
	db := database.GetDB()
	existing := &model.Node{}
	if err := db.Where("id = ?", id).First(existing).Error; err != nil {
		return err
	}
	in := req.toNode(existing)
	if err := s.normalize(in); err != nil {
		return err
	}
	apiToken := ""
	switch {
	case req.ClearApiToken:
	case req.ApiToken != nil:
		var err error
		if apiToken, err = nodetoken.Encrypt(id, *req.ApiToken); err != nil {
			return err
		}
	default:
		var err error
		if apiToken, err = keptNodeToken(existing, in); err != nil {
			return err
		}
	}
	if apiToken == "" && in.Enable && in.TlsVerifyMode != "mtls" {
		return common.NewError("apiToken is required unless mtls is enabled")
	}
	updates := map[string]any{
		"name":                  in.Name,
		"remark":                in.Remark,
		"scheme":                in.Scheme,
		"address":               in.Address,
		"port":                  in.Port,
		"base_path":             in.BasePath,
		"api_token":             apiToken,
		"allow_private_address": in.AllowPrivateAddress,
		"tls_verify_mode":       in.TlsVerifyMode,
		"pinned_cert_sha256":    in.PinnedCertSha256,
		"inbound_sync_mode":     in.InboundSyncMode,
		"outbound_tag":          in.OutboundTag,
	}
	nothingToPush, err := s.saveNodeUpdate(db, id, in, req.KnownInboundTags, updates)
	if err != nil {
		return err
	}
	if NodeEgressChanged(existing, in) {
		xrayState.noteConfigChange()
	}
	if nothingToPush {
		return nil
	}
	if mgr := runtime.GetManager(); mgr != nil {
		mgr.InvalidateNode(id)
	}
	invalidateNodeOnlinePolls(id)
	return nil
}

// editedSelection applies to current what an edit that started from known made of it.
func editedSelection(current, known, edited []string) []string {
	selection := slices.DeleteFunc(slices.Clone(current), func(tag string) bool {
		return slices.Contains(known, tag) && !slices.Contains(edited, tag)
	})
	for _, tag := range edited {
		if !slices.Contains(known, tag) && !slices.Contains(selection, tag) {
			selection = append(selection, tag)
		}
	}
	return selection
}

// saveNodeUpdate reports whether the save left the node nothing to push. The caller then keeps the
// node's runtime: only a reconcile finds the tags it has learned for adopted inbounds again.
func (s *NodeService) saveNodeUpdate(db *gorm.DB, id int, in *model.Node, knownTags []string, updates map[string]any) (nothingToPush bool, err error) {
	var enabledChanged bool
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := inboundmove.GuardNodeMutation(tx, id); err != nil {
			return err
		}
		current := &model.Node{}
		if err := tx.Where("id = ?", id).First(current).Error; err != nil {
			return err
		}
		if err := refuseTakenNodeName(tx, id, in.Name); err != nil {
			return err
		}
		next := *in
		next.Id, next.CreatedAt, next.ApiToken = current.Id, current.CreatedAt, updates["api_token"].(string)
		if knownTags != nil && next.InboundSyncMode == "selected" {
			next.InboundTags = editedSelection(current.InboundTags, knownTags, next.InboundTags)
		}
		inboundTagsJSON, err := json.Marshal(next.InboundTags)
		if err != nil {
			return err
		}
		updates["inbound_tags"] = string(inboundTagsJSON)
		if nodeSelectionGrew(current, &next) {
			updates["inbounds_adopted_at"] = 0
		}
		if nodeEndpointChanged(current, &next) {
			updates["status"] = nodeStatusUnverified
		}
		nothingToPush = onlyAddsSelectedTags(current, &next)
		if err := tx.Model(model.Node{}).Where("id = ?", id).Updates(updates).Error; err != nil {
			return err
		}
		changed, err := updateNodeEnable(tx, id, in.Enable)
		if err != nil {
			return err
		}
		enabledChanged = changed
		if nothingToPush {
			return nil
		}
		return s.MarkNodeDirtyTx(tx, id)
	})
	if err != nil {
		return false, err
	}
	if enabledChanged {
		invalidateNodeHealthEnrollment(id)
	}
	return nothingToPush, nil
}

// keptNodeToken is the token that stored, saved as next, keeps. It was entered for one server and goes to no
// other; mtls works without one.
func keptNodeToken(stored, next *model.Node) (string, error) {
	switch {
	case stored.ApiToken == "" || provesSameServer(stored, next):
		return stored.ApiToken, nil
	case next.TlsVerifyMode == "mtls":
		return "", nil
	default:
		return "", common.NewError("the stored API token belongs to the server it was entered for: enter the API token of this one")
	}
}

// provesSameServer reports that whoever answers next is as surely the server of stored as before the edit. A pin
// names its server at any address, so a new one is taken only along with the token.
func provesSameServer(stored, next *model.Node) bool {
	isPinned := func(n *model.Node) bool { return n.Scheme == "https" && n.TlsVerifyMode == "pin" }
	if isPinned(next) {
		pinned, err := runtime.DecodeCertPin(stored.PinnedCertSha256)
		given, givenErr := runtime.DecodeCertPin(next.PinnedCertSha256)
		return isPinned(stored) && err == nil && givenErr == nil && bytes.Equal(pinned, given)
	}
	if !strings.EqualFold(stored.Address, next.Address) || stored.Port != next.Port {
		return false
	}
	unchecked := stored.Scheme != "https" || stored.TlsVerifyMode == "skip"
	return unchecked || next.Scheme == "https" && (next.TlsVerifyMode == "verify" || next.TlsVerifyMode == "mtls")
}

func (s *NodeService) RuntimeNodeFromRequest(id int, req *NodeMutationRequest) (*model.Node, error) {
	if err := req.validateCredentials(id == 0); err != nil {
		return nil, err
	}
	var stored *model.Node
	if id > 0 {
		var err error
		if stored, err = s.GetById(id); err != nil {
			return nil, err
		}
	}
	n := req.toNode(stored)
	n.Id = id
	if err := s.normalize(n); err != nil {
		return nil, err
	}
	if stored != nil && req.ApiToken == nil && !req.ClearApiToken {
		var err error
		if n.ApiToken, err = keptNodeToken(stored, n); err != nil {
			return nil, err
		}
	}
	if n.ApiToken == "" && n.Enable && n.TlsVerifyMode != "mtls" {
		return nil, common.NewError("apiToken is required unless mtls is enabled")
	}
	return n, nil
}

func (s *NodeService) NodeFromRequestForCertificate(req *NodeMutationRequest) (*model.Node, error) {
	if req == nil {
		return nil, common.NewError("node request is required")
	}
	n := req.toNode(nil)
	// Reading the certificate is how its pin gets filled in, so the request may still lack it.
	n.TlsVerifyMode, n.PinnedCertSha256 = "", ""
	if err := s.normalize(n); err != nil {
		return nil, err
	}
	return n, nil
}

// MigrateNodeTokensToActiveKey uses compare-and-swap to avoid clobbering live
// changes. Current-key rows are skipped; changed and skipped counts are returned.
func (s *NodeService) MigrateNodeTokensToActiveKey() (int, int, error) {
	codec := nodetoken.Active()
	if !codec.Enabled() {
		return 0, 0, errors.New("node-token encryption is off; set NODE_TOKEN_ENCRYPTION=migration|required and a key first")
	}
	db := database.GetDB()
	var nodes []*model.Node
	if err := db.Model(model.Node{}).Order("id asc").Find(&nodes).Error; err != nil {
		return 0, 0, err
	}
	changed, skipped := 0, 0
	for _, n := range nodes {
		old := n.ApiToken
		if old == "" {
			skipped++
			continue
		}
		if codec.EncryptedWithActive(old) {
			if _, err := codec.Decrypt(n.Id, old); err != nil {
				return changed, skipped, fmt.Errorf("node %d validate active ciphertext: %w", n.Id, err)
			}
			skipped++
			continue
		}
		plain, err := codec.Decrypt(n.Id, old) // plaintext passes through; old-key ciphertext is decrypted
		if err != nil {
			return changed, skipped, fmt.Errorf("node %d decrypt: %w", n.Id, err)
		}
		enc, err := codec.Encrypt(n.Id, plain)
		if err != nil {
			return changed, skipped, fmt.Errorf("node %d encrypt: %w", n.Id, err)
		}
		res := db.Model(model.Node{}).Where("id = ? AND api_token = ?", n.Id, old).Update("api_token", enc)
		if res.Error != nil {
			return changed, skipped, res.Error
		}
		if res.RowsAffected == 1 {
			changed++
		} else {
			skipped++ // raced with a live update; a later run handles it
		}
	}
	return changed, skipped, nil
}

func (s *NodeService) GetRemoteInboundOptions(ctx context.Context, n *model.Node) ([]runtime.RemoteInboundOption, error) {
	if err := s.normalize(n); err != nil {
		return nil, err
	}
	if n.OutboundTag == "" {
		return runtime.NewRemote(n, nil).ListInboundOptions(ctx)
	}
	// As in ProbeCandidate: a node being added or edited has no lasting egress bridge yet, so the list call
	// needs a temporary one.
	var options []runtime.RemoteInboundOption
	var err error
	if refused := s.withOutboundBridge(n.Id, n.OutboundTag, func(proxyURL string) {
		options, err = runtime.NewRemote(n, staticEgressResolver(proxyURL)).ListInboundOptions(ctx)
	}); refused != nil {
		return nil, refused
	}
	return options, err
}

// staticEgressResolver hands the proxy URL of a temporary bridge to runtime.NewRemote.
type staticEgressResolver string

func (r staticEgressResolver) NodeEgressProxyURL(int, string) (string, error) {
	return string(r), nil
}

// EnsureInboundTagAllowedTx adds the tag of an inbound made here to a "selected" node; the next sync
// would delete the inbound otherwise. Tags are never taken away: the node may report the former one longer.
func (s *NodeService) EnsureInboundTagAllowedTx(tx *gorm.DB, nodeID int, tag string) error {
	tag = strings.TrimSpace(tag)
	if nodeID <= 0 || tag == "" {
		return nil
	}
	if tx == nil {
		tx = database.GetDB()
	}
	node := &model.Node{}
	if err := tx.Where("id = ?", nodeID).First(node).Error; err != nil {
		return err
	}
	tag = node.TagThere(tag)
	if node.InboundSyncMode != "selected" || slices.Contains(node.InboundTags, tag) {
		return nil
	}
	buf, err := json.Marshal(append(node.InboundTags, tag))
	if err != nil {
		return err
	}
	return tx.Model(model.Node{}).Where("id = ?", nodeID).
		Updates(map[string]any{"inbound_tags": string(buf)}).Error
}

// nodeSelection is what a "selected" node is synced for: tags as the node itself has them. nil selects all.
type nodeSelection map[string]struct{}

func nodeSelectionOf(n *model.Node) nodeSelection {
	if n == nil || n.InboundSyncMode != "selected" {
		return nil
	}
	selection := make(nodeSelection, len(n.InboundTags))
	for _, tag := range n.InboundTags {
		selection[tag] = struct{}{}
	}
	return selection
}

func (s nodeSelection) has(tag string) bool {
	_, ok := s[tag]
	return s == nil || ok
}

// picks lists the selected ones of the node's inbounds, given as tag and server. A tag that is not selected
// can be there in its other form: older builds pushed n<id>-x and selected by either.
func (s nodeSelection) picks(n *model.Node, origins map[string]string) map[string]struct{} {
	picked := make(map[string]struct{})
	prefix := model.NodeTagPrefix(n.Id)
	for tag, origin := range origins {
		if s.has(tag) {
			picked[tag] = struct{}{}
			continue
		}
		other, prefixed := strings.CutPrefix(tag, prefix)
		if !prefixed {
			other = prefix + tag
		}
		if _, exact := origins[other]; !exact && s.has(other) && n.ServerBelow(origin) == "" {
			picked[tag] = struct{}{}
		}
	}
	return picked
}

// reportedOrigins says for each tag a snapshot lists on which server the inbound runs.
func reportedOrigins(inbounds []*model.Inbound) map[string]string {
	origins := make(map[string]string, len(inbounds))
	for _, ib := range inbounds {
		if ib != nil {
			origins[ib.Tag] = ib.OriginNodeGuid
		}
	}
	return origins
}

// manages reports that the panel's inbound tag, on the server origin, is one it syncs. A deselected one is
// still served by the node but not reported here, so its absence must never be read as "the node deleted it".
func (s nodeSelection) manages(n *model.Node, tag, origin string) bool {
	return s.has(n.TagThere(tag)) || s.has(tag) && n.ServerBelow(origin) != ""
}

// ErrAmbiguousNodeRename stops a poll that cannot tell which of several inbounds was renamed:
// guessing would merge one inbound's clients into the other's row.
var ErrAmbiguousNodeRename = errors.New("several inbounds outside the node's selection hold the port of a selected inbound it no longer reports")

// ScopeNodeSnapshot leaves a "selected" node's snapshot with what the master manages there. The
// stored rows say what the node serves under another tag: the runtime forgets it on a restart.
func ScopeNodeSnapshot(ctx context.Context, n *model.Node, snap *runtime.TrafficSnapshot) error {
	if n == nil || snap == nil {
		return nil
	}
	if err := holdBackOwnInbounds(n, snap); err != nil {
		return err
	}
	if err := holdBackSharedInbounds(database.GetDB().WithContext(ctx), n, snap); err != nil {
		return err
	}
	if n.InboundSyncMode != "selected" {
		return nil
	}
	renamed, err := renamedManagedInboundTags(database.GetDB().WithContext(ctx), n, snap)
	if err != nil {
		return err
	}
	for _, tag := range renamed {
		if !slices.Contains(snap.ManagedAliases, tag) {
			snap.ManagedAliases = append(snap.ManagedAliases, tag)
		}
	}
	FilterNodeSnapshot(n, snap)
	return nil
}

// renamedManagedInboundTags lists the node's tags outside the selection that a selected inbound has now: the
// one the node still reports by its id, or the one on its listener on the same server.
func renamedManagedInboundTags(db *gorm.DB, n *model.Node, snap *runtime.TrafficSnapshot) ([]string, error) {
	selection := nodeSelectionOf(n)
	picked := selection.picks(n, reportedOrigins(snap.Inbounds))
	outside := slices.DeleteFunc(slices.Clone(snap.Inbounds), func(ib *model.Inbound) bool {
		if ib == nil {
			return true
		}
		_, in := picked[ib.Tag]
		return in
	})
	if len(outside) == 0 {
		return nil, nil
	}
	links, err := loadNodeInboundLinks(db, n.Id)
	if err != nil {
		return nil, err
	}
	var rows []model.Inbound
	if err := db.Model(model.Inbound{}).Select("id", "tag", "port", "protocol", "listen", "origin_node_guid").
		Where("node_id = ?", n.Id).Find(&rows).Error; err != nil {
		return nil, err
	}
	reported := make(map[int]struct{}, len(rows))
	for tag, row := range links.pair(rows, snap.Inbounds) {
		if _, in := picked[tag]; in {
			reported[row.Id] = struct{}{}
		}
	}
	missing := make(map[int]*model.Inbound)
	for i := range rows {
		row := &rows[i]
		_, isReported := reported[row.Id]
		// Without an origin the node has never reported the row: what holds its port is not it.
		if !isReported && row.OriginNodeGuid != "" && selection.manages(n, row.Tag, row.OriginNodeGuid) {
			missing[row.Id] = row
		}
	}
	var renamed []string
	onListener := make(map[int][]string)
	for _, ib := range outside {
		if _, ok := missing[links.byRemote[ib.Id].InboundId]; ok {
			renamed = append(renamed, ib.Tag)
			continue
		}
		for _, row := range missing {
			same, _ := runtime.SameNodeServer(&links.node, row.OriginNodeGuid, ib.OriginNodeGuid)
			// While the node has yet to take the row's new listener, nothing there is the row by its port.
			if (same || ib.OriginNodeGuid == "") && listenerOf(row) == listenerOf(ib) && !links.renaming(row) {
				onListener[row.Id] = append(onListener[row.Id], ib.Tag)
			}
		}
	}
	for _, tags := range onListener {
		if len(tags) > 1 {
			return nil, fmt.Errorf("%w: %s", ErrAmbiguousNodeRename, strings.Join(tags, ", "))
		}
		renamed = append(renamed, tags[0])
	}
	slices.Sort(renamed)
	return renamed, nil
}

func FilterNodeSnapshot(n *model.Node, snap *runtime.TrafficSnapshot) {
	if n == nil || snap == nil || n.InboundSyncMode != "selected" {
		return
	}
	picked := nodeSelectionOf(n).picks(n, reportedOrigins(snap.Inbounds))
	for _, tag := range snap.ManagedAliases {
		picked[tag] = struct{}{}
	}
	snap.Inbounds = slices.DeleteFunc(slices.Clone(snap.Inbounds), func(ib *model.Inbound) bool {
		if ib == nil {
			return true
		}
		_, in := picked[ib.Tag]
		return !in
	})
}

func (s *NodeService) Delete(id int) error {
	routingHolder := s.sharedRoutingHolder(id)
	// Order the attachment check with snapshot adoption on the shared writer.
	var hadEgress bool
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := inboundmove.GuardNodeMutation(tx, id); err != nil {
			return err
		}
		var attached int64
		if err := tx.Model(&model.Inbound{}).Where("node_id = ?", id).Count(&attached).Error; err != nil {
			return err
		}
		if attached > 0 {
			return common.NewError(fmt.Sprintf("cannot delete node: %d inbound(s) still attached to it; detach or delete them first", attached))
		}
		var n model.Node
		// Match the attribution reporter's node-before-attribution order.
		reporter := tx.Select("guid, enable, outbound_tag").Where("id = ?", id)
		if tx.Name() == database.DialectPostgres {
			reporter = reporter.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := reporter.First(&n).Error; err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		hadEgress = n.Enable && n.OutboundTag != ""
		for _, learned := range []any{&model.NodeClientTraffic{}, &model.NodeClientSwitch{}} {
			if err := tx.Where("node_id = ?", id).Delete(learned).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingReset{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingDepletion{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingClientDelete{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingInboundDelete{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeInboundLink{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeInboundFallbackParent{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingInboundReset{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodeClientReplica{}).Error; err != nil {
			return err
		}
		if err := tx.Where("node_id = ?", id).Delete(&model.NodePendingReplicaRetirement{}).Error; err != nil {
			return err
		}
		guids := []string{synthNodeGuid(id)}
		if n.Guid != "" {
			guids = append(guids, n.Guid)
		}
		if err := tx.Where("node_guid IN ?", guids).Delete(&model.NodeClientIp{}).Error; err != nil {
			return err
		}
		return tx.Where("id = ?", id).Delete(&model.Node{}).Error
	}); err != nil {
		return err
	}
	clearNodeReplicaRetirementHint(id)
	clearDeferredDepletionHint(id)
	nodeInstances.forget(id)
	invalidateNodeHealthEnrollment(id)
	removeSharedRoutingFromDeleted(routingHolder)
	if mgr := runtime.GetManager(); mgr != nil {
		mgr.InvalidateNode(id)
	}
	invalidateNodeOnlinePolls(id)
	for _, metric := range NodeMetricKeys {
		nodeMetrics.drop(nodeMetricKey(id, metric))
	}
	if hadEgress {
		xrayState.noteConfigChange()
	}
	return nil
}

// NodeEgressChanged reports a change in the outbound bridge the core runs for a node, nil being no node.
func NodeEgressChanged(existing, next *model.Node) bool {
	active := func(n *model.Node) string {
		if n == nil || !n.Enable {
			return ""
		}
		return n.OutboundTag
	}
	return active(existing) != active(next)
}

// nodeStatusUnverified keeps config and usage away from a server no heartbeat has identified yet.
const nodeStatusUnverified = "unknown"

func nodeEndpointChanged(a, b *model.Node) bool {
	return a.Scheme != b.Scheme || !strings.EqualFold(a.Address, b.Address) || a.Port != b.Port || a.BasePath != b.BasePath
}

// SetEnable switches a node on or off without asking its server. One that is switched on is waited for, unless
// another enabled entry has its server.
func (s *NodeService) SetEnable(id int, enable bool) error {
	return s.setEnable(id, enable, nil)
}

// SwitchOnAnswering switches on a node whose server gave answer to ProbeCandidate.
func (s *NodeService) SwitchOnAnswering(id int, answer HeartbeatPatch) error {
	return s.setEnable(id, true, &answer)
}

func (s *NodeService) setEnable(id int, enable bool, answer *HeartbeatPatch) error {
	var changed bool
	if err := runSerializedTx(func(tx *gorm.DB) error {
		if err := inboundmove.GuardNodeMutation(tx, id); err != nil {
			return err
		}
		var err error
		if changed, err = updateNodeEnable(tx, id, enable); err != nil || !changed || !enable {
			return err
		}
		return refuseServerInUse(tx, id, answer)
	}); err != nil {
		return err
	}
	if changed {
		invalidateNodeHealthEnrollment(id)
		xrayState.noteConfigChange()
	}
	if !enable {
		nodeInstances.forget(id)
	}
	if mgr := runtime.GetManager(); mgr != nil {
		mgr.InvalidateNode(id)
	}
	invalidateNodeOnlinePolls(id)
	return nil
}

// refuseServerInUse undoes switching on an entry whose server another enabled one has, as far as answer, or the
// last one that was stored, can tell.
func refuseServerInUse(tx *gorm.DB, id int, answer *HeartbeatPatch) error {
	var holders []model.Node
	var err error
	if answer != nil {
		holders, err = otherEntriesOf(tx, id, model.ServerRef{Guid: answer.Guid, Instance: answer.instance}, answer.apart)
	} else {
		var guid string
		if err := tx.Model(&model.Node{}).Where("id = ?", id).Pluck("guid", &guid).Error; err != nil || guid == "" {
			return err
		}
		holders, err = enabledEntriesOf(tx, id, guid, nil)
	}
	if err != nil || len(holders) == 0 {
		return err
	}
	return mayBeTheServerOf(&holders[0])
}

func updateNodeEnable(tx *gorm.DB, id int, enable bool) (bool, error) {
	result := tx.Model(model.Node{}).
		Where("id = ? AND (enable <> ? OR enable IS NULL)", id, enable).
		Updates(map[string]any{"enable": enable, "status": nodeStatusUnverified})
	return result.RowsAffected != 0, result.Error
}

func invalidateNodeOnlinePolls(id int) {
	onlineState().InvalidateNodeOnlinePolls(id)
}

// GetWebCertFiles asks a node for its own web TLS certificate/key file paths,
// used by "Set Cert from Panel" so a node-assigned inbound gets paths that
// exist on the node rather than the central panel. See issue #4854.
func (s *NodeService) GetWebCertFiles(id int) (*runtime.WebCertFiles, error) {
	n, err := s.GetById(id)
	if err != nil || n == nil {
		return nil, fmt.Errorf("node not found")
	}
	if !n.Enable {
		return nil, fmt.Errorf("node is disabled")
	}
	mgr := runtime.GetManager()
	if mgr == nil {
		return nil, fmt.Errorf("runtime manager unavailable")
	}
	remote, err := mgr.RemoteFor(n)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return remote.GetWebCertFiles(ctx)
}

// GetCertHash asks a node for the pins of a certificate file its inbounds use.
func (s *NodeService) GetCertHash(ctx context.Context, id int, certFile string) ([]string, error) {
	node, mgr, err := s.enabledNodeTarget(id)
	if err != nil {
		return nil, err
	}
	remote, err := mgr.RemoteFor(node)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return remote.GetCertHash(ctx, certFile)
}

// NodeUpdateResult reports the outcome of triggering a panel self-update on one
// node so the UI can show per-node success/failure for a bulk request.
type NodeUpdateResult struct {
	Id    int    `json:"id"`
	Name  string `json:"name"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// PanelUpdateMode controls how UpdatePanelsWithOptions picks each target node's update channel.
type PanelUpdateMode int

const (
	// PanelUpdateLegacy omits the dev flag so each node follows its saved setting.
	PanelUpdateLegacy PanelUpdateMode = iota
	// PanelUpdateExplicitChannel sends an explicit dev=true or dev=false override to every target.
	PanelUpdateExplicitChannel
	// PanelUpdatePreserveChannel resolves each node's installed channel from a live status probe.
	PanelUpdatePreserveChannel
)

// PanelUpdateOptions configures channel selection for UpdatePanelsWithOptions.
type PanelUpdateOptions struct {
	Mode                     PanelUpdateMode
	Dev                      bool
	ValidateExplicitReceiver bool
	ResolveLatest            func(ctx context.Context, channel version.PanelChannel) (string, error)
}

type channelReleaseMemo struct {
	once sync.Once
	ver  string
	err  error
}

// beforeVerifiedPanelUpdateRemoteHook is an optional test seam invoked between final read and Remote acquisition.
var beforeVerifiedPanelUpdateRemoteHook func()

// UpdatePanelsWithOptions triggers remote self-updates with explicit, legacy, or preserved channels.
func (s *NodeService) UpdatePanelsWithOptions(ids []int, opts PanelUpdateOptions) ([]NodeUpdateResult, error) {
	mgr := runtime.GetManager()
	if mgr == nil {
		return nil, fmt.Errorf("runtime manager unavailable")
	}
	var stableMemo channelReleaseMemo
	resolveStableLatest := func(ctx context.Context) (string, error) {
		if opts.ResolveLatest == nil {
			return "", fmt.Errorf("release metadata lookup unavailable")
		}
		stableMemo.once.Do(func() {
			stableMemo.ver, stableMemo.err = opts.ResolveLatest(ctx, version.ChannelStable)
		})
		return stableMemo.ver, stableMemo.err
	}

	results, panics := fanoutInboundResults(ids, nodeFanoutConcurrency, func(i int) NodeUpdateResult {
		id := ids[i]
		dbGen := database.ConnectionGeneration()
		n, err := s.GetById(id)
		if err != nil || n == nil {
			return NodeUpdateResult{Id: id, OK: false, Error: "node not found"}
		}
		res := NodeUpdateResult{Id: id, Name: n.Name}
		switch {
		case !n.Enable:
			res.Error = "node is disabled"
		case n.Status != "online":
			res.Error = "node is offline"
		default:
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			switch opts.Mode {
			case PanelUpdatePreserveChannel:
				if err := s.dispatchVerifiedPanelUpdate(ctx, mgr, n, dbGen, true, false, resolveStableLatest); err != nil {
					res.Error = err.Error()
				} else {
					res.OK = true
				}
			case PanelUpdateExplicitChannel:
				if opts.ValidateExplicitReceiver {
					if err := s.dispatchVerifiedPanelUpdate(ctx, mgr, n, dbGen, false, opts.Dev, nil); err != nil {
						res.Error = err.Error()
					} else {
						res.OK = true
					}
					return res
				}
				remote, remoteErr := mgr.RemoteFor(n)
				if remoteErr != nil {
					res.Error = remoteErr.Error()
					return res
				}
				devFlag := opts.Dev
				if updErr := remote.UpdatePanelWithChannel(ctx, &devFlag); updErr != nil {
					res.Error = updErr.Error()
				} else {
					res.OK = true
				}
			case PanelUpdateLegacy:
				remote, remoteErr := mgr.RemoteFor(n)
				if remoteErr != nil {
					res.Error = remoteErr.Error()
					return res
				}
				if updErr := remote.UpdatePanelWithChannel(ctx, nil); updErr != nil {
					res.Error = updErr.Error()
				} else {
					res.OK = true
				}
			default:
				res.Error = "unsupported panel update mode"
			}
		}
		return res
	})
	for i, panicErr := range panics {
		if panicErr != nil {
			results[i] = NodeUpdateResult{Id: ids[i], Error: panicErr.Error()}
		}
	}
	return results, nil
}

// dispatchVerifiedPanelUpdate probes the enrolled node, checks version support and stable
// downgrade safety, then re-fences enrollment, GUID and original DB generation before dispatch.
func (s *NodeService) dispatchVerifiedPanelUpdate(
	ctx context.Context,
	mgr *runtime.Manager,
	initial *model.Node,
	dbGen uint64,
	preserve bool,
	explicitDev bool,
	resolveStableLatest func(context.Context) (string, error),
) error {
	enrolled := *initial
	knownGUID := strings.TrimSpace(enrolled.Guid)

	if database.ConnectionGeneration() != dbGen {
		return fmt.Errorf("database state changed during update preflight")
	}

	// Local verifier bound to original dbGen; never calls Manager so RemoteForVerified is deadlock-free.
	verifyStillCurrent := func(reportedGUID string) (*model.Node, error) {
		if database.ConnectionGeneration() != dbGen {
			return nil, fmt.Errorf("database state changed during update preflight")
		}
		current, rerr := s.GetById(enrolled.Id)
		if rerr != nil || current == nil {
			return nil, fmt.Errorf("node was removed during update preflight")
		}
		if database.ConnectionGeneration() != dbGen {
			return nil, fmt.Errorf("database state changed during update preflight")
		}
		if !current.Enable || current.Status != "online" {
			return nil, fmt.Errorf("node is no longer enabled and online")
		}
		if !runtime.SameNodeEnrollment(&enrolled, current) {
			return nil, fmt.Errorf("node enrollment changed during update preflight")
		}
		curGUID := strings.TrimSpace(current.Guid)
		if curGUID != knownGUID || (curGUID != "" && reportedGUID != "" && curGUID != reportedGUID) {
			return nil, fmt.Errorf("node identity changed during update preflight")
		}
		return current, nil
	}

	patch, err := s.Probe(ctx, &enrolled)
	if err != nil && patch.protoRejected {
		if _, verr := verifyStillCurrent(""); verr != nil {
			return verr
		}
		mgr.ClearNodeProtobufSupport(&enrolled)
		patch, err = s.Probe(ctx, &enrolled)
	}
	if err != nil {
		return fmt.Errorf("cannot verify installed panel version: %w", err)
	}
	reportedGUID := strings.TrimSpace(patch.Guid)
	if knownGUID != "" && reportedGUID != "" && knownGUID != reportedGUID {
		return fmt.Errorf("node identity changed during update preflight")
	}

	reported := strings.TrimSpace(patch.PanelVersion)
	ch, _ := version.ClassifyPanelVersion(reported)
	if ch == version.ChannelUnknown {
		return fmt.Errorf("cannot determine update channel for reported panel version %q", reported)
	}
	if !version.SupportsExplicitUpdateChannel(reported) {
		return fmt.Errorf(
			"panel version %s does not support managed channel updates (requires v%s+ or dev+<commit>; update directly on the node)",
			reported, version.MinExplicitUpdateChannelVersion,
		)
	}

	devFlag := explicitDev
	if preserve {
		if ch == version.ChannelDev {
			devFlag = true
		} else {
			// Best-effort precheck against downgrading an ahead stable node; updater resolves latest independently.
			latest, lerr := resolveStableLatest(ctx)
			if lerr != nil {
				return fmt.Errorf("latest stable release metadata unavailable: %w", lerr)
			}
			cmp, ok := version.Compare(reported, latest)
			if !ok {
				return fmt.Errorf("latest stable release %q is invalid", latest)
			}
			if cmp > 0 {
				return fmt.Errorf("installed version %s is newer than latest published stable %s; refusing implicit downgrade", reported, latest)
			}
			devFlag = false
		}
	}

	current, err := verifyStillCurrent(reportedGUID)
	if err != nil {
		return err
	}
	if hook := beforeVerifiedPanelUpdateRemoteHook; hook != nil {
		hook()
	}

	remote, remoteErr := mgr.RemoteForVerified(current, func() error {
		_, verr := verifyStillCurrent(reportedGUID)
		return verr
	})
	if remoteErr != nil {
		return remoteErr
	}
	if database.ConnectionGeneration() != dbGen {
		return fmt.Errorf("database state changed during update preflight")
	}
	if _, verr := verifyStillCurrent(reportedGUID); verr != nil {
		return verr
	}
	if !remote.MatchesDeliveryEnrollment(current) {
		return fmt.Errorf("node delivery enrollment changed during update preflight")
	}
	if patch.capsObserved {
		h := make(http.Header, 2)
		h.Set(wirecodec.CapsHeader, patch.capsHeader)
		if patch.configLimitHeader != "" {
			h.Set(wirecodec.ConfigLimitHeader, patch.configLimitHeader)
		}
		mgr.RecordNodeCaps(current, h)
	}
	return remote.UpdatePanelWithChannel(ctx, &devFlag)
}

var ErrStaleNodeHeartbeat = errors.New("node changed or received a newer heartbeat while probing")

const (
	maxHeartbeatCASAttempts = 3
	heartbeatClockSlack     = time.Minute
)

// UpdateHeartbeatForEnrollment persists scheduled telemetry while sampled stays enabled and bound.
func (s *NodeService) UpdateHeartbeatForEnrollment(ctx context.Context, sampled *model.Node, p HeartbeatPatch) (bool, error) {
	if sampled == nil {
		return false, errors.New("sampled node is required")
	}
	return s.updateHeartbeat(ctx, sampled, true, p)
}

// UpdateHeartbeatForManualProbe persists manual test telemetry while sampled keeps its binding.
func (s *NodeService) UpdateHeartbeatForManualProbe(ctx context.Context, sampled *model.Node, p HeartbeatPatch) (bool, error) {
	if sampled == nil {
		return false, errors.New("sampled node is required")
	}
	return s.updateHeartbeat(ctx, sampled, false, p)
}

func (s *NodeService) updateHeartbeat(ctx context.Context, sampled *model.Node, requireEnabled bool, p HeartbeatPatch) (bool, error) {
	// Map updates bypass GORM field serializers. Encode availability explicitly.
	unavailable, err := json.Marshal(p.UnavailableMetrics)
	if err != nil {
		return false, err
	}
	telemetry, err := json.Marshal(p.Telemetry)
	if err != nil {
		return false, err
	}
	updates := map[string]any{
		"unavailable_metrics": string(unavailable),
		"telemetry":           string(telemetry),
		"status":              p.Status,
		"last_probe_at":       p.ProbedAt,
		"latency_ms":          p.LatencyMs,
		"xray_version":        p.XrayVersion,
		"panel_version":       p.PanelVersion,
		"cpu_pct":             p.CpuPct,
		"mem_pct":             p.MemPct,
		"uptime_secs":         p.UptimeSecs,
		"net_up":              p.NetUp,
		"net_down":            p.NetDown,
		"last_error":          p.LastError,
		"xray_state":          p.XrayState,
		"xray_error":          p.XrayError,
	}
	if p.Status == "online" {
		updates["last_heartbeat"] = p.ProbedAt
	}
	// Only learn the GUID; never clear a known one if an old build reports none.
	if p.Guid != "" {
		updates["guid"] = p.Guid
	}
	// Skip implicit transaction wrappers so a single UPDATE returns clean context cancellation.
	db := database.GetDB().WithContext(ctx).Session(&gorm.Session{SkipDefaultTransaction: true})
	id := sampled.Id
	var old model.Node
	updated := false
	for range maxHeartbeatCASAttempts {
		old = model.Node{}
		if err := db.Take(&old, sampled.Id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return false, nil
			}
			return false, err
		}
		storedToken := old.ApiToken
		decryptToken(&old)
		matches := runtime.SameNodeBinding(sampled, &old)
		if requireEnabled {
			matches = runtime.SameNodeEnrollment(sampled, &old)
		}
		// No probe lasts this long: a stamp further ahead means the clock was set back, not that a newer one won.
		clockSetBack := old.LastProbeAt > time.Now().Add(heartbeatClockSlack).Unix()
		outdated := p.ProbedAt > 0 && p.ProbedAt < old.LastProbeAt && !clockSetBack
		if !matches || outdated {
			return false, nil
		}
		// CAS the preceding transition fields so side effects compare against the exact predecessor.
		if p.Guid != "" && old.Guid != p.Guid {
			var rows int64
			taken := false
			err := runSerializedTxContextThen(ctx, func(tx *gorm.DB) error {
				if old.Enable {
					// Another entry may have got the server since this one was asked. The next heartbeat says so.
					holders, err := otherEntriesOf(tx, id, model.ServerRef{Guid: p.Guid, Instance: p.instance}, p.apart)
					if taken = len(holders) != 0; err != nil || taken {
						return err
					}
				}
				q := nodeBindingWhere(tx, old, storedToken).Where(
					"COALESCE(guid, '') = ? AND COALESCE(uptime_secs, 0) = ? AND COALESCE(status, '') = ? AND COALESCE(panel_version, '') = ? AND COALESCE(last_probe_at, 0) = ?",
					old.Guid, old.UptimeSecs, old.Status, old.PanelVersion, old.LastProbeAt,
				)
				if requireEnabled {
					q = q.Where("enable = ?", true)
				}
				res := q.Updates(updates)
				if res.Error != nil {
					return res.Error
				}
				rows = res.RowsAffected
				if rows == 0 || old.Guid == "" {
					return nil
				}
				return s.forgetNodeServerTx(tx, id, old.Guid)
			}, nil)
			if err != nil || taken {
				return false, err
			}
			if rows != 0 {
				updated = true
				break
			}
			continue
		}
		q := nodeBindingWhere(db, old, storedToken).Where(
			"COALESCE(guid, '') = ? AND COALESCE(uptime_secs, 0) = ? AND COALESCE(status, '') = ? AND COALESCE(panel_version, '') = ? AND COALESCE(last_probe_at, 0) = ?",
			old.Guid, old.UptimeSecs, old.Status, old.PanelVersion, old.LastProbeAt,
		)
		if requireEnabled {
			q = q.Where("enable = ?", true)
		}
		res := q.Updates(updates)
		if res.Error != nil {
			return false, res.Error
		}
		if res.RowsAffected != 0 {
			updated = true
			break
		}
	}
	if !updated {
		return false, nil
	}
	if p.Guid != "" {
		s.warnOnDuplicateGuid(id, p.Guid)
	}
	if p.Status == "online" && sampled.Enable {
		nodeInstances.record(id, p.instance, time.Now())
	}
	peerChanged := p.Guid != "" && (old.Guid != p.Guid || (p.UptimeSecs > 0 && p.UptimeSecs < old.UptimeSecs))
	if p.Status != "online" || peerChanged {
		invalidateNodeOnlinePolls(id)
	}
	peerRestarted := p.Guid != "" && ((old.Guid != "" && old.Guid != p.Guid) || (p.UptimeSecs > 0 && p.UptimeSecs < old.UptimeSecs))
	if mgr := runtime.GetManager(); mgr != nil {
		if peerChanged {
			mgr.InvalidateNodeSnapshot(id)
		}
		// Manual probes also persist telemetry for disabled nodes. Only an
		// accepted enabled enrollment can publish capability observations.
		if old.Enable {
			if !peerRestarted && p.Status == "online" && p.capsObserved {
				accepted := old
				if p.Guid != "" {
					accepted.Guid = p.Guid
				}
				h := make(http.Header, 2)
				h.Set(wirecodec.CapsHeader, p.capsHeader)
				if p.configLimitHeader != "" {
					h.Set(wirecodec.ConfigLimitHeader, p.configLimitHeader)
				}
				mgr.RecordNodeCaps(&accepted, h)
			} else if p.protoRejected {
				mgr.ClearNodeProtobufSupport(sampled)
			}
		}
	}
	if p.Status == "online" && (old.Status != "online" || peerChanged || (p.PanelVersion != "" && p.PanelVersion != old.PanelVersion)) {
		RearmNodeReplicaRetirements(id)
		if err := remindOfAbandonedMoves(ctx, id, cmp.Or(p.Guid, old.Guid)); err != nil {
			logger.Warningf("node %d: ask again for the inbound moves given up: %v", id, err)
		}
	}
	if p.Status == "online" {
		now := time.Unix(p.ProbedAt, 0)
		if !slices.Contains(p.UnavailableMetrics, "cpu") && (p.Telemetry == nil || p.Telemetry.CpuPct != nil) {
			nodeMetrics.append(nodeMetricKey(id, "cpu"), now, p.CpuPct)
		}
		if p.Telemetry == nil || p.Telemetry.MemUsedBytes != nil {
			nodeMetrics.append(nodeMetricKey(id, "mem"), now, p.MemPct)
		}
		if !slices.Contains(p.UnavailableMetrics, "netUp") {
			nodeMetrics.append(nodeMetricKey(id, "netUp"), now, float64(p.NetUp))
		}
		if !slices.Contains(p.UnavailableMetrics, "netDown") {
			nodeMetrics.append(nodeMetricKey(id, "netDown"), now, float64(p.NetDown))
		}
	}
	return true, nil
}

// warnedDupGuid remembers the (nodeID -> guid) pairs already warned about so a
// cloned-server collision is logged once, not every heartbeat.
var warnedDupGuid sync.Map

// warnOnDuplicateGuid logs once when a node reports a panelGuid already held by
// another node or by the master itself (the cloned-server footgun). Attribution
// still works — it falls back to node-unique keys — but the operator should
// regenerate the duplicate panelGuid to restore real identity and per-node IP
// attribution. Re-arms if the collision later clears.
func (s *NodeService) warnOnDuplicateGuid(id int, guid string) {
	var clash int64
	database.GetDB().Model(&model.Node{}).Where("guid = ? AND id <> ?", guid, id).Count(&clash)
	masterGuid, _ := (&SettingService{}).GetPanelGuid()
	if clash == 0 && guid != masterGuid {
		warnedDupGuid.Delete(id)
		return
	}
	if prev, ok := warnedDupGuid.Load(id); ok && prev == guid {
		return
	}
	warnedDupGuid.Store(id, guid)
	logger.Warningf("node %d reports panelGuid %s already used by another node or the master (cloned server?) — regenerate it on that node so online and IP attribution stay per-node", id, guid)
}

// forgetNodeServerTx drops what the previous server of a node, oldGuid, said: it is not true of the one that
// answers now. An inbound of a server below keeps its origin, or the new server would be told to run it.
func (s *NodeService) forgetNodeServerTx(tx *gorm.DB, id int, oldGuid string) error {
	if err := clearNodeDeliveredFingerprintsTx(tx, id); err != nil {
		return err
	}
	if err := tx.Model(&model.Inbound{}).Where("node_id = ? AND origin_node_guid IN ?", id, []string{oldGuid, synthNodeGuid(id)}).
		UpdateColumn("origin_node_guid", "").Error; err != nil {
		return err
	}
	if err := tx.Model(&model.Inbound{}).Where("node_id = ?", id).
		UpdateColumn("node_counter_epoch", model.NodeCountersUnknown).Error; err != nil {
		return err
	}
	if err := carryNodeInboundDeletesTx(tx, id, oldGuid); err != nil {
		return err
	}
	for _, learned := range []any{&model.NodeClientTraffic{}, &model.NodeClientSwitch{}, &model.NodeInboundLink{}, &model.NodeInboundFallbackParent{}, &model.NodePendingInboundReset{}} {
		if err := tx.Where("node_id = ?", id).Delete(learned).Error; err != nil {
			return err
		}
	}
	if err := tx.Model(&model.Node{}).Where("id = ?", id).
		UpdateColumns(map[string]any{"inbounds_adopted_at": 0, "config_sequence": 0, "config_run": ""}).Error; err != nil {
		return err
	}
	return s.MarkNodeDirtyTx(tx, id)
}

func (s *NodeService) MarkNodeDirty(id int) error {
	return s.MarkNodeDirtyTx(database.GetDB(), id)
}

func (s *NodeService) MarkNodeDirtyTx(tx *gorm.DB, id int) error {
	if id <= 0 {
		return nil
	}
	if tx == nil {
		return errors.New("nil db transaction")
	}
	now := time.Now().UnixMilli()
	return tx.Model(model.Node{}).
		Where("id = ?", id).
		Updates(map[string]any{
			"config_dirty":    true,
			"config_dirty_at": gorm.Expr(database.GreatestExpr("COALESCE(config_dirty_at, 0) + 1", "?"), now),
		}).Error
}

func (s *NodeService) ClearNodeDirty(id int, dirtyAt int64) error {
	if id <= 0 {
		return nil
	}
	return database.GetDB().Model(model.Node{}).
		Where("id = ? AND config_dirty_at = ?", id, dirtyAt).
		Update("config_dirty", false).Error
}

func nodeBindingWhere(db *gorm.DB, current model.Node, storedToken string) *gorm.DB {
	// Compare the stored binding at write time. Heartbeat telemetry can change concurrently.
	return db.Model(&model.Node{}).
		Where("id = ? AND created_at = ? AND enable = ?", current.Id, current.CreatedAt, current.Enable).
		Where("COALESCE(scheme, '') = ? AND COALESCE(address, '') = ? AND port = ? AND COALESCE(base_path, '') = ?",
			current.Scheme, current.Address, current.Port, current.BasePath).
		Where("COALESCE(api_token, '') = ? AND COALESCE(allow_private_address, false) = ?", storedToken, current.AllowPrivateAddress).
		Where("COALESCE(tls_verify_mode, '') = ? AND COALESCE(pinned_cert_sha256, '') = ? AND COALESCE(outbound_tag, '') = ?",
			current.TlsVerifyMode, current.PinnedCertSha256, current.OutboundTag)
}

func nodeEnrollmentWhere(db *gorm.DB, current model.Node, storedToken string) *gorm.DB {
	return nodeBindingWhere(db, current, storedToken).Where("enable = ?", true)
}

// SetDownNotified changes the persisted notification flag for the sampled enrollment.
func (s *NodeService) SetDownNotified(ctx context.Context, sampled *model.Node, notified bool) (bool, error) {
	db := database.GetDB().WithContext(ctx)
	var current model.Node
	if err := db.Take(&current, sampled.Id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, err
	}
	storedToken := current.ApiToken
	decryptToken(&current)
	if !runtime.SameNodeEnrollment(sampled, &current) {
		return false, nil
	}
	result := nodeEnrollmentWhere(db, current, storedToken).Update("down_notified", notified)
	return result.RowsAffected != 0, result.Error
}

func (s *NodeService) MarkNodeInboundsAdopted(id int) error {
	if id <= 0 {
		return nil
	}
	return database.GetDB().Model(model.Node{}).
		Where("id = ? AND inbounds_adopted_at = 0", id).
		Update("inbounds_adopted_at", time.Now().Unix()).Error
}

func (s *NodeService) NodeSyncState(id int) (enabled bool, status string, dirty bool, dirtyAt int64, err error) {
	return s.NodeSyncStateContext(context.Background(), id)
}

func (s *NodeService) NodeSyncStateContext(ctx context.Context, id int) (enabled bool, status string, dirty bool, dirtyAt int64, err error) {
	if id <= 0 {
		return false, "", false, 0, errors.New("invalid node id")
	}
	var row model.Node
	err = database.GetDB().WithContext(ctx).Model(model.Node{}).
		Select("enable", "status", "config_dirty", "config_dirty_at").
		Where("id = ?", id).
		First(&row).Error
	if err != nil {
		return false, "", false, 0, err
	}
	return row.Enable, row.Status, row.ConfigDirty, row.ConfigDirtyAt, nil
}

// IsNodePending reports whether a save targeting this node was deferred because
// the node is unreachable right now — offline or disabled — so the edit only
// reaches it on the next reconcile. It deliberately ignores config_dirty: that
// flag is set on EVERY node-backed edit as the reconcile self-heal marker,
// including edits pushed live to an online node, so keying the user-facing
// "saved, node offline, will sync" toast off it fired the warning on every save
// to a perfectly healthy online node.
func (s *NodeService) IsNodePending(id int) bool {
	enabled, status, _, _, err := s.NodeSyncState(id)
	if err != nil {
		return false
	}
	return !enabled || status != "online"
}

func nodeMetricKey(id int, metric string) string {
	return "node:" + strconv.Itoa(id) + ":" + metric
}

func (s *NodeService) AggregateNodeMetric(id int, metric string, bucketSeconds int, maxPoints int) []map[string]any {
	return nodeMetrics.aggregate(nodeMetricKey(id, metric), bucketSeconds, maxPoints)
}

func (s *NodeService) Probe(ctx context.Context, n *model.Node) (HeartbeatPatch, error) {
	return s.probeWithEgress(ctx, n, false)
}

func (s *NodeService) ProbePresence(ctx context.Context, n *model.Node) (HeartbeatPatch, error) {
	return s.probeWithEgress(ctx, n, true)
}

func (s *NodeService) probeWithEgress(ctx context.Context, n *model.Node, online bool) (HeartbeatPatch, error) {
	proxyURL, err := nodeEgressProxy(n)
	if err != nil {
		return HeartbeatPatch{ProbedAt: time.Now().Unix(), LastError: err.Error()}, err
	}
	return s.probe(ctx, n, proxyURL, online)
}

// nodeEgressProxy is the bridge that leads to a node over its outbound, or empty when it is reached directly.
func nodeEgressProxy(n *model.Node) (string, error) {
	mgr := runtime.GetManager()
	if n.OutboundTag == "" || mgr == nil {
		return "", nil
	}
	return mgr.NodeEgressProxyURL(n.Id, n.OutboundTag)
}

// ProbeCandidate checks a server before the panel saves an entry for it or switches one on: it must
// answer, through a temporary bridge when needed, and a NodeConflictError says why it may not be used.
func (s *NodeService) ProbeCandidate(ctx context.Context, n *model.Node) (HeartbeatPatch, error) {
	var patch HeartbeatPatch
	var err error
	check := func(proxyURL string) {
		if proxyURL == "" {
			patch, err = s.Probe(ctx, n)
		} else {
			patch, err = s.probe(ctx, n, proxyURL, false)
		}
		if err == nil {
			err = s.nodeConflict(ctx, n, patch, proxyURL)
			if conflict := (*NodeConflictError)(nil); errors.As(err, &conflict) && !errors.Is(err, ErrNodeIsThisPanel) &&
				keepsItsServer(n.Id, model.ServerRef{Guid: patch.Guid, Instance: patch.instance}) {
				err = nil
			}
			if err != nil {
				patch = HeartbeatPatch{ProbedAt: patch.ProbedAt, LatencyMs: patch.LatencyMs, LastError: err.Error()}
			}
		}
	}
	if n.OutboundTag == "" {
		check("")
	} else if refused := s.withOutboundBridge(n.Id, n.OutboundTag, check); refused != nil {
		return HeartbeatPatch{ProbedAt: time.Now().Unix(), LastError: refused.Error()}, refused
	}
	return patch, err
}

// withOutboundBridge runs fn with the URL of a temporary SOCKS5 bridge to outboundTag in the running Xray, for a node
// that has none in the config yet, as while it is added or edited. Without one fn does not run.
func (s *NodeService) withOutboundBridge(nodeID int, outboundTag string, fn func(proxyURL string)) error {
	if err := refuseLostEgress(outboundTag); err != nil {
		return err
	}
	bridge := openOutboundBridge(nodeID, outboundTag)
	if bridge == nil {
		return refuseWithoutBridge(outboundTag)
	}
	defer bridge.close()
	fn(bridge.proxyURL)
	return nil
}

// outboundBridge is one withOutboundBridge call's temporary inbound and leading
// routing rule, tied to the core process it was built in.
type outboundBridge struct {
	proc        *xray.Process
	api         xray.XrayAPI
	inboundTag  string
	outboundTag string
	proxyURL    string
}

// openBridges is guarded by the package lock. The core takes its routing only as a whole, so whoever sets it
// has to carry the rules of every bridge a probe is using.
var openBridges []*outboundBridge

func (b *outboundBridge) forget() {
	openBridges = slices.DeleteFunc(openBridges, func(open *outboundBridge) bool { return open == b })
}

// withOpenBridges puts the rules of the bridges open in proc before those of config, whose balancers they may use.
func withOpenBridges(proc *xray.Process, config json_util.RawMessage) []byte {
	routing := map[string]any{}
	if len(config) > 0 && json.Unmarshal(config, &routing) != nil {
		return config
	}
	var leading []any
	for _, bridge := range openBridges {
		if bridge.proc != proc {
			continue
		}
		target := "outboundTag"
		if routingTagIsBalancer(routing, bridge.outboundTag) {
			target = "balancerTag"
		}
		leading = append(leading, map[string]any{"type": "field", "inboundTag": []any{bridge.inboundTag}, target: bridge.outboundTag})
	}
	if len(leading) == 0 && len(config) > 0 {
		return config
	}
	rules, _ := routing["rules"].([]any)
	if leading = append(leading, rules...); len(leading) > 0 {
		routing["rules"] = leading
	}
	combined, err := json.Marshal(routing)
	if err != nil {
		return config
	}
	return combined
}

// openOutboundBridge holds the package lock, like every change to the running
// core, but not while the probe runs; nil means Xray is down or the build failed.
func openOutboundBridge(nodeID int, outboundTag string) *outboundBridge {
	lock.Lock()
	defer lock.Unlock()
	proc := XrayProcess()
	if proc == nil || !proc.IsRunning() {
		return nil
	}
	apiPort := proc.GetAPIPort()
	if apiPort <= 0 {
		return nil
	}

	listener, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		return nil
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	tag := fmt.Sprintf("node-test-%d-%d", nodeID, time.Now().UnixNano())

	inboundJSON, err := json.Marshal(xray.InboundConfig{
		Listen:   json_util.RawMessage(`"127.0.0.1"`),
		Port:     port,
		Protocol: "socks",
		Settings: json_util.RawMessage(`{"auth":"noauth","udp":false}`),
		Tag:      tag,
	})
	if err != nil {
		return nil
	}

	bridge := &outboundBridge{proc: proc, inboundTag: tag, outboundTag: outboundTag, proxyURL: fmt.Sprintf("socks5://127.0.0.1:%d", port)}
	if err := bridge.api.Init(apiPort); err != nil {
		return nil
	}
	if err := bridge.api.AddInbound(inboundJSON); err != nil {
		bridge.api.Close()
		return nil
	}
	openBridges = append(openBridges, bridge)
	cfg := proc.GetConfig()
	if err := bridge.api.ApplyRoutingConfig(withOpenBridges(proc, cfg.RouterConfig)); err != nil {
		bridge.forget()
		bridge.removeInbound()
		bridge.api.Close()
		return nil
	}
	balancerOverrides.reapply(proc, &bridge.api, cfg)
	return bridge
}

// close restores the routing the core's config holds now, which a save during the
// probe may have changed. A core restarted meanwhile never had the bridge.
func (b *outboundBridge) close() {
	defer b.api.Close()
	lock.Lock()
	defer lock.Unlock()
	b.forget()
	if XrayProcess() != b.proc {
		return
	}
	cfg := b.proc.GetConfig()
	if err := b.api.ApplyRoutingConfig(withOpenBridges(b.proc, cfg.RouterConfig)); err != nil {
		logger.Warning("restore routing after node bridge failed:", err)
	}
	balancerOverrides.reapply(b.proc, &b.api, cfg)
	b.removeInbound()
}

func (b *outboundBridge) removeInbound() {
	if err := b.api.DelInbound(b.inboundTag); err != nil {
		logger.Warning("remove temp node bridge inbound failed:", err)
	}
}

// A status envelope holds a handful of scalars; the cap keeps a hostile or
// broken node from dictating the master's allocation on every heartbeat.
const maxProbeBodyBytes = 1 << 20 // 1 MiB

// maxPanelGuidLen bounds a GUID a peer reports: panels mint 36-character UUIDs, and the
// value is copied into every inbound row and indexed columns.
const maxPanelGuidLen = 64

// probe asks a node for its status, and refuses an answer of a server that is not the node's to have. Such a
// one says nothing about the server the entry is for, so nothing is learned from it.
func (s *NodeService) probe(ctx context.Context, n *model.Node, proxyURL string, online bool) (HeartbeatPatch, error) {
	patch, err := s.askNode(ctx, n, proxyURL, online)
	if err != nil {
		return patch, err
	}
	apart, err := s.admitServer(ctx, n, model.ServerRef{Guid: patch.Guid, Instance: patch.instance}, proxyURL)
	if err != nil {
		return HeartbeatPatch{ProbedAt: patch.ProbedAt, LatencyMs: patch.LatencyMs, instance: patch.instance, LastError: err.Error()}, err
	}
	patch.apart = apart
	return patch, nil
}

func (s *NodeService) askNode(ctx context.Context, n *model.Node, proxyURL string, online bool) (HeartbeatPatch, error) {
	patch := HeartbeatPatch{ProbedAt: time.Now().Unix()}

	addr, err := netsafe.NormalizeHost(n.Address)
	if err != nil {
		patch.LastError = err.Error()
		return patch, err
	}
	scheme := n.Scheme
	if scheme != "http" && scheme != "https" {
		scheme = "https"
	}
	if n.Port <= 0 || n.Port > 65535 {
		patch.LastError = "node port must be 1-65535"
		return patch, errors.New(patch.LastError)
	}
	probeURL := &url.URL{
		Scheme: scheme,
		Host:   net.JoinHostPort(addr, strconv.Itoa(n.Port)),
		Path:   normalizeBasePath(n.BasePath) + "panel/api/server/status",
	}

	req, err := http.NewRequestWithContext(
		netsafe.ContextWithAllowPrivate(ctx, n.AllowPrivateAddress),
		http.MethodGet, probeURL.String(), nil)
	if err != nil {
		patch.LastError = err.Error()
		return patch, err
	}
	if n.ApiToken == "" && n.TlsVerifyMode != "mtls" {
		patch.LastError = "the node's API token is missing or cannot be decrypted; enter it again"
		return patch, errors.New(patch.LastError)
	}
	if n.ApiToken != "" {
		token, derr := nodetoken.Decrypt(n.Id, n.ApiToken)
		if derr != nil {
			patch.LastError = derr.Error()
			return patch, derr
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	mgr := runtime.GetManager()
	wantProto := mgr != nil && mgr.NodeSupportsProtobuf(n)
	if wantProto {
		req.Header.Set("Accept", wirecodec.MediaTypeProtobuf)
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if online {
		req.Header.Set(xray.NodeOnlineHeader, xray.NodeOnlineVersion)
	}

	client, err := runtime.HTTPClientForNode(n, proxyURL)
	if err != nil {
		patch.LastError = err.Error()
		return patch, err
	}

	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		// Stored, shown and sent with alerts, while the base path is what hides the node's panel.
		err = netsafe.WithoutRequestURL(err)
		patch.LastError = err.Error()
		return patch, err
	}
	defer resp.Body.Close()
	patch.LatencyMs = int(time.Since(start) / time.Millisecond)

	if resp.StatusCode != http.StatusOK {
		if wantProto {
			caps := resp.Header.Get(wirecodec.CapsHeader)
			patch.protoRejected = resp.StatusCode == http.StatusNotAcceptable ||
				resp.StatusCode == http.StatusUnsupportedMediaType ||
				(caps != "" && !slices.Contains(strings.Split(caps, ","), wirecodec.CapProtobuf))
		}
		patch.LastError = fmt.Sprintf("HTTP %d from remote panel", resp.StatusCode)
		return patch, errors.New(patch.LastError)
	}

	patch.instance = resp.Header.Get(wirecodec.InstanceHeader)

	var (
		sample             *model.NodeTelemetry
		unavailableMetrics []string
		xrayVersion        string
		xrayState          string
		xrayError          string
		panelVersion       string
		panelGuid          string
	)
	patch.SupportsOnline = resp.Header.Get(xray.NodeOnlineHeader) == xray.NodeOnlineVersion
	if wirecodec.IsProtobufMediaType(resp.Header.Get("Content-Type")) {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxProbeBodyBytes+1))
		if rerr != nil {
			patch.LastError = "decode response: " + rerr.Error()
			return patch, rerr
		}
		if len(raw) > maxProbeBodyBytes {
			err := fmt.Errorf("probe response exceeds %d bytes", maxProbeBodyBytes)
			patch.LastError = "decode response: " + err.Error()
			return patch, err
		}
		pbEnv, perr := nodepb.UnmarshalEnvelopeBounded(raw, nodepb.DefaultEnvelopeLimits)
		if perr != nil {
			patch.LastError = "decode response: " + perr.Error()
			return patch, perr
		}
		if !pbEnv.Success {
			patch.LastError = "remote returned success=false: " + common.TruncateStatusText(pbEnv.Msg)
			return patch, errors.New(patch.LastError)
		}
		pbResp := pbEnv.GetServerStatus()
		if pbResp == nil || pbResp.Status == nil {
			patch.LastError = "remote panel reported no status yet; it may still be starting up"
			return patch, errors.New(patch.LastError)
		}
		if online && patch.SupportsOnline {
			if pbResp.NodeOnline == nil {
				return patch, ErrNodePresenceReportUnavailable
			}
			patch.OnlineReportBytes = proto.Size(pbResp.NodeOnline)
			if patch.OnlineReportBytes > xray.NodeOnlineMaxReportBytes {
				return patch, ErrNodePresenceReportTooLarge
			}
			patch.Online = runtime.NodeOnlineReportFromProto(pbResp.NodeOnline)
		}
		st := pbResp.Status
		if len(st.UnavailableMetrics) > 0 {
			unavailableMetrics = append([]string(nil), st.UnavailableMetrics...)
		}
		sample = serverStatusTelemetryFromProto(st, time.Now())
		xrayVersion = st.XrayVersion
		xrayState = st.XrayState
		xrayError = st.XrayErrorMsg
		panelVersion = st.PanelVersion
		panelGuid = st.PanelGuid
	} else {
		var envelope struct {
			Online  json.RawMessage `json:"nodeOnline"`
			Success bool            `json:"success"`
			Msg     string          `json:"msg"`
			Obj     *struct {
				nodeStatusMetrics
				Xray struct {
					Version  string `json:"version"`
					State    string `json:"state"`
					ErrorMsg string `json:"errorMsg"`
				} `json:"xray"`
				PanelVersion string `json:"panelVersion"`
				PanelGuid    string `json:"panelGuid"`
			} `json:"obj"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxProbeBodyBytes)).Decode(&envelope); err != nil {
			patch.LastError = "decode response: " + err.Error()
			return patch, err
		}
		if !envelope.Success {
			patch.LastError = "remote returned success=false: " + common.TruncateStatusText(envelope.Msg)
			return patch, errors.New(patch.LastError)
		}
		// A panel that has not sampled its status yet answers success with a null
		// obj; saying so beats "success=false: " with nothing after the colon.
		if envelope.Obj == nil {
			patch.LastError = "remote panel reported no status yet; it may still be starting up"
			return patch, errors.New(patch.LastError)
		}
		o := envelope.Obj
		if online && patch.SupportsOnline {
			patch.OnlineReportBytes = len(envelope.Online)
			if patch.OnlineReportBytes > xray.NodeOnlineMaxReportBytes {
				return patch, ErrNodePresenceReportTooLarge
			}
			if len(envelope.Online) != 0 {
				var report *xray.NodeOnlineReport
				if err := json.Unmarshal(envelope.Online, &report); err != nil {
					return patch, ErrNodePresenceReportMalformed
				}
				patch.Online = report
			}
			if patch.Online == nil {
				return patch, ErrNodePresenceReportUnavailable
			}
		}
		unavailableMetrics = o.UnavailableMetrics
		sample = o.telemetry(time.Now())
		xrayVersion = o.Xray.Version
		xrayState = o.Xray.State
		xrayError = o.Xray.ErrorMsg
		panelVersion = o.PanelVersion
		panelGuid = o.PanelGuid
	}
	patch.UnavailableMetrics = unavailableMetrics
	patch.Telemetry = sample
	if sample.CpuPct != nil {
		patch.CpuPct = *sample.CpuPct
	}
	if sample.MemTotalBytes != nil && sample.MemUsedBytes != nil {
		patch.MemPct = float64(*sample.MemUsedBytes) * 100 / float64(*sample.MemTotalBytes)
	}
	patch.XrayVersion = xrayVersion
	patch.XrayState = xrayState
	patch.XrayError = common.TruncateStatusText(xrayError)
	patch.PanelVersion = panelVersion
	if len(panelGuid) > maxPanelGuidLen {
		patch.LastError = fmt.Sprintf("remote panel reported a %d-byte panelGuid", len(panelGuid))
		return patch, errors.New(patch.LastError)
	}
	patch.Guid = panelGuid
	if sample.UptimeSecs != nil {
		patch.UptimeSecs = *sample.UptimeSecs
	}
	for _, metric := range []struct {
		key             string
		value, measured *uint64
	}{{"netUp", &patch.NetUp, sample.NetUp}, {"netDown", &patch.NetDown, sample.NetDown}} {
		if metric.measured != nil {
			*metric.value = *metric.measured
		} else if !slices.Contains(patch.UnavailableMetrics, metric.key) {
			patch.UnavailableMetrics = append(patch.UnavailableMetrics, metric.key)
		}
	}
	patch.capsHeader = resp.Header.Get(wirecodec.CapsHeader)
	patch.configLimitHeader = resp.Header.Get(wirecodec.ConfigLimitHeader)
	patch.capsObserved = true
	return patch, nil
}

type ProbeResultUI struct {
	Status             string   `json:"status" example:"online"`
	LatencyMs          int      `json:"latencyMs" example:"42"`
	XrayVersion        string   `json:"xrayVersion" example:"25.10.31"`
	PanelVersion       string   `json:"panelVersion" example:"v3.x.x"`
	CpuPct             float64  `json:"cpuPct" example:"12.5"`
	MemPct             float64  `json:"memPct" example:"45.2"`
	UptimeSecs         uint64   `json:"uptimeSecs" example:"86400"`
	UnavailableMetrics []string `json:"unavailableMetrics,omitempty"`
	Error              string   `json:"error"`
	// XrayState/XrayError are populated on successful probes even when the node's
	// Xray core is not healthy. The UI uses them for a distinct "panel ok, xray failed" indicator.
	XrayState string `json:"xrayState"`
	XrayError string `json:"xrayError"`
}

func (p HeartbeatPatch) ToUI(ok bool) ProbeResultUI {
	r := ProbeResultUI{
		LatencyMs:          p.LatencyMs,
		XrayVersion:        p.XrayVersion,
		PanelVersion:       p.PanelVersion,
		CpuPct:             p.CpuPct,
		MemPct:             p.MemPct,
		UptimeSecs:         p.UptimeSecs,
		UnavailableMetrics: p.UnavailableMetrics,
		Error:              FriendlyProbeError(p.LastError),
		XrayState:          p.XrayState,
		XrayError:          p.XrayError,
	}
	if ok {
		r.Status = "online"
	} else {
		r.Status = "offline"
	}
	return r
}

func FriendlyProbeError(msg string) string {
	if strings.Contains(msg, "server gave HTTP response to HTTPS client") {
		return "the server speaks HTTP, not HTTPS; set the node scheme to http"
	}
	return msg
}
