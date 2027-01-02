package sub

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"net"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/goccy/go-json"
	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/maskcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/util/random"
	"github.com/mhsanaei/3x-ui/v3/internal/util/streamcompat"
	wgutil "github.com/mhsanaei/3x-ui/v3/internal/util/wireguard"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// salamanderWarningSeen maps an inbound id to a digest of the setting names
// last warned about: a node picks the names, so the entry must stay fixed-size.
var salamanderWarningSeen sync.Map

// SubService provides business logic for generating subscription links and managing subscription data.
type SubService struct {
	address                 string
	configuredPublicHost    string
	remarkTemplate          string
	datepicker              string
	wireguardDevice         string
	wireguardDeviceSelected bool
	// subscriptionBody is true only when rendering the actual subscription
	// content a client app imports (raw /sub fetch, /json, /clash). The remark
	// template's per-client info is emitted there (on the first link); every
	// other context — the sub info page, the panel's link/QR displays — renders
	// the name-only template, like Remnawave.
	subscriptionBody bool
	// omitServerDescription drops the ?serverDescription= tail, which only Happ
	// and INCY read; other clients show it in the node name (#7105).
	omitServerDescription bool
	// ss2022Base64Userinfo emits a Shadowsocks 2022 userinfo as base64url: Shadowrocket
	// takes the percent-escapes of the SIP022 form literally (#7146).
	ss2022Base64Userinfo bool
	// usageShown emits info once per subscription identity, including twins.
	// PrepareForRequest resets this per-request state.
	usageShown                     map[string]bool
	showIdentityOnAllLinks         bool
	subInfoNodeEnable              bool
	subCalendarExpireInclusive     bool
	calendarExpireLocation         *time.Location
	subExpiredTemplate             string
	subTrafficDepletedTemplate     string
	subPlaceholderEnable           bool
	subPlaceholderExpiredTemplate  string
	subPlaceholderDepletedTemplate string
	subPlaceholderDisabledTemplate string
	inboundService                 service.InboundService
	settingService                 service.SettingService
	// nodesByID is populated per request from the Node table so
	// resolveInboundAddress can return the node's address for any
	// inbound whose NodeID is set. Keeps the per-link host derivation
	// O(1) instead of O(N) DB hits.
	nodesByID map[int]*model.Node
	// statsByEmail maps a client email to its traffic row across ALL inbounds
	// loaded for the request. client_traffics.email is globally unique, so this
	// lets statsForClient resolve usage for a client even on an inbound that
	// doesn't own its row (multi-inbound subscriptions). Filled in
	// getInboundsBySubId; reset per request in PrepareForRequest.
	statsByEmail map[string]xray.ClientTraffic
	// clientsByInbound caches clients resolved for this request keyed by
	// inbound id then email, so the per-protocol link generators look a client
	// up without re-parsing the inbound's settings JSON per link.
	// fullyPrimedInbounds marks inbounds whose complete client list is cached
	// (a miss there is authoritative). Reset per request in PrepareForRequest.
	clientsByInbound    map[int]map[string]model.Client
	fullyPrimedInbounds map[int]bool
	// settingsByInbound caches each inbound's settings decoded once per request
	// with the clients array left out; generators read only inbound-level
	// fields (encryption, method, version, …) from it.
	settingsByInbound map[int]map[string]any
	// socketFronts maps a host and a unix-socket dest named by a settings.fallbacks to the
	// lowest-id inbound of that host naming it. Filled by socketFront; reset per request.
	socketFronts map[socketFrontKey]*model.Inbound
	// rendered is what this request has put into its response so far.
	rendered renderBudget
	// settingsCache is shared by this service's requests (ForRequest copies the pointer); only
	// subscription bodies read through it, never panel link rendering.
	settingsCache   *inboundSettingsCache
	hostsByInbound  map[int][]*model.Host
	hostsLoaded     map[int]bool
	hostGroupOrders map[string]hostEntryOrder
	hostsFirst      bool
	sharedGroupSni  map[string]string
	// clientGroupIDsByName and hostGroupsByClientGroup are loaded once per request;
	// membership itself stays on clients.group_name.
	clientGroupIDsByName    map[string]int
	hostGroupsByClientGroup map[int]map[string]struct{}
	clientGroupIndexLoaded  bool
	// boundHosts (nil for a deleted one) and deletedHostInbound hold the host rows client rules name.
	boundHosts         map[int]*model.Host
	deletedHostInbound map[int]int
	// hostRulesErr is a failed read of the rules that choose a client's hosts: the request fails on it.
	hostRulesErr error
	// tuicByInbound and amneziaWGServerByInbound are the typed equivalents of
	// settingsByInbound: one decode per request, not one per link of a subId.
	tuicByInbound            map[int]*tuicLinkInstance
	amneziaWGServerByInbound map[int]*amneziawg.ServerSettings
	// linkRemarks maps a remark-less link (mtproto) to its remark; only the sub page
	// sets it, so the Configs tab can name the row.
	linkRemarks      map[string]string
	fetchObservation *subscriptionFetchObservation
	// linkFilter narrows the configs a sub page lists (nil lists all);
	// omittedOwners keeps the emails of the configs that page leaves out.
	linkFilter     *subLinkFilter
	omittedOwners  []string
	advertisedHost string
	// ctx is non-nil only on request-local copies that carry a cancellable deadline.
	ctx context.Context
	// strictDownload rejects partial output when the shared render budget is exhausted.
	strictDownload bool
}

// tuicLinkInstance indexes a decoded TUIC inbound's clients by email
// (first occurrence wins, matching the settings-JSON scan it replaces).
type tuicLinkInstance struct {
	tuic.Instance
	byEmail map[string]*tuic.TuicClientSettings
}

// NewSubService creates a new subscription service with the given configuration.
func NewSubService(remarkTemplate string) *SubService {
	return &SubService{
		remarkTemplate: remarkTemplate,
	}
}

// enableSettingsCache gives the subscription server's service its inbound settings cache, purged
// on every panel mutation; release unhooks it when the server stops.
func (s *SubService) enableSettingsCache() (release func()) {
	s.settingsCache = newInboundSettingsCache(settingsCacheTTL)
	return service.RegisterSubDataInvalidator(s.settingsCache.purgeAll)
}

// ForRequest returns a shallow copy with request-scoped state populated.
// Subscription controllers share one base SubService, so request-specific
// fields such as address and nodesByID must live on a per-request copy.
func (s *SubService) ForRequest(host string) *SubService {
	req := *s
	_ = req.prepareForRequest(host)
	return &req
}

// ForRequestContext is ForRequest with a cancellable DB context and optional strict download budget.
func (s *SubService) ForRequestContext(ctx context.Context, host string, strictDownload bool) (*SubService, error) {
	req := *s
	req.ctx = ctx
	req.strictDownload = strictDownload
	if err := req.prepareForRequest(host); err != nil {
		return nil, err
	}
	return &req, nil
}

func (s *SubService) db() *gorm.DB {
	db := database.GetDB()
	if db == nil || s.ctx == nil {
		return db
	}
	return db.WithContext(s.ctx)
}

func (s *SubService) contextErr() error {
	if s.ctx == nil {
		return nil
	}
	return s.ctx.Err()
}

func (s *SubService) strictBudgetError() error {
	if s.strictDownload && s.rendered.spent() {
		return ErrSubscriptionPayloadTooLarge
	}
	return nil
}

func (s *SubService) requestErr() error {
	if err := s.contextErr(); err != nil {
		return err
	}
	if s.hostRulesErr != nil {
		return s.hostRulesErr
	}
	return s.strictBudgetError()
}

// ForWireguardDevice selects one device without changing the shared service.
// Empty and primary retain the existing subscription identity.
func (s *SubService) ForWireguardDevice(id string) *SubService {
	req := *s
	req.wireguardDevice = id
	return &req
}

// withAdvertisedHost pins the fallback host to an explicit public origin without mutating s.
func (s *SubService) withAdvertisedHost(host string) *SubService {
	if host == "" {
		return s
	}
	req := *s
	req.advertisedHost = host
	return &req
}

// PrepareForRequest sets per-request state (host + nodes map) on this
// SubService instance. HTTP handlers should call ForRequest instead so the
// controller's shared base service is never mutated by concurrent requests.
func (s *SubService) PrepareForRequest(host string) {
	_ = s.prepareForRequest(host)
}

func (s *SubService) prepareForRequest(host string) error {
	if err := s.contextErr(); err != nil {
		return err
	}
	var settings service.SubscriptionRenderSettings
	var err error
	if s.ctx != nil {
		if s.strictDownload {
			settings, err = s.settingService.GetSubscriptionRenderSettingsForDownload(s.ctx)
		} else {
			settings, err = s.settingService.GetSubscriptionRenderSettingsWithContext(s.ctx)
		}
		if err != nil {
			return err
		}
	} else {
		settings = s.settingService.GetSubscriptionRenderSettings()
	}
	s.configuredPublicHost = settings.PublicHost
	if s.advertisedHost != "" && isRoutableHost(s.advertisedHost) {
		s.configuredPublicHost = s.advertisedHost
		host = s.advertisedHost
	}
	if !isRoutableHost(host) {
		if s.configuredPublicHost != "" {
			host = s.configuredPublicHost
		} else if isLoopbackHost(host) {
			host = "localhost"
		}
	}
	s.address = host
	s.usageShown = map[string]bool{}
	s.statsByEmail = map[string]xray.ClientTraffic{}
	s.clientsByInbound = map[int]map[string]model.Client{}
	s.fullyPrimedInbounds = map[int]bool{}
	s.settingsByInbound = map[int]map[string]any{}
	s.socketFronts = nil
	s.tuicByInbound = map[int]*tuicLinkInstance{}
	s.amneziaWGServerByInbound = map[int]*amneziawg.ServerSettings{}
	s.hostsByInbound = nil
	s.hostsLoaded = nil
	s.hostGroupOrders = nil
	s.sharedGroupSni = nil
	s.clientGroupIDsByName = nil
	s.hostGroupsByClientGroup = nil
	s.clientGroupIndexLoaded = false
	s.boundHosts = nil
	s.deletedHostInbound = nil
	s.hostRulesErr = nil
	s.rendered = 0
	s.linkFilter = nil
	s.omittedOwners = nil
	s.wireguardDeviceSelected = false
	s.hostsFirst = settings.HostSortMode == "hosts-first"
	if err := s.loadNodes(); err != nil {
		return err
	}
	s.loadRemarkSettings(settings)
	s.subCalendarExpireInclusive = settings.CalendarExpireInclusive
	s.calendarExpireLocation = settings.CalendarExpireLocation
	return s.contextErr()
}

// primeLinkClients caches clients (first occurrence per email, matching the
// old settings-JSON iteration order) so clientForLink resolves them without a
// parse. complete marks the inbound's whole client list as cached.
func (s *SubService) primeLinkClients(inboundId int, clients []model.Client, complete bool) {
	if inboundId <= 0 {
		return
	}
	if s.clientsByInbound == nil {
		s.clientsByInbound = map[int]map[string]model.Client{}
	}
	m := s.clientsByInbound[inboundId]
	if m == nil {
		m = make(map[string]model.Client, len(clients))
		s.clientsByInbound[inboundId] = m
	}
	for _, c := range clients {
		if _, exists := m[c.Email]; !exists {
			m[c.Email] = c
		}
	}
	if complete {
		if s.fullyPrimedInbounds == nil {
			s.fullyPrimedInbounds = map[int]bool{}
		}
		s.fullyPrimedInbounds[inboundId] = true
	}
}

// clientForLink resolves one client of an inbound by email for link
// generation: from the per-request cache when primed, otherwise via
// clientsForLinkExport (clients-table UUID identity with settings-JSON
// fallback for share-link protocols; settings JSON for WireGuard/AmneziaWG
// tunnel fields) and caches the list.
func (s *SubService) clientForLink(inbound *model.Inbound, email string) (model.Client, bool) {
	if m, ok := s.clientsByInbound[inbound.Id]; ok {
		if c, hit := m[email]; hit {
			return c, true
		}
		if s.fullyPrimedInbounds[inbound.Id] {
			return model.Client{}, false
		}
	}
	clients, err := s.clientsForLinkExport(inbound)
	if err != nil {
		return model.Client{}, false
	}
	s.primeLinkClients(inbound.Id, clients, true)
	for i := range clients {
		if clients[i].Email == email {
			return clients[i], true
		}
	}
	return model.Client{}, false
}

// clientsForLinkExport prefers the clients table, which is what Xray runs (#6436), and falls back to
// the settings (#6458). A WireGuard or AmneziaWG peer keeps the tunnel fields its own inbound holds.
func (s *SubService) clientsForLinkExport(inbound *model.Inbound) ([]model.Client, error) {
	recorded, err := s.recordedClients(inbound)
	if err != nil {
		return nil, err
	}
	tunnel := inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG
	if len(recorded) > 0 && !tunnel {
		return recorded, nil
	}
	clients, err := s.inboundService.GetClients(inbound)
	if err != nil || len(recorded) == 0 {
		return clients, err
	}
	byEmail := make(map[string]model.Client, len(recorded))
	for _, client := range recorded {
		byEmail[strings.ToLower(client.Email)] = client
	}
	for i, peer := range clients {
		if client, ok := byEmail[strings.ToLower(peer.Email)]; ok {
			clients[i] = withTunnelIdentity(client, peer)
		}
	}
	return clients, nil
}

// recordedClients lists the clients the tables link to an inbound, none when they cannot be read.
func (s *SubService) recordedClients(inbound *model.Inbound) ([]model.Client, error) {
	if s.db() != nil {
		var clients []model.Client
		var err error
		if s.ctx != nil {
			clients, err = s.inboundService.ListClientsForInboundWithContext(s.ctx, inbound.Id)
		} else {
			clients, err = s.inboundService.ListClientsForInbound(inbound.Id)
		}
		if err == nil && len(clients) > 0 {
			return clients, nil
		}
		if s.contextErr() != nil {
			return nil, s.contextErr()
		}
	}
	return nil, nil
}

// linkSettings returns the inbound's settings decoded once per request with
// the clients array left out — the link generators read only inbound-level
// fields from it and resolve clients via clientForLink. The shallow
// RawMessage pass skips materializing a huge clients array entirely.
func (s *SubService) linkSettings(inbound *model.Inbound) map[string]any {
	if inbound.Id > 0 {
		if cached, ok := s.settingsByInbound[inbound.Id]; ok {
			return cached
		}
	}
	shallow := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(inbound.Settings), &shallow)
	out := make(map[string]any, len(shallow))
	for key, raw := range shallow {
		if key == "clients" {
			continue
		}
		var value any
		_ = json.Unmarshal(raw, &value)
		out[key] = value
	}
	if inbound.Id > 0 {
		if s.settingsByInbound == nil {
			s.settingsByInbound = map[int]map[string]any{}
		}
		s.settingsByInbound[inbound.Id] = out
	}
	return out
}

// tuicInstanceForLink returns the inbound's tuic.Instance decoded once per
// request, or nil when the settings do not decode.
func (s *SubService) tuicInstanceForLink(inbound *model.Inbound) *tuicLinkInstance {
	if inbound.Id > 0 {
		if cached, ok := s.tuicByInbound[inbound.Id]; ok {
			return cached
		}
	}
	var out *tuicLinkInstance
	if inst, ok := tuic.InstanceFromInbound(inbound); ok {
		out = &tuicLinkInstance{Instance: inst, byEmail: make(map[string]*tuic.TuicClientSettings, len(inst.Clients))}
		for i := range out.Clients {
			if _, exists := out.byEmail[out.Clients[i].Email]; !exists {
				out.byEmail[out.Clients[i].Email] = &out.Clients[i]
			}
		}
	}
	if inbound.Id > 0 {
		if s.tuicByInbound == nil {
			s.tuicByInbound = map[int]*tuicLinkInstance{}
		}
		s.tuicByInbound[inbound.Id] = out
	}
	return out
}

// amneziaWGServerForLink returns the inbound's AmneziaWG server block decoded once
// per request without its clients (those resolve via clientForLink), or nil.
func (s *SubService) amneziaWGServerForLink(inbound *model.Inbound) *amneziawg.ServerSettings {
	if inbound.Id > 0 {
		if cached, ok := s.amneziaWGServerByInbound[inbound.Id]; ok {
			return cached
		}
	}
	var parsed struct {
		Server *amneziawg.ServerSettings `json:"server"`
	}
	if err := json.Unmarshal([]byte(inbound.Settings), &parsed); err != nil {
		parsed.Server = nil
	}
	if inbound.Id > 0 {
		if s.amneziaWGServerByInbound == nil {
			s.amneziaWGServerByInbound = map[int]*amneziawg.ServerSettings{}
		}
		s.amneziaWGServerByInbound[inbound.Id] = parsed.Server
	}
	return parsed.Server
}

// loadRemarkSettings keeps the base remark fallbacks when settings are empty or unreadable.
func (s *SubService) loadRemarkSettings(settings service.SubscriptionRenderSettings) {
	if s.datepicker == "" {
		s.datepicker = "gregorian"
	}
	if s.subExpiredTemplate == "" {
		s.subExpiredTemplate = service.DefaultSubExpiredTemplate
	}
	if s.subTrafficDepletedTemplate == "" {
		s.subTrafficDepletedTemplate = service.DefaultSubTrafficDepletedTemplate
	}
	if settings.Datepicker != "" {
		s.datepicker = settings.Datepicker
	}
	if settings.ShowIdentityOnAllLinks {
		s.showIdentityOnAllLinks = true
	}
	if settings.InfoNodeEnabled {
		s.subInfoNodeEnable = true
	}
	if settings.ExpiredTemplate != "" {
		s.subExpiredTemplate = settings.ExpiredTemplate
	}
	if settings.TrafficDepletedTemplate != "" {
		s.subTrafficDepletedTemplate = settings.TrafficDepletedTemplate
	}
	if s.subPlaceholderExpiredTemplate == "" {
		s.subPlaceholderExpiredTemplate = service.DefaultSubPlaceholderExpiredTemplate
	}
	if s.subPlaceholderDepletedTemplate == "" {
		s.subPlaceholderDepletedTemplate = service.DefaultSubPlaceholderDepletedTemplate
	}
	if s.subPlaceholderDisabledTemplate == "" {
		s.subPlaceholderDisabledTemplate = service.DefaultSubPlaceholderDisabledTemplate
	}
	if settings.PlaceholderEnabled {
		s.subPlaceholderEnable = true
	}
	if settings.PlaceholderExpiredTemplate != "" {
		s.subPlaceholderExpiredTemplate = settings.PlaceholderExpiredTemplate
	}
	if settings.PlaceholderDepletedTemplate != "" {
		s.subPlaceholderDepletedTemplate = settings.PlaceholderDepletedTemplate
	}
	if settings.PlaceholderDisabledTemplate != "" {
		s.subPlaceholderDisabledTemplate = settings.PlaceholderDisabledTemplate
	}
}

func isRoutableHost(host string) bool {
	if host == "" {
		return false
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return !ip.IsLoopback() && !ip.IsUnspecified()
	}
	return true
}

func isLoopbackHost(host string) bool {
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// listenIsInternalOnly reports whether a bind address is reachable only from
// the same host — a loopback IP or a unix-domain socket. Such an inbound can't
// be dialed directly by a remote client, so when it is the child side of a
// fallback its share link must be projected through the master. A public or
// wildcard listen (""/0.0.0.0/::) is reachable on its own port and advertises
// itself.
func listenIsInternalOnly(listen string) bool {
	if listen == "" {
		return false
	}
	if listen[0] == '@' || listen[0] == '/' {
		return true
	}
	return isLoopbackHost(listen)
}

// matchingClients selects normalized subId members (email-deduped, #5134).
// WG/AWG copy this inbound's settings tunnel identity first so shared wg_* columns cannot leak (#6641).
func (s *SubService) matchingClients(inbound *model.Inbound, subId string) []model.Client {
	var observe func(model.Client, service.SubscriptionFetchIdentity)
	if s.fetchObservation != nil {
		observe = func(client model.Client, identity service.SubscriptionFetchIdentity) {
			if inbound.Protocol == model.WireGuard && s.wireguardDevice != "" && s.wireguardDevice != "primary" {
				if _, err := selectWireguardDevice(client, s.wireguardDevice); err != nil {
					return
				}
			}
			s.fetchObservation.add(identity)
		}
	}
	var clients []model.Client
	var err error
	if s.ctx != nil {
		clients, err = s.inboundService.GetClientsBySubIdWithContext(s.ctx, inbound.Id, subId, observe)
	} else {
		clients, err = s.inboundService.GetClientsBySubId(inbound.Id, subId, observe)
	}
	if err != nil {
		logger.Error("SubService - GetClientsBySubId: Unable to get clients from inbound")
		return nil
	}
	var out []model.Client
	seen := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		key := strings.ToLower(client.Email)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, client)
	}
	if len(out) > 0 && (inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG) {
		overlaid, settingsErr := s.overlayInboundTunnelIdentity(inbound, out)
		if settingsErr != nil {
			logger.Errorf("SubService - matchingClients: inbound %d tunnel settings: %v", inbound.Id, settingsErr)
			return nil
		}
		out = overlaid
	}
	s.primeLinkClients(inbound.Id, out, false)
	return out
}

// countHiddenClients adds an excludeFromSub inbound's clients to the usage set:
// the inbound still serves them, so only its links leave the subscription.
func countHiddenClients(clients []model.Client, seenEmails map[string]struct{}) (anyEnabled bool) {
	for _, client := range clients {
		seenEmails[client.Email] = struct{}{}
		if client.Enable {
			anyEnabled = true
		}
	}
	return anyEnabled
}

// subLinkFilter optionally restricts which inbounds and external links are emitted
// on a subscription page while keeping omitted clients in usage, summary, and online state.
type subLinkFilter struct {
	allowInbound  func(*model.Inbound) bool
	allowExternal bool
}

func (f *subLinkFilter) allowsInbound(inbound *model.Inbound) bool {
	return f == nil || f.allowInbound == nil || f.allowInbound(inbound)
}

func (f *subLinkFilter) allowsExternal() bool {
	return f == nil || f.allowExternal
}

func handImportLinkFilter() *subLinkFilter {
	return &subLinkFilter{
		allowInbound: func(inbound *model.Inbound) bool {
			return importedByHand(inbound.Protocol)
		},
		allowExternal: false,
	}
}

// importedByHand names the protocols whose configs people usually import by hand:
// Telegram takes the MTProto link, WireGuard apps and routers take the .conf.
func importedByHand(protocol model.Protocol) bool {
	return protocol == model.MTProto || protocol == model.WireGuard || protocol == model.AmneziaWG
}

// omitOwner records, once, the owner of a config the page leaves out.
func (s *SubService) omitOwner(email string) {
	if !slices.Contains(s.omittedOwners, email) {
		s.omittedOwners = append(s.omittedOwners, email)
	}
}

// omitInboundClients keeps a filtered inbound's clients in usage/summary/online state
// without emitting any config links for it.
func (s *SubService) omitInboundClients(clients []model.Client, seenEmails map[string]struct{}, hasEnabled *bool, result *[]string) {
	if countHiddenClients(clients, seenEmails) {
		*hasEnabled = true
	}
	for _, client := range clients {
		s.omitOwner(client.Email)
	}
	if *result == nil {
		*result = []string{}
	}
}

// overlayInboundTunnelIdentity copies per-inbound tunnel fields from settings.
// An unmatched peer is dropped, malformed settings yield nothing, and empty optional secrets replace shared values (#6641).
func (s *SubService) overlayInboundTunnelIdentity(inbound *model.Inbound, clients []model.Client) ([]model.Client, error) {
	embedded, err := s.inboundService.GetClients(inbound)
	if err != nil {
		return nil, err
	}
	byEmail := make(map[string]model.Client, len(embedded))
	for i := range embedded {
		key := strings.ToLower(embedded[i].Email)
		if key == "" {
			continue
		}
		if _, exists := byEmail[key]; exists {
			continue
		}
		byEmail[key] = embedded[i]
	}
	out := make([]model.Client, 0, len(clients))
	for _, client := range clients {
		peer, ok := byEmail[strings.ToLower(client.Email)]
		if !ok {
			continue
		}
		out = append(out, withTunnelIdentity(client, peer))
	}
	return out, nil
}

// withTunnelIdentity gives a client the tunnel fields of the peer one inbound holds for it, the empty
// ones included: the record mirrors whichever tunnel was saved last.
func withTunnelIdentity(client, peer model.Client) model.Client {
	client.PrivateKey = peer.PrivateKey
	client.PublicKey = peer.PublicKey
	client.PreSharedKey = peer.PreSharedKey
	client.WireguardDevices = peer.WireguardDevices
	client.AllowedIPs = append([]string(nil), peer.AllowedIPs...)
	client.KeepAlive = nil
	if peer.KeepAlive != nil {
		keepalive := *peer.KeepAlive
		client.KeepAlive = &keepalive
	}
	return client
}

// GetSubs retrieves subscription links for a given subscription ID and host.
func (s *SubService) GetSubs(subId string, host string) ([]string, []string, int64, xray.ClientTraffic, error) {
	return s.ForRequest(host).getSubs(subId)
}

type infoNodeMode int

const (
	infoNodeNone infoNodeMode = iota
	infoNodeActive
	infoNodeExpired
	infoNodeDepleted
)

func (s *SubService) resolveInfoNodeRemark(subId string, uniqueEmails []string, traffic xray.ClientTraffic, hasEntries bool) (infoNodeMode, string) {
	if !s.subInfoNodeEnable || !s.subscriptionBody {
		return infoNodeNone, ""
	}
	nowSec := time.Now().Unix()
	isExpired := traffic.ExpiryTime > 0 && traffic.ExpiryTime/1000 <= nowSec
	isDepleted := traffic.Total > 0 && (traffic.Up+traffic.Down) >= traffic.Total

	primaryEmail := ""
	if len(uniqueEmails) > 0 {
		primaryEmail = uniqueEmails[0]
	}
	ctx := remarkContext{
		client: model.Client{Email: primaryEmail, SubID: subId},
		stats:  traffic,
	}

	if isExpired {
		tmpl := s.subExpiredTemplate
		if tmpl == "" {
			tmpl = service.DefaultSubExpiredTemplate
		}
		remark := expandRemarkVars(tmpl, ctx)
		if strings.TrimSpace(remark) == "" {
			remark = "Expired"
		}
		return infoNodeExpired, remark
	}

	if isDepleted {
		tmpl := s.subTrafficDepletedTemplate
		if tmpl == "" {
			tmpl = service.DefaultSubTrafficDepletedTemplate
		}
		remark := expandRemarkVars(tmpl, ctx)
		if strings.TrimSpace(remark) == "" {
			remark = "Traffic Depleted"
		}
		return infoNodeDepleted, remark
	}

	if hasEntries {
		tmpl := s.remarkTemplate
		if tmpl == "" {
			tmpl = service.DefaultRemarkTemplate
		}
		remark := expandRemarkVars(tmpl, ctx)
		if strings.TrimSpace(remark) != "" {
			return infoNodeActive, remark
		}
	}

	return infoNodeNone, ""
}

type placeholderMode int

const (
	placeholderNone placeholderMode = iota
	placeholderExpired
	placeholderDepleted
	placeholderDisabled
)

// placeholderRemark names the account state that blocked the subscription and
// the message shown in place of its configs.
func (s *SubService) placeholderRemark(subId string, uniqueEmails []string, traffic xray.ClientTraffic) (placeholderMode, string) {
	if !s.subPlaceholderEnable {
		return placeholderNone, ""
	}
	nowSec := time.Now().Unix()
	isExpired := traffic.ExpiryTime > 0 && traffic.ExpiryTime/1000 <= nowSec
	isDepleted := traffic.Total > 0 && (traffic.Up+traffic.Down) >= traffic.Total

	primaryEmail := ""
	if len(uniqueEmails) > 0 {
		primaryEmail = uniqueEmails[0]
	}
	ctx := remarkContext{
		client: model.Client{Email: primaryEmail, SubID: subId},
		stats:  traffic,
	}

	switch {
	case isExpired:
		return placeholderExpired, placeholderTemplateRemark(s.subPlaceholderExpiredTemplate, service.DefaultSubPlaceholderExpiredTemplate, "Subscription expired", ctx)
	case isDepleted:
		return placeholderDepleted, placeholderTemplateRemark(s.subPlaceholderDepletedTemplate, service.DefaultSubPlaceholderDepletedTemplate, "Traffic depleted", ctx)
	case !traffic.Enable:
		return placeholderDisabled, placeholderTemplateRemark(s.subPlaceholderDisabledTemplate, service.DefaultSubPlaceholderDisabledTemplate, "Subscription disabled", ctx)
	}
	return placeholderNone, ""
}

func placeholderTemplateRemark(tmpl, fallback, empty string, ctx remarkContext) string {
	if tmpl == "" {
		tmpl = fallback
	}
	remark := strings.TrimSpace(expandRemarkVars(tmpl, ctx))
	if remark == "" {
		return empty
	}
	return remark
}

func (s *SubService) resolvePlaceholderRemark(subId string, uniqueEmails []string, traffic xray.ClientTraffic) (placeholderMode, string) {
	if !s.subscriptionBody {
		return placeholderNone, ""
	}
	return s.placeholderRemark(subId, uniqueEmails, traffic)
}

func (s *SubService) getSubs(subId string) ([]string, []string, int64, xray.ClientTraffic, error) {
	var result []string
	var ordered []orderedSubEntry[func() string]
	var emails []string
	var traffic xray.ClientTraffic
	var hasEnabledClient bool
	inbounds, err := s.getInboundsBySubId(subId)
	if err != nil {
		return nil, nil, 0, traffic, err
	}
	if err := s.requestErr(); err != nil {
		return nil, nil, 0, traffic, err
	}
	externalLinks, err := s.getClientExternalLinksBySubId(subId)
	if err != nil {
		return nil, nil, 0, traffic, err
	}
	if err := s.requestErr(); err != nil {
		return nil, nil, 0, traffic, err
	}
	virtualEmails, virtualEnabled, err := s.virtualSubscriptionClients(subId)
	if err != nil {
		return nil, nil, 0, traffic, err
	}

	if len(inbounds) == 0 && len(externalLinks) == 0 && len(virtualEmails) == 0 {
		return nil, nil, 0, traffic, nil
	}

	seenEmails := make(map[string]struct{})
	for _, email := range virtualEmails {
		seenEmails[email] = struct{}{}
		s.omitOwner(email)
	}
	if virtualEnabled {
		hasEnabledClient = true
	}
	for _, inbound := range inbounds {
		if err := s.requestErr(); err != nil {
			return nil, nil, 0, traffic, err
		}
		clients := s.matchingWireguardDeviceClients(inbound, subId)
		if err := s.requestErr(); err != nil {
			return nil, nil, 0, traffic, err
		}
		if len(clients) == 0 {
			continue
		}
		if inbound.ExcludeFromSub {
			if countHiddenClients(clients, seenEmails) {
				hasEnabledClient = true
			}
			continue
		}
		if !s.linkFilter.allowsInbound(inbound) {
			s.omitInboundClients(clients, seenEmails, &hasEnabledClient, &result)
			continue
		}
		s.projectThroughFallbackMaster(inbound)
		if err := s.requestErr(); err != nil {
			return nil, nil, 0, traffic, err
		}
		// Host overrides apply AFTER fallback projection so a host's
		// address/TLS wins over the projected master stream.
		var hostEps []map[string]any
		var hostsClosed bool
		if !s.hostsFirst {
			hostEps, hostsClosed = s.hostEndpoints(inbound, "raw")
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
		}
		for _, client := range clients {
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
			if client.Enable {
				hasEnabledClient = true
			}
			if hostsClosed || s.rendered.spent() {
				seenEmails[client.Email] = struct{}{}
				continue
			}
			var link string
			if s.hostsFirst {
				variants, closed := s.selectHostVariants(inbound, client, "raw")
				if err := s.requestErr(); err != nil {
					return nil, nil, 0, traffic, err
				}
				if closed {
					seenEmails[client.Email] = struct{}{}
					continue
				}
				for _, variant := range variants {
					render := func() string {
						if variant.host != nil {
							return s.linkFromHosts(inbound, client, variant.endpoint(s, inbound))
						}
						return s.GetLink(inbound, client.Email)
					}
					ordered = append(ordered, orderedSubEntry[func() string]{variant.order, render})
				}
			} else if effectiveEps, bound := s.selectHostEndpoints(inbound, client, "raw", hostEps); bound && len(effectiveEps) == 0 {
				seenEmails[client.Email] = struct{}{}
				continue
			} else if len(effectiveEps) > 0 {
				link = s.linkFromHosts(inbound, client, effectiveEps)
				if link == "" {
					link = s.GetLink(inbound, client.Email)
				}
			} else {
				link = s.GetLink(inbound, client.Email)
			}
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
			if !s.hostsFirst && s.keepLink(link) {
				result = append(result, link)
			}
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
			emails = append(emails, client.Email)
			seenEmails[client.Email] = struct{}{}
		}
	}
	if s.hostsFirst {
		for _, render := range orderedSubValues(ordered) {
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
			if s.rendered.spent() {
				break
			}
			if link := render(); s.keepLink(link) {
				result = append(result, link)
			}
			if err := s.requestErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
		}
	}
	if err := s.validateWireguardDevice(); err != nil {
		return nil, nil, 0, traffic, err
	}
	if err := s.requestErr(); err != nil {
		return nil, nil, 0, traffic, err
	}
	for _, ext := range externalLinks {
		if ext.Enable {
			hasEnabledClient = true
		}
		if !ext.Active || !s.linkFilter.allowsExternal() {
			seenEmails[ext.Email] = struct{}{}
			if ext.Active {
				s.omitOwner(ext.Email)
			}
			if result == nil {
				result = []string{}
			}
			continue
		}
		for _, el := range expandEntryContext(s.ctx, ext) {
			if err := s.contextErr(); err != nil {
				return nil, nil, 0, traffic, err
			}
			remark := el.Name
			if remark != "" && !s.omitServerDescription {
				remark = appendHappServerDescription(remark, el.Description)
			}
			if link := applyRemarkToLink(el.Link, remark); link != "" {
				if s.strictDownload && !s.keepLink(link) {
					return nil, nil, 0, traffic, ErrSubscriptionPayloadTooLarge
				}
				result = append(result, link)
				emails = append(emails, ext.Email)
				seenEmails[ext.Email] = struct{}{}
			}
		}
		if err := s.requestErr(); err != nil {
			return nil, nil, 0, traffic, err
		}
	}
	if result == nil && len(virtualEmails) > 0 {
		result = []string{}
	}

	uniqueEmails := make([]string, 0, len(seenEmails))
	for e := range seenEmails {
		uniqueEmails = append(uniqueEmails, e)
	}
	slices.Sort(uniqueEmails)
	traffic, lastOnline := s.AggregateTrafficByEmails(uniqueEmails)
	if err := s.requestErr(); err != nil {
		return nil, nil, 0, traffic, err
	}
	traffic.Enable = hasEnabledClient

	if mode, remark := s.resolvePlaceholderRemark(subId, uniqueEmails, traffic); mode != placeholderNone {
		return []string{(statusNode{remark: remark}).link()}, emails, lastOnline, traffic, nil
	}
	if mode, remark := s.resolveInfoNodeRemark(subId, uniqueEmails, traffic, len(result) > 0); mode != infoNodeNone {
		dummyLink := (statusNode{remark: remark}).link()
		if mode == infoNodeExpired || mode == infoNodeDepleted {
			return []string{dummyLink}, emails, lastOnline, traffic, nil
		}
		result = append([]string{dummyLink}, result...)
	}

	return result, emails, lastOnline, traffic, nil
}

// inboundLinks builds the share links for every distinct client of one inbound
// the same way getSubs does — managed Host endpoints win over the plain link so
// {{HOST}} and per-host variants render — but across all clients rather than a
// single subId. Resolves clients via clientsForLinkExport so UUID-bearing
// protocols match the running Xray config (#6436) while WireGuard/AmneziaWG
// keep per-inbound tunnel identity from settings. Dedups by email (#5134).
// Backs the panel's "Export all inbound links" and matches client/QR pages.
func (s *SubService) inboundLinks(inbound *model.Inbound) []string {
	clients, err := s.clientsForLinkExport(inbound)
	if err != nil {
		return nil
	}
	s.primeLinkClients(inbound.Id, clients, true)
	s.projectThroughFallbackMaster(inbound)
	hostEps, hostsClosed := s.hostEndpoints(inbound, "raw")
	if hostsClosed {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, len(clients))
	for _, client := range clients {
		key := strings.ToLower(client.Email)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		effectiveEps, bound := s.selectHostEndpoints(inbound, client, "raw", hostEps)
		if bound && len(effectiveEps) == 0 {
			continue
		}
		var link string
		if len(effectiveEps) > 0 {
			link = s.linkFromHosts(inbound, client, effectiveEps)
			if link == "" {
				link = s.GetLink(inbound, client.Email)
			}
		} else {
			link = s.GetLink(inbound, client.Email)
		}
		out = append(out, splitLinkLines(link)...)
	}
	return out
}

// AggregateTrafficByEmails resolves traffic for every email in one
// query and folds the rows into a single ClientTraffic + lastOnline.
// xray.ClientTraffic.Email is globally unique, so a multi-inbound
// client's single row is attached to exactly one inbound — iterating
// per-inbound ClientStats would miss it on the others. Used by GetSubs,
// SubClashService.GetClash, and SubJsonService.GetJson to keep the
// sub-info header consistent across all three formats.
func (s *SubService) AggregateTrafficByEmails(emails []string) (xray.ClientTraffic, int64) {
	var agg xray.ClientTraffic
	var lastOnline int64
	if len(emails) == 0 {
		return agg, 0
	}
	db := s.db()
	var rows []xray.ClientTraffic
	if err := db.
		Model(&xray.ClientTraffic{}).
		Where("email IN ?", emails).
		Find(&rows).Error; err != nil {
		logger.Warning("SubService - AggregateTrafficByEmails: load by email:", err)
		return agg, 0
	}

	// total/expiry are configured limits owned by the clients table, not the
	// runtime traffic rows. In a multi-node setup the node snapshot can reset
	// client_traffics.total/expiry_time to 0, so fall back to the clients
	// table to keep the Subscription-Userinfo header in sync with the UI (#4645).
	limits := make(map[string]model.ClientRecord, len(emails))
	var records []model.ClientRecord
	if err := db.Model(&model.ClientRecord{}).Where("email IN ?", emails).Find(&records).Error; err != nil {
		logger.Warning("SubService - AggregateTrafficByEmails: load client limits:", err)
	} else {
		for _, r := range records {
			limits[r.Email] = r
		}
	}

	now := time.Now().UnixMilli()
	first := true
	for _, ct := range rows {
		if ct.LastOnline > lastOnline {
			lastOnline = ct.LastOnline
		}
		total, expiry, resetDay := ct.Total, ct.ExpiryTime, ct.ResetDay
		if lim, ok := limits[ct.Email]; ok {
			resetDay = lim.ResetDay
			if total == 0 {
				total = lim.TotalGB
			}
			if expiry == 0 {
				expiry = lim.ExpiryTime
			}
		}
		if expiry <= 0 {
			resetDay = 0
		}
		if first {
			agg.Up = ct.Up
			agg.Down = ct.Down
			agg.Total = total
			agg.ExpiryTime = subscriptionExpiryFromClient(now, expiry)
			agg.ResetDay = resetDay
			first = false
			continue
		}
		agg.Up += ct.Up
		agg.Down += ct.Down
		if resetDay != agg.ResetDay {
			agg.ResetDay = 0
		}
		if agg.Total == 0 || total == 0 {
			agg.Total = 0
		} else {
			agg.Total += total
		}
		normalized := subscriptionExpiryFromClient(now, expiry)
		if normalized != agg.ExpiryTime {
			agg.ExpiryTime = 0
		}
	}
	return agg, lastOnline
}

func subscriptionExpiryFromClient(nowMs, expiryTime int64) int64 {
	if expiryTime > 0 {
		return expiryTime
	}
	if expiryTime < 0 {
		return nowMs + (-expiryTime)
	}
	return 0
}

// getInboundsBySubId loads the subscriber's inbounds, hosts read per request; a blank subId
// would match every client stored without one, so it names no subscription.
func (s *SubService) getInboundsBySubId(subId string) ([]*model.Inbound, error) {
	if strings.TrimSpace(subId) == "" {
		return nil, nil
	}
	inbounds, err := s.loadInboundsBySubId(subId)
	if err != nil {
		return nil, err
	}
	if err := s.loadSubscriptionHosts(inbounds); err != nil {
		return nil, err
	}
	return inbounds, nil
}

func (s *SubService) loadInboundsBySubId(subId string) ([]*model.Inbound, error) {
	db := s.db()
	cached := s.settingsCache != nil && s.subscriptionBody
	query := db.Model(model.Inbound{}).Where(`id in (
		SELECT DISTINCT inbounds.id
		FROM inbounds
		JOIN client_inbounds ON client_inbounds.inbound_id = inbounds.id
		JOIN clients ON clients.id = client_inbounds.client_id
		WHERE
			inbounds.protocol in ('vmess','vless','trojan','shadowsocks','hysteria','wireguard','amneziawg','mtproto','tuic','masque')
			AND clients.sub_id = ? AND inbounds.enable = ?
	)`, subId, true).Order("sub_sort_index ASC").Order("id ASC")
	if cached {
		query = query.Omit("settings")
	}
	var inbounds []*model.Inbound
	if err := query.Find(&inbounds).Error; err != nil {
		if ctxErr := s.contextErr(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	if cached {
		for _, inbound := range inbounds {
			if err := s.contextErr(); err != nil {
				return nil, err
			}
			settings, err := s.subscriptionSettings(inbound)
			if err != nil {
				return nil, err
			}
			inbound.Settings = settings
		}
	}
	if err := s.indexStatsBySubId(subId); err != nil {
		return nil, err
	}
	return inbounds, nil
}

func loadInboundSettingsRow(db *gorm.DB, inboundId int) (string, error) {
	var settings string
	err := db.Model(&model.Inbound{}).Select("settings").Where("id = ?", inboundId).Row().Scan(&settings)
	return settings, err
}

// WireGuard/AmneziaWG need their peers, and TUIC link generation reads embedded clients.
// Other protocols can share cached settings without the clients array.
func (s *SubService) subscriptionSettings(inbound *model.Inbound) (string, error) {
	uncached := inbound.Protocol == model.WireGuard || inbound.Protocol == model.AmneziaWG || inbound.Protocol == model.TUIC
	if s.ctx == nil {
		load := func() (string, error) { return loadInboundSettingsRow(database.GetDB(), inbound.Id) }
		if uncached {
			return load()
		}
		return s.settingsCache.settingsFor(inbound.Id, load)
	}
	loadCtx := func(ctx context.Context) (string, error) {
		settings, err := loadInboundSettingsRow(database.GetDB().WithContext(ctx), inbound.Id)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return settings, nil
	}
	if uncached {
		return loadCtx(s.ctx)
	}
	return s.settingsCache.settingsForContext(s.ctx, inbound.Id, loadCtx)
}

// indexStatsBySubId loads the traffic rows for just this subscriber's clients
// into statsByEmail so statsForClient can resolve a client's usage on any of
// its inbounds. It replaces preloading every matched inbound's ClientStats,
// which read the entire client_traffics table on every subscription fetch of
// a large inbound; statsForClient's per-email DB fallback covers any miss.
func (s *SubService) indexStatsBySubId(subId string) error {
	if s.statsByEmail == nil {
		s.statsByEmail = map[string]xray.ClientTraffic{}
	}
	db := s.db()
	var emails []string
	if err := db.Model(&model.ClientRecord{}).Where("sub_id = ?", subId).Pluck("email", &emails).Error; err != nil {
		logger.Error("SubService - indexStatsBySubId: load emails:", err)
		return s.contextErr()
	}
	const chunk = 400
	for lo := 0; lo < len(emails); lo += chunk {
		if err := s.contextErr(); err != nil {
			return err
		}
		hi := min(lo+chunk, len(emails))
		var rows []xray.ClientTraffic
		if err := db.Where("email IN ?", emails[lo:hi]).Find(&rows).Error; err != nil {
			logger.Error("SubService - indexStatsBySubId: load traffics:", err)
			return s.contextErr()
		}
		for _, st := range rows {
			s.statsByEmail[st.Email] = st
		}
	}
	return nil
}

// projectThroughFallbackMaster mutates the inbound in place so its
// Listen/Port/StreamSettings reflect the externally reachable master
// when applicable. Covers both fallback mechanisms:
//   - panel-tracked: an inbound_fallbacks row where child_id = inbound.Id
//   - legacy unix-socket: inbound.Listen begins with "@" and some VLESS/
//     Trojan inbound on the same host names that socket in settings.fallbacks
//
// Returns true when a projection happened; sub services call this before
// generating links so a child VLESS-WS bound to 127.0.0.1 emits the
// master's :443 + TLS state instead of its own loopback endpoint.
//
// Projection only applies to a child that is not directly reachable on its
// own listen (loopback or a unix-domain socket). An inbound on a public or
// wildcard listen is reachable on its own port, so it advertises its own
// port + security even when a stale fallback rule still names it as a child —
// otherwise its share link would leak the master's port and Reality/TLS
// settings (#4987).
func (s *SubService) projectThroughFallbackMaster(inbound *model.Inbound) bool {
	if inbound == nil {
		return false
	}
	if !listenIsInternalOnly(inbound.Listen) {
		return false
	}
	db := s.db()
	var master *model.Inbound

	var rule model.InboundFallback
	if err := db.Where("child_id = ?", inbound.Id).
		Order("sort_order ASC, id ASC").
		First(&rule).Error; err == nil {
		var m model.Inbound
		if err := db.Where("id = ?", rule.MasterId).First(&m).Error; err == nil {
			master = &m
		}
	}

	if master == nil && len(inbound.Listen) > 0 && inbound.Listen[0] == '@' {
		// A unix socket exists only on the host that binds it, so only an inbound
		// hosted where the child runs (this panel, or the same node) can front it.
		master = s.socketFront(socketFrontKey{node: nodeKeyOf(inbound.NodeID), dest: inbound.Listen})
	}

	if master == nil {
		return false
	}
	inbound.StreamSettings = mergeStreamFromMaster(inbound.StreamSettings, master.StreamSettings)
	inbound.Listen = master.Listen
	inbound.Port = master.Port
	return true
}

// mergeStreamFromMaster copies the master's security + tlsSettings +
// realitySettings + externalProxy onto the child's stream so the child's
// link advertises the master's TLS / Reality state. Transport (network
// + ws/grpc/etc. settings) stays the child's.
func mergeStreamFromMaster(childStream, masterStream string) string {
	var stream map[string]any
	_ = json.Unmarshal([]byte(childStream), &stream)
	if stream == nil {
		stream = map[string]any{}
	}
	var mst map[string]any
	_ = json.Unmarshal([]byte(masterStream), &mst)
	if mst == nil {
		return childStream
	}
	stream["security"] = mst["security"]
	if v, ok := mst["tlsSettings"]; ok {
		stream["tlsSettings"] = v
	} else {
		delete(stream, "tlsSettings")
	}
	if v, ok := mst["realitySettings"]; ok {
		stream["realitySettings"] = v
	} else {
		delete(stream, "realitySettings")
	}
	if v, ok := mst["externalProxy"]; ok {
		stream["externalProxy"] = v
	}
	out, err := json.MarshalIndent(stream, "", "  ")
	if err != nil {
		return childStream
	}
	return string(out)
}

// GetLink returns one (inbound, client) pair's links, `\n`-separated per externalProxy;
// "" for a protocol (socks, http, mixed, wireguard, tunnel) or transport (xdrive) without one.
func (s *SubService) GetLink(inbound *model.Inbound, email string) string {
	if network, _ := unmarshalStreamSettings(inbound.StreamSettings)["network"].(string); network == "xdrive" {
		return ""
	}
	switch inbound.Protocol {
	case "vmess":
		return s.genVmessLink(inbound, email)
	case "vless":
		return s.genVlessLink(inbound, email)
	case "trojan":
		return s.genTrojanLink(inbound, email)
	case "shadowsocks":
		return s.genShadowsocksLink(inbound, email)
	case "hysteria":
		return s.genHysteriaLink(inbound, email)
	case "mtproto":
		return s.genMtprotoLink(inbound, email)
	case "wireguard":
		return s.genWireguardLink(inbound, email)
	case "amneziawg":
		return s.genAmneziaWGLink(inbound, email)
	case "tuic":
		return s.genTuicLink(inbound, email)
	case "masque":
		return s.genMasqueLink(inbound, email)
	}
	return ""
}

func (s *SubService) genTuicLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.TUIC {
		return ""
	}
	inst := s.tuicInstanceForLink(inbound)
	if inst == nil {
		return ""
	}
	client := inst.byEmail[email]
	if client == nil && len(inst.Clients) > 0 && email == "" {
		client = &inst.Clients[0]
	}
	if client == nil || client.UUID == "" || client.Password == "" {
		return ""
	}

	params := make(map[string]string)
	cc := inst.CongestionControl
	if cc == "" {
		cc = "bbr"
	}
	params["congestion_control"] = cc

	if len(inst.ALPN) > 0 {
		params["alpn"] = strings.Join(inst.ALPN, ",")
	}
	if inst.SNI != "" {
		params["sni"] = inst.SNI
	}
	if inst.UDPRelayMode != "" {
		params["udp_relay_mode"] = inst.UDPRelayMode
	}
	params["allow_insecure"] = "0"
	if inst.ZeroRTTHandshake {
		params["zero_rtt_handshake"] = "1"
	} else {
		params["zero_rtt_handshake"] = "0"
	}

	stream := unmarshalStreamSettings(inbound.StreamSettings)
	externalProxies, _ := stream["externalProxy"].([]any)
	if len(externalProxies) > 0 {
		links := make([]string, 0, len(externalProxies))
		for _, externalProxy := range externalProxies {
			ep, ok := externalProxy.(map[string]any)
			if !ok {
				continue
			}
			dest, _ := ep["dest"].(string)
			portF, okPort := ep["port"].(float64)
			if dest == "" || !okPort {
				continue
			}
			epParams := cloneStringMap(params)
			overrideSNI(ep, epParams, "sni")
			if alpn, ok := externalProxyALPN(ep["alpn"]); ok {
				epParams["alpn"] = alpn
			}
			if ai, ok := ep["allowInsecure"].(bool); ok && ai {
				epParams["allow_insecure"] = "1"
			}
			link := fmt.Sprintf("tuic://%s:%s@%s", encodeUserinfo(client.UUID), encodeUserinfo(client.Password), joinHostPort(dest, int(portF)))
			links = append(links, buildLinkWithParams(link, epParams, s.endpointRemark(inbound, email, ep, "")))
		}
		return strings.Join(links, "\n")
	}

	host := s.resolveInboundAddress(inbound)
	link := fmt.Sprintf("tuic://%s:%s@%s", encodeUserinfo(client.UUID), encodeUserinfo(client.Password), joinHostPort(host, inbound.Port))
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, "", ""))
}

// genWireguardLink builds a per-client wireguard:// share link mirroring the
// frontend genWireguardLink: the client's private key is the userinfo, the
// server public key (derived from the inbound secretKey) and the client's
// tunnel address ride in the query. Returns "" when the client has no key.
func (s *SubService) genWireguardLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.WireGuard {
		return ""
	}
	settings := s.linkSettings(inbound)
	secretKey, _ := settings["secretKey"].(string)

	resolved, ok := s.clientForLink(inbound, email)
	if !ok || resolved.PrivateKey == "" {
		return ""
	}
	client := &resolved

	params := make(map[string]string)
	if secretKey != "" {
		if pub, err := wgutil.PublicKeyFromPrivate(secretKey); err == nil {
			params["publickey"] = pub
		}
	}
	if joined := strings.Join(client.AllowedIPs, ","); joined != "" {
		params["address"] = joined
	}
	if mtu, ok := settings["mtu"].(float64); ok && mtu > 0 {
		params["mtu"] = strconv.Itoa(int(mtu))
	}
	if dns, ok := settings["dns"].(string); ok && dns != "" {
		params["dns"] = dns
	}
	if client.PreSharedKey != "" {
		params["presharedkey"] = client.PreSharedKey
	}
	if ka := client.KeepAliveSeconds(); ka > 0 {
		params["keepalive"] = strconv.Itoa(ka)
	}
	if finalmask, ok := unmarshalStreamSettings(inbound.StreamSettings)["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	endpoints := s.advertisedEndpoints(inbound)
	links := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		link := fmt.Sprintf("wireguard://%s@%s", encodeUserinfo(client.PrivateKey), joinHostPort(e.Address, e.Port))
		epParams := cloneStringMap(params)
		applyEndpointFinalMask(e, epParams)
		links = append(links, buildLinkWithParams(link, epParams, s.endpointRemark(inbound, email, e.ep, "")))
	}
	return strings.Join(links, "\n")
}

// amneziaWGHeaderOrDefault mirrors the frontend's amneziaWGHLine: AmneziaWG's
// H1-H4 magic-header fields always render into the config text, falling back
// to their protocol-default values (1/2/3/4) when unset rather than being
// omitted, since a native AmneziaWG client needs all four to be present.
func amneziaWGHeaderOrDefault(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// amneziaWGConfigText builds the same plain AmneziaWG client .conf text the
// frontend's genAmneziaWGConfig produces (same field order, same optional-field
// conditionals) -- this is the payload wrapped into vpn:// links below.
func amneziaWGConfigText(server *amneziawg.ServerSettings, client *model.Client, host string, port int, remark string) string {
	lines := []string{
		"[Interface]",
		"PrivateKey = " + client.PrivateKey,
		"Address = " + strings.Join(client.AllowedIPs, ", "),
	}

	var dns []string
	if server.PrimaryDNS != "" {
		dns = append(dns, server.PrimaryDNS)
	}
	if server.SecondaryDNS != "" {
		dns = append(dns, server.SecondaryDNS)
	}
	if len(dns) > 0 {
		lines = append(lines, "DNS = "+strings.Join(dns, ", "))
	}
	// Always emitted: a missing MTU line leaves the client on its own 1420
	// default and fragments the client-to-server direction once S4 passes 20.
	lines = append(lines, fmt.Sprintf("MTU = %d", amneziawg.EffectiveMTU(server.MTU, server.S4)))

	lines = append(lines,
		fmt.Sprintf("Jc = %d", server.Jc),
		fmt.Sprintf("Jmin = %d", server.Jmin),
		fmt.Sprintf("Jmax = %d", server.Jmax),
		fmt.Sprintf("S1 = %d", server.S1),
		fmt.Sprintf("S2 = %d", server.S2),
	)
	if server.S3 > 0 {
		lines = append(lines, fmt.Sprintf("S3 = %d", server.S3))
	}
	if server.S4 > 0 {
		lines = append(lines, fmt.Sprintf("S4 = %d", server.S4))
	}
	lines = append(lines,
		"H1 = "+amneziaWGHeaderOrDefault(server.H1, "1"),
		"H2 = "+amneziaWGHeaderOrDefault(server.H2, "2"),
		"H3 = "+amneziaWGHeaderOrDefault(server.H3, "3"),
		"H4 = "+amneziaWGHeaderOrDefault(server.H4, "4"),
	)
	for i, v := range []string{server.I1, server.I2, server.I3, server.I4, server.I5} {
		if v != "" {
			lines = append(lines, fmt.Sprintf("I%d = %s", i+1, v))
		}
	}
	optional := []struct{ key, v string }{
		{"HeaderProtectionKey", server.HeaderProtectionKey},
		{"ContentPaddingAddition", server.ContentPaddingAddition},
		{"RekeyAfterTime", server.RekeyAfterTime},
		{"RekeyTimeout", server.RekeyTimeout},
		{"RejectAfterTime", server.RejectAfterTime},
		{"KeepaliveTimeout", server.KeepaliveTimeout},
		{"MaxHandshakeAttempts", server.MaxHandshakeAttempts},
	}
	for _, p := range optional {
		if p.v != "" {
			lines = append(lines, p.key+" = "+p.v)
		}
	}
	if server.RandomTrailers {
		lines = append(lines, "RandomTrailers = on")
	}
	if server.DisableCookies {
		lines = append(lines, "DisableCookies = on")
	}

	// Peer field order follows wg-quick(8) and the panel's other two AmneziaWG
	// emitters (genAmneziaWGConfig, buildAmneziaWGClientConfig); all three are
	// independent implementations, so any drift here is invisible until a user
	// compares a subscription link against a downloaded .conf.
	lines = append(lines, "", "# "+remark, "[Peer]", "PublicKey = "+server.PublicKey)
	if client.PreSharedKey != "" {
		lines = append(lines, "PresharedKey = "+client.PreSharedKey)
	}
	allowedIPs := strings.TrimSpace(server.ClientAllowedIPs)
	if allowedIPs == "" {
		allowedIPs = "0.0.0.0/0, ::/0"
	}
	endpoint := net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	lines = append(lines, "AllowedIPs = "+allowedIPs, "Endpoint = "+endpoint)
	if client.KeepAlive != nil {
		keepAlive := client.KeepAliveText()
		if (strings.Contains(keepAlive, "-") && client.KeepAlive.Validate(true) == nil) || client.KeepAlive.Seconds() > 0 {
			lines = append(lines, "PersistentKeepalive = "+keepAlive)
		}
	}

	// A control character would split its line, and the split can re-open
	// [Interface], whose PostUp runs as root wherever awg-quick applies this.
	for _, line := range lines {
		if amneziawg.ValidateConfigValue("config line", line) != nil {
			return ""
		}
	}
	return strings.Join(lines, "\n")
}

// genAmneziaWGLink builds a per-client vpn://<base64url .conf text> share
// link matching the real AmneziaVPN app's own share-link scheme (see the
// frontend's genAmneziaWGLink for the confirmed import-path reasoning).
// Returns "" when the client or server has no key.
func (s *SubService) genAmneziaWGLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.AmneziaWG {
		return ""
	}
	server := s.amneziaWGServerForLink(inbound)
	if server == nil {
		return ""
	}

	resolved, ok := s.clientForLink(inbound, email)
	if !ok || resolved.PrivateKey == "" {
		return ""
	}
	client := &resolved

	endpoints := s.advertisedEndpoints(inbound)
	links := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		text := amneziaWGConfigText(server, client, e.Address, e.Port, s.endpointRemark(inbound, email, e.ep, ""))
		if text == "" {
			continue
		}
		links = append(links, "vpn://"+base64.RawURLEncoding.EncodeToString([]byte(text)))
	}
	return strings.Join(links, "\n")
}

// genMtprotoLink builds one Telegram link per advertised endpoint with the client's FakeTLS secret.
// It omits remarks because lenient parsers fold a fragment into the last query value.
func (s *SubService) genMtprotoLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.MTProto {
		return ""
	}
	resolved, ok := s.clientForLink(inbound, email)
	if !ok || resolved.Secret == "" {
		return ""
	}
	endpoints := s.advertisedEndpoints(inbound)
	links := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		link := buildLinkWithParams("tg://proxy", map[string]string{
			"server": endpoint.Address,
			"port":   fmt.Sprintf("%d", endpoint.Port),
			"secret": resolved.Secret,
		}, "")
		if s.linkRemarks != nil {
			s.linkRemarks[link] = s.endpointRemark(inbound, email, endpoint.ep, "")
		}
		links = append(links, link)
	}
	return strings.Join(links, "\n")
}

// Protocol link generators are intentionally ordered as:
// vmess -> vless -> trojan -> shadowsocks -> hysteria.
func (s *SubService) genVmessLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.VMESS {
		return ""
	}
	address := s.resolveInboundAddress(inbound)
	obj := map[string]any{
		"v":    "2",
		"add":  address,
		"port": inbound.Port,
		"type": "none",
	}
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	network, _ := stream["network"].(string)
	applyVmessNetworkParams(stream, network, obj)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskObj(finalmask, obj)
	}
	security, _ := stream["security"].(string)
	obj["tls"] = security
	if security == "tls" {
		applyVmessTLSParams(stream, obj)
	}

	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}
	obj["id"] = client.ID
	obj["scy"] = normalizeVmessSecurity(client.Security)
	if security == "reality" {
		params := make(map[string]string)
		applyShareRealityParams(stream, params, subKey(client))
		delete(params, "security")
		for key, value := range params {
			obj[key] = value
		}
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildVmessExternalProxyLinks(externalProxies, obj, inbound, email, network)
	}

	obj["ps"] = s.genRemark(inbound, email, "", network)
	return buildVmessLink(obj)
}

// normalizeVmessSecurity maps the vmess security values xray-core v26.7.11
// removed ("none"/"zero"), plus the legacy empty string, to "auto" so links
// and subscriptions stop advertising values the upgraded server rejects on
// the wire.
func normalizeVmessSecurity(security string) string {
	switch security {
	case "", "none", "zero":
		return "auto"
	}
	return security
}

// vlessEncryptionEnabled reports whether the VLESS inbound settings enable
// VLESS-level encryption (vlessenc / ML-KEM). When on, the encryption/decryption
// fields hold a generated dotted string (e.g. "mlkem768x25519plus.native.0rtt.<key>");
// "none" or empty means off. The value is never the literal "vlessenc" — that is
// the `xray vlessenc` CLI subcommand name, not a stored value.
func vlessEncryptionEnabled(settings map[string]any) bool {
	for _, key := range []string{"encryption", "decryption"} {
		if v, ok := settings[key].(string); ok && v != "" && v != "none" {
			return true
		}
	}
	return false
}

// vlessClientEncryption reads the client-side VLESS encryption from inbound settings. Inbounds
// stored without the field (older panels, API adds) mean "none", as the frontend schema does.
func vlessClientEncryption(settings map[string]any) string {
	if encryption, _ := settings["encryption"].(string); encryption != "" {
		return encryption
	}
	return "none"
}

// vlessFlowAllowed mirrors inboundCanEnableTlsFlow in internal/web/service: Vision runs over
// TLS/REALITY on raw TCP, or inside VLESS encryption on any transport but XDRIVE.
func vlessFlowAllowed(network, security string, settings map[string]any) bool {
	if network == "xdrive" {
		return false
	}
	if common.IsTCPTransport(network) && (security == "tls" || security == "reality") {
		return true
	}
	return vlessEncryptionEnabled(settings)
}

// linkFlow is the flow a VLESS client connects with: none where the server runs it without one, which
// includes a stored name the core does not know.
func linkFlow(inbound *model.Inbound, flow, network, security string, settings map[string]any) string {
	if inbound.DisableFlow || xray.VLESSFlow(flow) == "" || !vlessFlowAllowed(network, security, settings) {
		return ""
	}
	return flow
}

// servedFlow is the flow the server runs a VLESS client with, which its own security decides before any
// host puts another one in front.
func servedFlow(subReq *SubService, inbound *model.Inbound, flow, network, security string) string {
	if inbound.Protocol != model.VLESS || flow == "" {
		return flow
	}
	return linkFlow(inbound, flow, network, security, subReq.linkSettings(inbound))
}

func (s *SubService) genVlessLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.VLESS {
		return ""
	}
	address := s.resolveInboundAddress(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}
	uuid := client.ID
	port := inbound.Port
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	settings := s.linkSettings(inbound)
	params["encryption"] = vlessClientEncryption(settings)

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	security, _ := stream["security"].(string)
	switch security {
	case "tls":
		applyShareTLSParams(stream, params)
	case "reality":
		applyShareRealityParams(stream, params, subKey(client))
		params["support-x25519mlkem768"] = "true"
	default:
		params["security"] = "none"
	}
	if flow := linkFlow(inbound, client.Flow, streamNetwork, security, settings); flow != "" {
		params["flow"] = flow
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildExternalProxyURLLinks(
			externalProxies,
			params,
			security,
			func(ep map[string]any, dest string, port int) string {
				return fmt.Sprintf("vless://%s@%s", encodeLinkUserinfo(applyVlessRoute(uuid, hostVlessRoute(ep))), joinHostPort(dest, port))
			},
			func(ep map[string]any) string {
				return s.endpointRemark(inbound, email, ep, streamNetwork)
			},
		)
	}

	link := fmt.Sprintf("vless://%s@%s", encodeLinkUserinfo(uuid), joinHostPort(address, port))
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, "", streamNetwork))
}

func (s *SubService) genTrojanLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Trojan {
		return ""
	}
	address := s.resolveInboundAddress(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}
	password := encodeUserinfo(client.Password)
	port := inbound.Port
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}
	security, _ := stream["security"].(string)
	switch security {
	case "tls":
		applyShareTLSParams(stream, params)
	case "reality":
		applyShareRealityParams(stream, params, subKey(client))
		if streamNetwork == "tcp" && len(client.Flow) > 0 && !inbound.DisableFlow {
			params["flow"] = client.Flow
		}
	default:
		params["security"] = "none"
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		return s.buildExternalProxyURLLinks(
			externalProxies,
			params,
			security,
			func(_ map[string]any, dest string, port int) string {
				return fmt.Sprintf("trojan://%s@%s", password, joinHostPort(dest, port))
			},
			func(ep map[string]any) string {
				return s.endpointRemark(inbound, email, ep, streamNetwork)
			},
		)
	}

	link := fmt.Sprintf("trojan://%s@%s", password, joinHostPort(address, port))
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, "", streamNetwork))
}

// encodeUserinfo percent-encodes a userinfo (password/auth) value so it
// can be safely embedded in a `scheme://<value>@host:port` URL. RFC 3986
// allows `=` in userinfo as a sub-delim, but several Trojan and Hysteria
// clients reject share-links where the password contains literal `/`
// or `=` (notably the common base64-with-padding shape produced by the
// panel). Encode them too — this matches encodeURIComponent() on the
// frontend and round-trips cleanly through net/url's parser.
func encodeUserinfo(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// encodeLinkUserinfo escapes with the WHATWG userinfo set the panel's browser-built links used,
// so a non-UUID id imported from either kind of link reads the same.
func encodeLinkUserinfo(s string) string {
	const escaped = " \"#<>?`{}/:;=@[\\]^|"
	var sb strings.Builder
	for _, b := range []byte(s) {
		if b < 0x20 || b > 0x7e || strings.IndexByte(escaped, b) >= 0 {
			fmt.Fprintf(&sb, "%%%02X", b)
		} else {
			sb.WriteByte(b)
		}
	}
	return sb.String()
}

// joinHostPort wraps an IPv6 host in square brackets the way RFC 3986
// requires for URI authorities, while leaving IPv4 addresses and hostnames
// untouched. It also strips any brackets already present on the input so
// callers don't have to normalize upstream.
func joinHostPort(host string, port int) string {
	host = strings.Trim(host, "[]")
	return net.JoinHostPort(escapeLinkHost(host), strconv.Itoa(port))
}

// escapeLinkHost percent-encodes whitespace, control characters and URI delimiters: a
// node-reported address is never re-parsed, so a raw line break would end the link's line.
func escapeLinkHost(host string) string {
	var sb strings.Builder
	for _, r := range host {
		if r == ' ' || !strconv.IsPrint(r) || strings.ContainsRune("\"#/<>?@[\\]^`{|}", r) {
			sb.WriteString(encodeURIComponent(string(r)))
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func httpObfsPlugin(host string) string { return "obfs-local;obfs=http;obfs-host=" + host }

func (s *SubService) genShadowsocksLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Shadowsocks {
		return ""
	}
	// ONE classification per link; protected and ambiguous rows never emit a URI.
	if state, err := service.ClassifyShadowsocksReality(inbound); err != nil ||
		state != service.ShadowsocksRealityOrdinary {
		return ""
	}
	address := s.resolveInboundAddress(inbound)
	stream := unmarshalStreamSettings(inbound.StreamSettings)
	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}

	settings := s.linkSettings(inbound)
	inboundPassword, _ := settings["password"].(string)
	method, _ := settings["method"].(string)
	method = common.ShadowsocksClientMethod(method)
	streamNetwork, _ := stream["network"].(string)
	params := make(map[string]string)
	params["type"] = streamNetwork

	applyShareNetworkParams(stream, streamNetwork, params)
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		applyFinalMaskParams(finalmask, params)
	}

	security, _ := stream["security"].(string)
	if security == "tls" {
		applyShareTLSParams(stream, params)
	}

	// SIP002 clients (v2rayN) ignore the xray-native type/headerType/host/path
	// params and only read `plugin`. Re-encode a TCP http header as obfs-local so
	// they build a matching tcp/http outbound (v2rayN forces request path "/").
	if streamNetwork == "tcp" && params["headerType"] == "http" {
		host := params["host"]
		delete(params, "type")
		delete(params, "headerType")
		delete(params, "host")
		delete(params, "path")
		params["plugin"] = httpObfsPlugin(host)
	}

	// SIP002 userinfo is base64(method:password). For SIP022 (2022-blake3-*) the
	// userinfo MUST NOT be base64-encoded; method and password are percent-encoded.
	var userInfo string
	if strings.HasPrefix(method, "2022") && s.ss2022Base64Userinfo {
		userInfo = base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%s:%s:%s", method, inboundPassword, client.Password))
	} else if strings.HasPrefix(method, "2022") {
		userInfo = fmt.Sprintf("%s:%s:%s",
			url.QueryEscape(method),
			url.QueryEscape(inboundPassword),
			url.QueryEscape(client.Password))
	} else {
		userInfo = base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, "%s:%s", method, client.Password))
	}

	externalProxies, _ := stream["externalProxy"].([]any)

	if len(externalProxies) > 0 {
		proxyParams := cloneStringMap(params)
		proxyParams["security"] = security
		return s.buildExternalProxyURLLinks(
			externalProxies,
			proxyParams,
			security,
			func(_ map[string]any, dest string, port int) string {
				return fmt.Sprintf("ss://%s@%s", userInfo, joinHostPort(dest, port))
			},
			func(ep map[string]any) string {
				return s.endpointRemark(inbound, email, ep, streamNetwork)
			},
		)
	}

	link := fmt.Sprintf("ss://%s@%s", userInfo, joinHostPort(address, inbound.Port))
	return buildLinkWithParams(link, params, s.genRemark(inbound, email, "", streamNetwork))
}

// hysteriaLinkParams renders one endpoint's stream as the query of a Hysteria link.
func hysteriaLinkParams(inboundID int, stream map[string]any) map[string]string {
	params := make(map[string]string)

	params["security"] = "tls"
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	var alpn []string
	for _, a := range alpns {
		if s, ok := a.(string); ok {
			alpn = append(alpn, s)
		}
	}
	if len(alpn) > 0 {
		params["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		params["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			params["fp"], _ = fpValue.(string)
		}
		if echValue, ok := searchKey(tlsSettings, "echConfigList"); ok {
			if ech, _ := echValue.(string); ech != "" {
				params["ech"] = ech
			}
		}
		if vcn, ok := verifyPeerCertByNameValue(tlsSettings); ok {
			params["vcn"] = vcn
		}
		if pins, ok := pinnedSha256List(tlsSettings); ok {
			params["pinSHA256"] = strings.Join(pins, ",")
		}
	}

	// salamander obfs (Hysteria2): standard URI fields only -- an fm=<json>
	// dump breaks strict clients. packetSize exports as v2rayN's gecko pair.
	if finalmask, ok := stream["finalmask"].(map[string]any); ok {
		if udpMasks, ok := finalmask["udp"].([]any); ok {
			for _, m := range udpMasks {
				mask, _ := m.(map[string]any)
				if mask == nil || mask["type"] != "salamander" {
					continue
				}
				settings, _ := mask["settings"].(map[string]any)
				if pw, ok := settings["password"].(string); ok && pw != "" {
					packetSize, _ := settings["packetSize"].(string)
					gecko := parseHysteriaPacketSize(packetSize)
					if gecko != "" {
						params["obfs"] = "gecko"
						params["minPacketSize"], params["maxPacketSize"] = splitHysteriaPacketSize(gecko)
					}
					// packetSize rides its own URI fields; anything else still
					// breaks standard clients and must warn even when gecko fires.
					if extra := extraSalamanderKeys(settings, gecko != ""); len(extra) > 0 {
						// Warn again when the set changes; log a bounded sample of the names.
						digest := sha256.Sum256([]byte(strings.Join(extra, "\x00")))
						if prev, _ := salamanderWarningSeen.Swap(inboundID, digest); prev != digest {
							logger.Warningf("SubService - inbound %d: salamander settings %.32q cannot be expressed in a hysteria2 URI; standard clients will fail the handshake", inboundID, extra[:min(len(extra), 8)])
						}
					}
					if params["obfs"] == "" {
						params["obfs"] = "salamander"
					}
					params["obfs-password"] = pw
					break
				}
			}
		}
	}

	if hopPorts := hysteriaHopPorts(stream); hopPorts != "" {
		params["mport"] = hopPorts
	}
	return params
}

func (s *SubService) genHysteriaLink(inbound *model.Inbound, email string) string {
	if inbound.Protocol != model.Hysteria {
		return ""
	}
	var stream map[string]any
	_ = json.Unmarshal([]byte(inbound.StreamSettings), &stream)
	client, ok := s.clientForLink(inbound, email)
	if !ok {
		return ""
	}
	auth := encodeUserinfo(client.Auth)
	version, _ := s.linkSettings(inbound)["version"].(float64)
	protocol := "hysteria2"
	if int(version) == 1 {
		protocol = "hysteria"
	}

	// Fan out one link per External Proxy entry if any. Previously this
	// generator ignored `externalProxy` entirely, so the link kept the
	// server's own IP/port even when the admin configured an alternate
	// endpoint (e.g. a CDN hostname + port that forwards to the node).
	// Matches the behaviour of genVlessLink / genTrojanLink / ….
	externalProxies, _ := stream["externalProxy"].([]any)
	delete(stream, "externalProxy")
	if len(externalProxies) > 0 {
		links := make([]string, 0, len(externalProxies))
		for _, externalProxy := range externalProxies {
			ep, ok := externalProxy.(map[string]any)
			if !ok {
				continue
			}
			dest, _ := ep["dest"].(string)
			portF, okPort := ep["port"].(float64)
			if dest == "" || !okPort {
				continue
			}
			params := hysteriaLinkParams(inbound.Id, hysteriaEndpointStream(stream, ep))
			if insecure, _ := ep["allowInsecure"].(bool); insecure {
				params["insecure"] = "1"
			}

			link := fmt.Sprintf("%s://%s@%s", protocol, auth, joinHostPort(dest, int(portF)))
			// VLESS/Trojan/SS get the host's description through buildEndpointLinks;
			// this loop renders the fragment itself, so add it here too (#6738).
			remark := s.endpointRemark(inbound, email, ep, "quic")
			if !s.omitServerDescription {
				remark = appendHappServerDescription(remark, externalProxyToEndpoint(ep).ServerDescription)
			}
			links = append(links, buildLinkWithParams(link, params, remark))
		}
		return strings.Join(links, "\n")
	}

	// No external proxy configured — use the inbound's resolved address so
	// node-managed inbounds get the node's host instead of the central panel's.
	link := fmt.Sprintf("%s://%s@%s", protocol, auth, joinHostPort(s.resolveInboundAddress(inbound), inbound.Port))
	return buildLinkWithParams(link, hysteriaLinkParams(inbound.Id, stream), s.genRemark(inbound, email, "", "quic"))
}

// hysteriaHopPorts returns the configured Hysteria2 UDP port-hopping range, or
// "" when port hopping is off. The range is emitted as the v2rayN-compatible
// `mport` query param; the URL port field stays numeric so .NET-Uri-based
// importers (v2rayN) can parse the link.
func hysteriaHopPorts(stream map[string]any) string {
	finalmask, _ := stream["finalmask"].(map[string]any)
	if ports := udpHopMaskPorts(finalmask); ports != "" {
		return ports
	}
	quicParams, _ := finalmask["quicParams"].(map[string]any)
	udpHop, _ := quicParams["udpHop"].(map[string]any)
	ports, _ := udpHop["ports"].(string)
	return strings.TrimSpace(ports)
}

// udpHopMaskPorts reads remotePorts off the first "udphop" UDP mask. xray-core
// 26.9.9 moved hopping here from finalmask.quicParams.udpHop, which it now ignores.
func udpHopMaskPorts(finalmask map[string]any) string {
	masks, _ := finalmask["udp"].([]any)
	for _, rawMask := range masks {
		mask, _ := rawMask.(map[string]any)
		if maskType, _ := mask["type"].(string); !strings.EqualFold(maskType, "udphop") {
			continue
		}
		settings, _ := mask["settings"].(map[string]any)
		ports, _ := settings["remotePorts"].(string)
		if ports = strings.TrimSpace(ports); ports != "" {
			return ports
		}
	}
	return ""
}

// gecko packetSize bounds mirror xray-core's salamander buffer cap and the
// frontend editor, so both link generators emit identical URIs.
const (
	geckoMinPacketSize = 1
	geckoMaxPacketSize = 2048
)

// parseHysteriaPacketSize validates an xray-core salamander packetSize range
// ("512-1200", the Gecko obfs marker). Returns canonical "min-max" or "".
func parseHysteriaPacketSize(value string) string {
	minStr, maxStr, ok := strings.Cut(value, "-")
	if !ok || minStr == "" || maxStr == "" {
		return ""
	}
	for _, c := range minStr {
		if c < '0' || c > '9' {
			return ""
		}
	}
	for _, c := range maxStr {
		if c < '0' || c > '9' {
			return ""
		}
	}
	minVal, err1 := strconv.Atoi(minStr)
	maxVal, err2 := strconv.Atoi(maxStr)
	if err1 != nil || err2 != nil ||
		minVal < geckoMinPacketSize || maxVal < minVal || maxVal > geckoMaxPacketSize {
		return ""
	}
	return fmt.Sprintf("%d-%d", minVal, maxVal)
}

func splitHysteriaPacketSize(value string) (string, string) {
	minStr, maxStr, _ := strings.Cut(value, "-")
	return minStr, maxStr
}

// loadNodes refreshes nodesByID from the DB. Called once per request so
// the per-inbound resolveInboundAddress lookups are pure map reads.
// We filter to address != ” so a half-configured node row doesn't
// accidentally produce a useless host like "https://:2053".
func (s *SubService) loadNodes() error {
	db := s.db()
	var nodes []*model.Node
	if err := db.Model(&model.Node{}).Where("address != ''").Find(&nodes).Error; err != nil {
		if ctxErr := s.contextErr(); ctxErr != nil {
			return ctxErr
		}
		logger.Warning("subscription: load nodes failed:", err)
		s.nodesByID = nil
		return nil
	}
	m := make(map[int]*model.Node, len(nodes))
	for _, n := range nodes {
		m[n.Id] = n
	}
	s.nodesByID = m
	return nil
}

// resolveInboundAddress picks the host an external client should connect to,
// honoring the inbound's share address strategy the same way the panel's
// share/QR link builder does (#5208):
//   - "listen": an explicit, client-reachable bind Listen wins, backed by the
//     node's address for node-managed inbounds;
//   - "custom": the inbound's ShareAddr wins, then node, then listen;
//   - "node" (default, and any unknown value): the node's address for
//     node-managed inbounds, then a routable Listen — the pre-strategy order.
//
// Every chain ends at the admin's configured public host (Sub/Web domain) and
// then the subscriber's request host (s.address). Preferring the configured
// host over the request host for this last resort keeps a wildcard local inbound
// from advertising a bogus client IP that leaked into the request Host header
// behind NAT/proxy/CDN (#5425). A loopback/wildcard bind or a unix-domain-socket
// listen is a server-side detail and is never advertised; External Proxy still
// overrides everything upstream of this call.
func (s *SubService) resolveInboundAddress(inbound *model.Inbound) string {
	var nodeAddr string
	if inbound.NodeID != nil && s.nodesByID != nil {
		if n, ok := s.nodesByID[*inbound.NodeID]; ok {
			nodeAddr = n.Address
		}
	}
	var listenAddr string
	if listen := inbound.Listen; listen != "" && listen[0] != '@' && listen[0] != '/' && isRoutableHost(listen) {
		listenAddr = listen
	}

	candidates := []string{nodeAddr, listenAddr}
	switch inbound.ShareAddrStrategy {
	case "listen":
		candidates = []string{listenAddr, nodeAddr}
	case "custom":
		candidates = []string{strings.TrimSpace(inbound.ShareAddr), nodeAddr, listenAddr}
	}
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	if s.configuredPublicHost != "" {
		return s.configuredPublicHost
	}
	return s.address
}

func findClientIndex(clients []model.Client, email string) int {
	for i, client := range clients {
		if client.Email == email {
			return i
		}
	}
	return -1
}

func unmarshalStreamSettings(streamSettings string) map[string]any {
	var stream map[string]any
	_ = json.Unmarshal([]byte(streamSettings), &stream)
	model.NormalizeXhttpExtra(stream)
	streamcompat.ReplaceRefusedValues(stream)
	return stream
}

func applyPathAndHostParams(settings map[string]any, params map[string]string) {
	params["path"], _ = settings["path"].(string)
	if host, ok := settings["host"].(string); ok && len(host) > 0 {
		params["host"] = host
	} else {
		headers, _ := settings["headers"].(map[string]any)
		params["host"] = searchHost(headers)
	}
}

func applyPathAndHostObj(settings map[string]any, obj map[string]any) {
	obj["path"], _ = settings["path"].(string)
	if host, ok := settings["host"].(string); ok && len(host) > 0 {
		obj["host"] = host
	} else {
		headers, _ := settings["headers"].(map[string]any)
		obj["host"] = searchHost(headers)
	}
}

func applyShareNetworkParams(stream map[string]any, streamNetwork string, params map[string]string) {
	switch streamNetwork {
	case "tcp":
		tcp, _ := stream["tcpSettings"].(map[string]any)
		header, _ := tcp["header"].(map[string]any)
		typeStr, _ := header["type"].(string)
		if typeStr == "http" {
			request, _ := header["request"].(map[string]any)
			requestPath, _ := request["path"].([]any)
			if len(requestPath) > 0 {
				params["path"], _ = requestPath[0].(string)
			}
			host := ""
			if response, ok := header["response"].(map[string]any); ok {
				if respHeaders, ok := response["headers"].(map[string]any); ok {
					host = searchHost(respHeaders)
				}
			}
			if host == "" {
				headers, _ := request["headers"].(map[string]any)
				host = searchHost(headers)
			}
			params["host"] = host
			params["headerType"] = "http"
		}
	case "kcp":
		applyKcpShareParams(stream, params)
	case "ws":
		ws, _ := stream["wsSettings"].(map[string]any)
		applyPathAndHostParams(ws, params)
	case "grpc":
		grpc, _ := stream["grpcSettings"].(map[string]any)
		params["serviceName"], _ = grpc["serviceName"].(string)
		params["authority"], _ = grpc["authority"].(string)
		if mm, _ := grpc["multiMode"].(bool); mm {
			params["mode"] = "multi"
		}
	case "httpupgrade":
		httpupgrade, _ := stream["httpupgradeSettings"].(map[string]any)
		applyPathAndHostParams(httpupgrade, params)
	case "xhttp":
		xhttp, _ := stream["xhttpSettings"].(map[string]any)
		applyXhttpExtraParams(xhttp, params)
	}
}

// applyXhttpExtraObj copies the bidirectional xhttp settings into the
// VMess base64 JSON link object. VMess supports arbitrary keys, so we
// flatten the SplitHTTPConfig "extra" fields directly onto obj.
func applyXhttpExtraObj(xhttp map[string]any, obj map[string]any) {
	if xpb := xhttpRange(xhttp["xPaddingBytes"]); xpb != "" {
		obj["x_padding_bytes"] = xpb
	}
	maps.Copy(obj, buildXhttpExtra(xhttp))
}

func applyVmessNetworkParams(stream map[string]any, network string, obj map[string]any) {
	obj["net"] = network
	switch network {
	case "tcp":
		tcp, _ := stream["tcpSettings"].(map[string]any)
		header, _ := tcp["header"].(map[string]any)
		typeStr, _ := header["type"].(string)
		obj["type"] = typeStr
		if typeStr == "http" {
			request, _ := header["request"].(map[string]any)
			requestPath, _ := request["path"].([]any)
			if len(requestPath) > 0 {
				obj["path"], _ = requestPath[0].(string)
			}
			host := ""
			if response, ok := header["response"].(map[string]any); ok {
				if respHeaders, ok := response["headers"].(map[string]any); ok {
					host = searchHost(respHeaders)
				}
			}
			if host == "" {
				headers, _ := request["headers"].(map[string]any)
				host = searchHost(headers)
			}
			obj["host"] = host
		}
	case "kcp":
		applyKcpShareObj(stream, obj)
	case "ws":
		ws, _ := stream["wsSettings"].(map[string]any)
		applyPathAndHostObj(ws, obj)
	case "grpc":
		grpc, _ := stream["grpcSettings"].(map[string]any)
		obj["path"], _ = grpc["serviceName"].(string)
		obj["authority"], _ = grpc["authority"].(string)
		if mm, _ := grpc["multiMode"].(bool); mm {
			obj["type"] = "multi"
		}
	case "httpupgrade":
		httpupgrade, _ := stream["httpupgradeSettings"].(map[string]any)
		applyPathAndHostObj(httpupgrade, obj)
	case "xhttp":
		xhttp, _ := stream["xhttpSettings"].(map[string]any)
		applyPathAndHostObj(xhttp, obj)
		// VMess clients such as v2rayN read the XHTTP mode from "type" only, as the panel link writes it.
		mode, _ := xhttp["mode"].(string)
		if mode == "" {
			mode = "auto"
		}
		obj["type"] = mode
		obj["mode"] = mode
		applyXhttpExtraObj(xhttp, obj)
	}
}

func applyShareTLSParams(stream map[string]any, params map[string]string) {
	params["security"] = "tls"
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	var alpn []string
	for _, a := range alpns {
		if s, ok := a.(string); ok {
			alpn = append(alpn, s)
		}
	}
	if len(alpn) > 0 {
		params["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		params["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			params["fp"], _ = fpValue.(string)
		}
		if echValue, ok := searchKey(tlsSettings, "echConfigList"); ok {
			if ech, _ := echValue.(string); ech != "" {
				params["ech"] = ech
			}
		}
		if vcn, ok := verifyPeerCertByNameValue(tlsSettings); ok {
			params["vcn"] = vcn
		}
		if pins, ok := pinnedSha256List(tlsSettings); ok {
			params["pcs"] = strings.Join(pins, ",")
		}
		if csValue, ok := searchKey(tlsSetting, "cipherSuites"); ok {
			if cs, _ := csValue.(string); cs != "" {
				params["cs"] = cs
			}
		}
	}
}

func applyVmessTLSParams(stream map[string]any, obj map[string]any) {
	tlsSetting, _ := stream["tlsSettings"].(map[string]any)
	alpns, _ := tlsSetting["alpn"].([]any)
	if len(alpns) > 0 {
		var alpn []string
		for _, a := range alpns {
			if s, ok := a.(string); ok {
				alpn = append(alpn, s)
			}
		}
		obj["alpn"] = strings.Join(alpn, ",")
	}
	if sniValue, ok := searchKey(tlsSetting, "serverName"); ok {
		obj["sni"], _ = sniValue.(string)
	}

	tlsSettings, _ := searchKey(tlsSetting, "settings")
	if tlsSetting != nil {
		if fpValue, ok := searchKey(tlsSettings, "fingerprint"); ok {
			obj["fp"], _ = fpValue.(string)
		}
		if echValue, ok := searchKey(tlsSettings, "echConfigList"); ok {
			if ech, _ := echValue.(string); ech != "" {
				obj["ech"] = ech
			}
		}
		if vcn, ok := verifyPeerCertByNameValue(tlsSettings); ok {
			obj["vcn"] = vcn
		}
		if pins, ok := pinnedSha256List(tlsSettings); ok {
			obj["pcs"] = strings.Join(pins, ",")
		}
		if csValue, ok := searchKey(tlsSetting, "cipherSuites"); ok {
			if cs, _ := csValue.(string); cs != "" {
				obj["cs"] = cs
			}
		}
	}
}

// verifyPeerCertByNameValue extracts tlsSettings.settings.verifyPeerCertByName
// (the v2rayN `vcn` param) as a trimmed string. Like pinnedPeerCertSha256 it is
// panel-only and flows into share links so clients verify the server
// certificate by this name — the replacement for the removed allowInsecure.
func verifyPeerCertByNameValue(tlsClientSettings any) (string, bool) {
	raw, ok := searchKey(tlsClientSettings, "verifyPeerCertByName")
	if !ok {
		return "", false
	}
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	if s = strings.TrimSpace(s); s == "" {
		return "", false
	}
	return s, true
}

// pinnedSha256List extracts tlsSettings.settings.pinnedPeerCertSha256 as a
// []string. The field is panel-only (stripped before the run-config reaches
// xray-core via internal/web/service/xray.go) but flows into share links so clients
// can pin the server's certificate hash.
func pinnedSha256List(tlsClientSettings any) ([]string, bool) {
	raw, ok := searchKey(tlsClientSettings, "pinnedPeerCertSha256")
	if !ok {
		return nil, false
	}
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		out = append(out, certPinHex(s))
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// certPinHex normalises a certificate pin to bare lowercase hex, the only form xray-core and the
// Hysteria2 clients take. Older panels stored base64; an unknown value stays as it is.
func certPinHex(pin string) string {
	pin = strings.TrimSpace(pin)
	if h := strings.ReplaceAll(pin, ":", ""); len(h) == hex.EncodedLen(sha256.Size) {
		if _, err := hex.DecodeString(h); err == nil {
			return strings.ToLower(h)
		}
	}
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if b, err := enc.DecodeString(pin); err == nil && len(b) == sha256.Size {
			return hex.EncodeToString(b)
		}
	}
	return pin
}

func applyShareRealityParams(stream map[string]any, params map[string]string, clientKey string) {
	params["security"] = "reality"
	realitySetting, _ := stream["realitySettings"].(map[string]any)
	realitySettings, _ := searchKey(realitySetting, "settings")
	if realitySetting != nil {
		if sniValue, ok := searchKey(realitySetting, "serverNames"); ok {
			if sNames, _ := sniValue.([]any); len(sNames) > 0 {
				params["sni"], _ = sNames[random.Num(len(sNames))].(string)
			}
		}
		if pbkValue, ok := searchKey(realitySettings, "publicKey"); ok {
			params["pbk"], _ = pbkValue.(string)
		}
		if sidValue, ok := searchKey(realitySetting, "shortIds"); ok {
			if shortIds, _ := sidValue.([]any); len(shortIds) > 0 {
				params["sid"], _ = shortIds[random.Num(len(shortIds))].(string)
			}
		}
		if fpValue, ok := searchKey(realitySettings, "fingerprint"); ok {
			if fp, ok := fpValue.(string); ok && len(fp) > 0 {
				params["fp"] = fp
			}
		}
		if pqvValue, ok := searchKey(realitySettings, "mldsa65Verify"); ok {
			if pqv, ok := pqvValue.(string); ok && len(pqv) > 0 {
				params["pqv"] = pqv
			}
		}
		seed := ""
		if spxValue, ok := searchKey(realitySettings, "spiderX"); ok {
			seed, _ = spxValue.(string)
		}
		params["spx"] = deriveSpiderX(seed, clientKey)
	}
}

// subKey returns a stable per-client identity for deterministic derivations,
// preferring the subscription id and falling back to the (unique) email.
func subKey(c model.Client) string {
	if c.SubID != "" {
		return c.SubID
	}
	return c.Email
}

// deriveSpiderX maps the seed and a stable client key to a per-client "/path" plus the seed's
// query, where xray reads its spider settings (#6693).
func deriveSpiderX(seed, clientKey string) string {
	if seed == "" && clientKey == "" {
		return "/" + random.Seq(15)
	}
	sum := sha256.Sum256([]byte(seed + "|" + clientKey))
	path := "/" + hex.EncodeToString(sum[:])[:15]
	if _, query, _ := strings.Cut(seed, "?"); query != "" {
		return path + "?" + query
	}
	return path
}

// fingerprintForCipherSuites returns the fingerprint a client needs for cs to apply:
// xray drops cipherSuites under every uTLS fingerprint and reads an empty one as chrome.
func fingerprintForCipherSuites(fp, cs string) string {
	if cs != "" && fp == "" {
		return "unsafe"
	}
	return fp
}

func buildVmessLink(obj map[string]any) string {
	if cs, _ := obj["cs"].(string); cs != "" {
		fp, _ := obj["fp"].(string)
		obj["fp"] = fingerprintForCipherSuites(fp, cs)
	}
	jsonStr, _ := json.MarshalIndent(obj, "", "  ")
	return "vmess://" + base64.StdEncoding.EncodeToString(jsonStr)
}

func cloneVmessShareObj(baseObj map[string]any, newSecurity string) map[string]any {
	newObj := map[string]any{}
	stripReality := newSecurity != "same" && newSecurity != "reality" && baseObj["tls"] == "reality"
	for key, value := range baseObj {
		if stripReality {
			switch key {
			case "sni", "fp", "pbk", "sid", "spx", "pqv":
				continue
			}
		}
		if newSecurity == "none" {
			switch key {
			case "alpn", "sni", "fp", "pcs", "cs", "ech", "vcn":
				continue
			}
		}
		newObj[key] = value
	}
	return newObj
}

func applyExternalProxyTLSObj(ep map[string]any, obj map[string]any, security string) {
	if security != "tls" {
		return
	}
	overrideSNI(ep, obj, "sni")
	if fp, ok := ep["fingerprint"].(string); ok && fp != "" {
		obj["fp"] = fp
	}
	if alpn, ok := externalProxyALPN(ep["alpn"]); ok {
		obj["alpn"] = alpn
	}
	if pins, ok := externalProxyPins(ep["pinnedPeerCertSha256"]); ok {
		obj["pcs"] = joinAnyStrings(pins)
	}
	if vcn, ok := ep["verifyPeerCertByName"].(string); ok && vcn != "" {
		obj["vcn"] = vcn
	}
	if ech, ok := ep["echConfigList"].(string); ok && ech != "" {
		obj["ech"] = ech
	}
	if cs, ok := externalProxyCipherSuites(ep); ok {
		obj["cs"] = cs
	}
}

func applyExternalProxyTLSParams(ep map[string]any, params map[string]string, security string) {
	if security != "tls" {
		return
	}
	overrideSNI(ep, params, "sni")
	if fp, ok := ep["fingerprint"].(string); ok && fp != "" {
		params["fp"] = fp
	}
	if alpn, ok := externalProxyALPN(ep["alpn"]); ok {
		params["alpn"] = alpn
	}
	if pins, ok := externalProxyPins(ep["pinnedPeerCertSha256"]); ok {
		params["pcs"] = joinAnyStrings(pins)
	}
	if vcn, ok := ep["verifyPeerCertByName"].(string); ok && vcn != "" {
		params["vcn"] = vcn
	}
	if ech, ok := ep["echConfigList"].(string); ok && ech != "" {
		params["ech"] = ech
	}
	if cs, ok := externalProxyCipherSuites(ep); ok {
		params["cs"] = cs
	}
}

// cloneStreamForExternalProxy deep-copies stream: every endpoint overrides nested
// maps in place, so a shared map leaks one host's SNI/fp/host/path into the next.
func cloneStreamForExternalProxy(stream map[string]any) map[string]any {
	out, _ := deepCopyJSONValue(stream).(map[string]any)
	return out
}

func deepCopyJSONValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		if val == nil {
			return val
		}
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = deepCopyJSONValue(item)
		}
		return out
	case []any:
		if val == nil {
			return val
		}
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = deepCopyJSONValue(item)
		}
		return out
	default:
		return v
	}
}

func applyExternalProxyTLSToStream(ep map[string]any, stream map[string]any, security string) {
	if security != "tls" {
		return
	}
	tlsSettings, _ := stream["tlsSettings"].(map[string]any)
	if tlsSettings == nil {
		tlsSettings = map[string]any{}
		stream["tlsSettings"] = tlsSettings
	}
	overrideSNI(ep, tlsSettings, "serverName")
	if fp, ok := ep["fingerprint"].(string); ok && fp != "" {
		tlsSettings["fingerprint"] = fp
	}
	if alpn, ok := externalProxyALPNList(ep["alpn"]); ok {
		tlsSettings["alpn"] = alpn
	}
	if cs, ok := ep["cipherSuites"].(string); ok && cs != "" {
		tlsSettings["cipherSuites"] = cs
	}
	if pins, ok := externalProxyPins(ep["pinnedPeerCertSha256"]); ok {
		settings, _ := tlsSettings["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			tlsSettings["settings"] = settings
		}
		settings["pinnedPeerCertSha256"] = pins
	}
	if ech, ok := ep["echConfigList"].(string); ok && ech != "" {
		settings, _ := tlsSettings["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			tlsSettings["settings"] = settings
		}
		settings["echConfigList"] = ech
	}
	if vcn, ok := ep["verifyPeerCertByName"].(string); ok && vcn != "" {
		settings, _ := tlsSettings["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			tlsSettings["settings"] = settings
		}
		settings["verifyPeerCertByName"] = vcn
	}
	if ai, ok := ep["allowInsecure"].(bool); ok && ai {
		settings, _ := tlsSettings["settings"].(map[string]any)
		if settings == nil {
			settings = map[string]any{}
			tlsSettings["settings"] = settings
		}
		settings["allowInsecure"] = true
	}
}

func externalProxyCipherSuites(ep map[string]any) (string, bool) {
	if cs, ok := ep["cipherSuites"].(string); ok && cs != "" {
		return cs, true
	}
	return "", false
}

func externalProxySNI(ep map[string]any) (string, bool) {
	if sni, ok := ep["sni"].(string); ok && sni != "" {
		return sni, true
	}
	return "", false
}

// overrideSNI puts the server name of an endpoint over the inbound's; a host that keeps the SNI
// blank takes the inbound's away as well.
func overrideSNI[V any](ep map[string]any, target map[string]V, key string) {
	if blank, _ := ep["keepSniBlank"].(bool); blank {
		delete(target, key)
		return
	}
	if sni, ok := externalProxySNI(ep); ok {
		target[key], _ = any(sni).(V)
	}
}

func externalProxyALPN(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, v != ""
	case []string:
		if len(v) == 0 {
			return "", false
		}
		return strings.Join(v, ","), true
	case []any:
		alpn := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				alpn = append(alpn, s)
			}
		}
		if len(alpn) == 0 {
			return "", false
		}
		return strings.Join(alpn, ","), true
	default:
		return "", false
	}
}

func externalProxyALPNList(value any) ([]any, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return nil, false
		}
		parts := strings.Split(v, ",")
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out, len(out) > 0
	case []string:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if item != "" {
				out = append(out, item)
			}
		}
		return out, len(out) > 0
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out, len(out) > 0
	default:
		return nil, false
	}
}

// externalProxyPins extracts an external-proxy entry's pinnedPeerCertSha256
// as a []any of non-empty strings. The []any element type matches what the
// JSON/Clash sub builders expect when reading the value back off the cloned
// stream's tlsSettings.settings.
func externalProxyPins(value any) ([]any, bool) {
	switch v := value.(type) {
	case []string:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if item != "" {
				out = append(out, certPinHex(item))
			}
		}
		return out, len(out) > 0
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, certPinHex(s))
			}
		}
		return out, len(out) > 0
	default:
		return nil, false
	}
}

func joinAnyStrings(items []any) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ",")
}

// buildVmessExternalProxyLinks is a thin adapter: it maps the legacy
// externalProxy entries to []ShareEndpoint and renders them through the unified
// endpoint path. Kept as a thin shim over the unified endpoint builder so
// genVmessLink keeps calling one helper (now threading transport through).
func (s *SubService) buildVmessExternalProxyLinks(externalProxies []any, baseObj map[string]any, inbound *model.Inbound, email string, transport string) string {
	eps := make([]ShareEndpoint, 0, len(externalProxies))
	for _, externalProxy := range externalProxies {
		ep, _ := externalProxy.(map[string]any)
		eps = append(eps, externalProxyToEndpoint(ep))
	}
	return s.buildEndpointVmessLinks(eps, baseObj, inbound, email, transport)
}

// buildLinkWithParams appends ?query and #fragment to a pre-built
// scheme://userinfo@host:port string without re-parsing it. The caller
// has already escaped userinfo via encodeUserinfo (or chosen a base64
// alphabet with no reserved chars); a url.Parse + .String() round-trip
// would silently decode that escaping because Go's userinfo emitter
// leaves sub-delims (=, +, ;) literal, which breaks Trojan/Hysteria/SS
// clients that reject those chars in the password.
func buildLinkWithParams(link string, params map[string]string, fragment string) string {
	return appendQueryAndFragment(link, params, fragment, "", false)
}

// buildLinkWithParamsAndSecurity is buildLinkWithParams plus an
// external-proxy override: the `security` key in params is replaced with
// the supplied value, and TLS hint fields (alpn/sni/fp/pcs) are stripped
// when the override is `none`.
func buildLinkWithParamsAndSecurity(link string, params map[string]string, fragment, security string, omitTLSFields bool) string {
	return appendQueryAndFragment(link, params, fragment, security, omitTLSFields)
}

func appendQueryAndFragment(link string, params map[string]string, fragment, securityOverride string, omitTLSFields bool) string {
	var sb strings.Builder
	sb.WriteString(link)

	if len(params) > 0 {
		q := url.Values{}
		for k, v := range params {
			if securityOverride != "" && k == "security" {
				v = securityOverride
			}
			if omitTLSFields && slices.Contains([]string{"alpn", "sni", "fp", "pcs", "cs", "ech", "vcn"}, k) {
				continue
			}
			q.Set(k, v)
		}
		if fp := fingerprintForCipherSuites(q.Get("fp"), q.Get("cs")); fp != q.Get("fp") {
			q.Set("fp", fp)
		}
		encoded := q.Encode()
		if encoded != "" {
			if strings.Contains(link, "?") {
				sb.WriteByte('&')
			} else {
				sb.WriteByte('?')
			}
			sb.WriteString(encoded)
		}
	}

	if fragment != "" {
		sb.WriteByte('#')
		sb.WriteString(escapeLinkFragment(fragment, encodeURIComponent))
	}
	return sb.String()
}

// encodeURIComponent matches the frontend's escaping of a remark: spaces become %20.
func encodeURIComponent(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// escapeLinkFragment escapes a remark but keeps a valid ?serverDescription=<base64>
// tail literal, which Happ reads as the subtitle (#6488, #6575).
func escapeLinkFragment(fragment string, escape func(string) string) string {
	name, description := splitServerDescription(fragment)
	return appendHappServerDescription(escape(name), description)
}

// splitServerDescription decodes the last ?serverDescription=<base64> tail off a remark;
// a malformed one stays part of the name, even when a valid tail follows it.
func splitServerDescription(remark string) (name, description string) {
	const marker = "?serverDescription="
	at := strings.LastIndex(remark, marker)
	if at < 0 {
		return remark, ""
	}
	encoded := remark[at+len(marker):]
	if strings.ContainsAny(encoded, " \r\n\t#&") {
		return remark, ""
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(decoded) == 0 || !utf8.Valid(decoded) {
		return remark, ""
	}
	return remark[:at], string(decoded)
}

// buildExternalProxyURLLinks is a thin adapter: it maps the legacy externalProxy
// entries to []ShareEndpoint and renders them through the unified endpoint path.
// Kept so the genVless/genTrojan/genShadowsocks call sites are unchanged.
func (s *SubService) buildExternalProxyURLLinks(
	externalProxies []any,
	params map[string]string,
	baseSecurity string,
	makeLink func(ep map[string]any, dest string, port int) string,
	makeRemark func(ep map[string]any) string,
) string {
	eps := make([]ShareEndpoint, 0, len(externalProxies))
	for _, externalProxy := range externalProxies {
		ep, _ := externalProxy.(map[string]any)
		eps = append(eps, externalProxyToEndpoint(ep))
	}
	return s.buildEndpointLinks(eps, params, baseSecurity, func(e ShareEndpoint) string {
		return makeLink(e.ep, e.Address, e.Port)
	}, func(e ShareEndpoint) string {
		return makeRemark(e.ep)
	})
}

func cloneStringMap(source map[string]string) map[string]string {
	cloned := make(map[string]string, len(source))
	maps.Copy(cloned, source)
	return cloned
}

// genRemark builds the remark for a non-host link (raw default / legacy
// externalProxy / synthetic JSON-Clash entry). A set remark template drives it
// in both the body and display contexts (genTemplatedRemark renders the
// name-only part on displays); with no template it falls back to the inbound
// remark, extra and email joined by "-".
func (s *SubService) genRemark(inbound *model.Inbound, email string, extra string, transport string) string {
	if s.remarkTemplate != "" {
		return s.genTemplatedRemark(inbound, s.lookupClient(inbound, email), extra, transport)
	}
	return fallbackRemark(inbound.Remark, extra, email)
}

func fallbackRemark(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "-")
}

// findClientStats returns the inbound's traffic record for email, if present.
func (s *SubService) findClientStats(inbound *model.Inbound, email string) (xray.ClientTraffic, bool) {
	for _, clientStat := range inbound.ClientStats {
		if clientStat.Email == email {
			return clientStat, true
		}
	}
	return xray.ClientTraffic{}, false
}

// statsByEmailFromDB resolves a client's traffic row straight from the DB by its
// globally-unique email, caching the hit into statsByEmail for the rest of the
// request. It's the last-resort lookup behind statsForClient: the preloaded
// ClientStats and the statsByEmail index are both keyed by
// client_traffics.inbound_id, which is written once by AddClientStat and never
// updated. When an inbound is deleted and recreated it gets a new id, so the old
// row is orphaned from every loaded inbound and both in-memory paths miss —
// leaving {{TRAFFIC_USED}} stuck at 0 for pre-existing clients even though their
// usage is intact (#5567). Matching by email recovers it, the same way the
// sub-info header's AggregateTrafficByEmails already does.
func (s *SubService) statsByEmailFromDB(email string) (xray.ClientTraffic, bool) {
	db := s.db()
	if db == nil {
		return xray.ClientTraffic{}, false
	}
	var row xray.ClientTraffic
	if err := db.Model(&xray.ClientTraffic{}).Where("email = ?", email).First(&row).Error; err != nil {
		return xray.ClientTraffic{}, false
	}
	if s.statsByEmail == nil {
		s.statsByEmail = map[string]xray.ClientTraffic{}
	}
	s.statsByEmail[email] = row
	return row, true
}

func searchKey(data any, key string) (any, bool) {
	switch val := data.(type) {
	case map[string]any:
		for k, v := range val {
			if k == key {
				return v, true
			}
			if result, ok := searchKey(v, key); ok {
				return result, true
			}
		}
	case []any:
		for _, v := range val {
			if result, ok := searchKey(v, key); ok {
				return result, true
			}
		}
	}
	return nil, false
}

// buildXhttpExtra walks an xhttpSettings map and returns the JSON blob
// that goes into the URL's `extra` param (or, for VMess, the link
// object). Carries ONLY the bidirectional fields from xray-core's
// SplitHTTPConfig — i.e. the ones the server enforces and the client
// must match. Strictly one-sided fields are excluded:
//
//   - server-only (noSSEHeader, scMaxBufferedPosts, scStreamUpServerSecs,
//     serverMaxHeaderBytes) — client wouldn't read them, so emitting
//     them just bloats the URL.
//   - client-only values are included only when present in the inbound
//     JSON. Some deployments/imported configs carry them there, and the
//     subscription link is the only place clients can receive them.
//
// Truthy-only guards keep default inbounds emitting the same compact URL
// they did before this helper grew.
func buildXhttpExtra(xhttp map[string]any) map[string]any {
	if xhttp == nil {
		return nil
	}
	extra := map[string]any{}

	if mode, ok := xhttp["mode"].(string); ok && len(mode) > 0 {
		extra["mode"] = mode
	}

	// Values matching xray-core's own defaults are redundant on the wire and
	// the literal scMinPostsIntervalMs=30 is a known DPI fingerprint (#5141).
	// Old panels seeded these defaults into every xhttp inbound, so filter
	// them here instead of requiring every stored config to be re-saved.
	coreDefaults := map[string]string{
		"scMaxEachPostBytes":   "1000000",
		"scMinPostsIntervalMs": "30",
	}
	for _, field := range []string{"xPaddingBytes", "sessionIDLength", "scMaxEachPostBytes", "scMinPostsIntervalMs"} {
		if v := xhttpRange(xhttp[field]); v != "" && v != coreDefaults[field] {
			extra[field] = v
		}
	}
	if obfs, ok := xhttp["xPaddingObfsMode"].(bool); ok && obfs {
		extra["xPaddingObfsMode"] = true
		for _, field := range []string{"xPaddingKey", "xPaddingHeader", "xPaddingPlacement", "xPaddingMethod"} {
			if v, ok := xhttp[field].(string); ok && len(v) > 0 {
				extra[field] = v
			}
		}
	}

	stringFields := []string{
		"uplinkHTTPMethod",
		"sessionIDPlacement", "sessionIDKey", "sessionIDTable",
		"seqPlacement", "seqKey",
		"uplinkDataPlacement", "uplinkDataKey",
	}
	for _, field := range stringFields {
		if v, ok := xhttp[field].(string); ok && len(v) > 0 {
			extra[field] = v
		}
	}

	// Legacy inbounds (pre xray-core #6258) stored sessionPlacement/sessionKey.
	// Lift them onto the renamed keys so links from not-yet-resaved configs
	// still carry the session settings. Mirrors the frontend migration.
	for legacy, renamed := range map[string]string{
		"sessionPlacement": "sessionIDPlacement",
		"sessionKey":       "sessionIDKey",
	} {
		if _, exists := extra[renamed]; !exists {
			if v, ok := xhttp[legacy].(string); ok && len(v) > 0 {
				extra[renamed] = v
			}
		}
	}
	// Older clients still read the pre-#6258 names from the subscription
	// extra JSON. Emit aliases after lifting legacy inputs so both old and
	// new clients can consume the same link.
	if v, ok := extra["sessionIDPlacement"].(string); ok && len(v) > 0 {
		extra["sessionPlacement"] = v
	}
	if v, ok := extra["sessionIDKey"].(string); ok && len(v) > 0 {
		extra["sessionKey"] = v
	}

	for _, field := range []string{"uplinkChunkSize"} {
		if v, ok := nonZeroShareValue(xhttp[field]); ok {
			extra[field] = v
		}
	}

	for _, field := range []string{"noGRPCHeader"} {
		if v, ok := xhttp[field].(bool); ok && v {
			extra[field] = v
		}
	}

	for _, field := range []string{"xmux", "downloadSettings"} {
		if v, ok := nonEmptyShareObject(xhttp[field]); ok {
			extra[field] = v
		}
	}

	// Headers — emitted as the {name: value} map upstream's struct
	// expects. The server runtime ignores this field, but the client
	// (consuming the share link) honors it. Drop any "host" entry —
	// host already wins as a top-level URL param.
	if rawHeaders, ok := xhttp["headers"].(map[string]any); ok && len(rawHeaders) > 0 {
		out := map[string]any{}
		for k, v := range rawHeaders {
			if strings.EqualFold(k, "host") {
				continue
			}
			out[k] = v
		}
		if len(out) > 0 {
			extra["headers"] = out
		}
	}

	if len(extra) == 0 {
		return nil
	}
	return extra
}

// xhttpRange renders an XHTTP range as text. The core takes "500-600" or the bare number 500,
// which reads as 500-500; a zero or anything else is no range.
func xhttpRange(v any) string {
	switch value := v.(type) {
	case string:
		return value
	case float64:
		if value > 0 && value == math.Trunc(value) {
			return strconv.FormatFloat(value, 'f', -1, 64)
		}
	}
	return ""
}

func nonZeroShareValue(v any) (any, bool) {
	switch value := v.(type) {
	case string:
		return value, value != ""
	case int:
		return value, value != 0
	case int32:
		return value, value != 0
	case int64:
		return value, value != 0
	case float32:
		return value, value != 0
	case float64:
		return value, value != 0
	default:
		return nil, false
	}
}

func nonEmptyShareObject(v any) (any, bool) {
	switch value := v.(type) {
	case map[string]any:
		return value, len(value) > 0
	case map[string]string:
		return value, len(value) > 0
	case []any:
		return value, len(value) > 0
	default:
		return nil, false
	}
}

// applyXhttpExtraParams emits the full xhttp config into the URL query
// params of a vless:// / trojan:// / ss:// link. Sets path/host/mode at
// top level (xray's Build() always lets these win over `extra`) and packs
// everything else into a JSON `extra` param. Also writes the flat
// `x_padding_bytes` param sing-box-family clients understand.
//
// Without this, the admin's custom xPaddingBytes / sessionKey / etc. never
// reach the client and handshakes are silently rejected with
// `invalid padding (...) length: 0` — the client-visible symptom is
// "xhttp doesn't connect" on OpenWRT / sing-box.
//
// Two encodings are written so every popular client can read at least one:
//
//   - x_padding_bytes=<range>  — flat param, understood by sing-box and its
//     derivatives (Podkop, OpenWRT sing-box, Karing, NekoBox, …).
//   - extra=<url-encoded-json> — full xhttp settings blob, which is how
//     xray-core clients (v2rayNG, Happ, Furious, Exclave, …) pick up the
//     bidirectional fields beyond path/host/mode.
func applyXhttpExtraParams(xhttp map[string]any, params map[string]string) {
	if xhttp == nil {
		return
	}
	applyPathAndHostParams(xhttp, params)
	if mode, ok := xhttp["mode"].(string); ok {
		params["mode"] = mode
	}

	if xpb := xhttpRange(xhttp["xPaddingBytes"]); xpb != "" {
		params["x_padding_bytes"] = xpb
	}

	extra := buildXhttpExtra(xhttp)
	if extra != nil {
		if b, err := json.Marshal(extra); err == nil {
			params["extra"] = string(b)
		}
	}
}

var kcpMaskToHeaderType = map[string]string{
	"dns":       "dns",
	"dtls":      "dtls",
	"srtp":      "srtp",
	"utp":       "utp",
	"wechat":    "wechat-video",
	"wireguard": "wireguard",
}

var validFinalMaskUDPTypes = map[string]struct{}{
	"salamander":    {},
	"mkcp-legacy":   {},
	"xdns":          {},
	"xicmp":         {},
	"noise":         {},
	"header-custom": {},
	"realm":         {},
	"udphop":        {},
	"sudoku":        {},
	"turn":          {},
}

var validFinalMaskTCPTypes = map[string]struct{}{
	"header-custom":  {},
	"fragment":       {},
	"sudoku":         {},
	"xmc":            {},
	"proxy-protocol": {},
}

// dropServerOnlyFinalMasks removes an inbound's own "filter" and "proxy-protocol" masks: the first
// screens source IPs, and the header the second demands comes from the balancer in front, not a client.
func dropServerOnlyFinalMasks(finalmask any) {
	fm, _ := finalmask.(map[string]any)
	for _, layer := range []string{"tcp", "udp"} {
		masks, ok := fm[layer].([]any)
		if !ok {
			continue
		}
		kept := slices.DeleteFunc(masks, func(entry any) bool {
			mask, _ := entry.(map[string]any)
			maskType, _ := mask["type"].(string)
			if strings.EqualFold(maskType, "xmc") {
				dropXmcAllowList(mask["settings"])
			}
			return strings.EqualFold(maskType, "filter") || strings.EqualFold(maskType, "proxy-protocol")
		})
		if len(kept) == 0 {
			delete(fm, layer)
		} else {
			fm[layer] = kept
		}
	}
}

// dropXmcAllowList keeps the listener's player whitelist (xray-core 26.12.22, #7593) from the clients:
// it names every other player. The Yggdrasil account beside it stays, only a client logs in with it.
func dropXmcAllowList(settings any) {
	xmc, _ := settings.(map[string]any)
	if yggdrasil, ok := xmc["yggdrasil"].(map[string]any); ok {
		delete(yggdrasil, "allow")
	}
}

// applyKcpShareParams reconstructs legacy KCP share-link fields from either
// the historical kcpSettings.header/seed shape or the current finalmask model.
// This keeps subscription output compatible while avoiding panics when older
// keys are absent from modern inbounds.
func applyKcpShareParams(stream map[string]any, params map[string]string) {
	extractKcpShareFields(stream).applyToParams(params)
}

func applyKcpShareObj(stream map[string]any, obj map[string]any) {
	extractKcpShareFields(stream).applyToObj(obj)
}

type kcpShareFields struct {
	headerType string
	seed       string
	mtu        int
	tti        int
}

func (f kcpShareFields) applyToParams(params map[string]string) {
	if f.headerType != "" && f.headerType != "none" {
		params["headerType"] = f.headerType
	}
	setStringParam(params, "seed", f.seed)
	setIntParam(params, "mtu", f.mtu)
	setIntParam(params, "tti", f.tti)
}

func (f kcpShareFields) applyToObj(obj map[string]any) {
	if f.headerType != "" && f.headerType != "none" {
		obj["type"] = f.headerType
	}
	setStringField(obj, "path", f.seed)
	setIntField(obj, "mtu", f.mtu)
	setIntField(obj, "tti", f.tti)
}

func extractKcpShareFields(stream map[string]any) kcpShareFields {
	fields := kcpShareFields{headerType: "none"}

	if kcp, ok := stream["kcpSettings"].(map[string]any); ok {
		if header, ok := kcp["header"].(map[string]any); ok {
			if value, ok := header["type"].(string); ok && value != "" {
				fields.headerType = value
			}
		}
		if value, ok := kcp["seed"].(string); ok && value != "" {
			fields.seed = value
		}
		if value, ok := readPositiveInt(kcp["mtu"]); ok {
			fields.mtu = value
		}
		if value, ok := readPositiveInt(kcp["tti"]); ok {
			fields.tti = value
		}
	}

	for _, rawMask := range normalizedFinalMaskUDPMasks(stream["finalmask"]) {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		if maskType, _ := mask["type"].(string); maskType != "mkcp-legacy" {
			continue
		}

		settings, _ := mask["settings"].(map[string]any)
		header, _ := settings["header"].(string)
		value, _ := settings["value"].(string)
		if header == "" {
			fields.seed = value
			continue
		}
		if mapped, ok := kcpMaskToHeaderType[header]; ok {
			fields.headerType = mapped
		}
	}

	return fields
}

func readPositiveInt(value any) (int, bool) {
	switch number := value.(type) {
	case int:
		return number, number > 0
	case int32:
		return int(number), number > 0
	case int64:
		return int(number), number > 0
	case float32:
		parsed := int(number)
		return parsed, parsed > 0
	case float64:
		parsed := int(number)
		return parsed, parsed > 0
	default:
		return 0, false
	}
}

func setStringParam(params map[string]string, key, value string) {
	if value == "" {
		delete(params, key)
		return
	}
	params[key] = value
}

func setIntParam(params map[string]string, key string, value int) {
	if value <= 0 {
		delete(params, key)
		return
	}
	params[key] = fmt.Sprintf("%d", value)
}

func setStringField(obj map[string]any, key, value string) {
	if value == "" {
		delete(obj, key)
		return
	}
	obj[key] = value
}

func setIntField(obj map[string]any, key string, value int) {
	if value <= 0 {
		delete(obj, key)
		return
	}
	obj[key] = value
}

// applyFinalMaskParams exports an inbound's own finalmask as the compact
// `fm=<json>` share-link field used by v2rayN-compatible clients.
func applyFinalMaskParams(finalmask map[string]any, params map[string]string) {
	if fm, ok := marshalFinalMask(clientFinalMask(finalmask)); ok {
		params["fm"] = fm
	}
}

func applyFinalMaskObj(finalmask map[string]any, obj map[string]any) {
	if fm, ok := marshalFinalMask(clientFinalMask(finalmask)); ok {
		obj["fm"] = fm
	}
}

func marshalFinalMask(finalmask map[string]any) (string, bool) {
	normalized := withLegacyFragmentRanges(normalizeFinalMask(finalmask))
	maskcompat.UpgradeLegacyUDPHop(normalized)
	maskcompat.NormalizeSocketMask(normalized)
	if !hasFinalMaskContent(normalized) {
		return "", false
	}
	b, err := json.Marshal(normalized)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "", false
	}
	return string(b), true
}

// withLegacyFragmentRanges copies the last lengths/delays entry into the singular fields older
// cores require; newer xray-core prefers the arrays whenever they are non-empty.
func withLegacyFragmentRanges(finalmask map[string]any) map[string]any {
	tcpMasks, ok := finalmask["tcp"].([]any)
	if !ok {
		return finalmask
	}

	var result map[string]any
	var resultMasks []any
	for i, rawMask := range tcpMasks {
		mask, ok := rawMask.(map[string]any)
		if !ok || mask["type"] != "fragment" {
			continue
		}
		settings, ok := mask["settings"].(map[string]any)
		if !ok {
			continue
		}

		legacySettings := maps.Clone(settings)
		changed := false
		if _, exists := settings["length"]; !exists {
			if value, ok := lastFragmentRange(settings["lengths"]); ok {
				legacySettings["length"] = value
				changed = true
			}
		}
		if _, exists := settings["delay"]; !exists {
			if value, ok := lastFragmentRange(settings["delays"]); ok {
				legacySettings["delay"] = value
				changed = true
			}
		}
		if !changed {
			continue
		}

		if result == nil {
			result = maps.Clone(finalmask)
			resultMasks = slices.Clone(tcpMasks)
			result["tcp"] = resultMasks
		}
		legacyMask := maps.Clone(mask)
		legacyMask["settings"] = legacySettings
		resultMasks[i] = legacyMask
	}
	if result == nil {
		return finalmask
	}
	return result
}

func lastFragmentRange(value any) (string, bool) {
	ranges, _ := value.([]any)
	if len(ranges) == 0 {
		return "", false
	}
	rangeValue, ok := ranges[len(ranges)-1].(string)
	if !ok || strings.TrimSpace(rangeValue) == "" {
		return "", false
	}
	return rangeValue, true
}

func normalizeFinalMask(finalmask map[string]any) map[string]any {
	tcpMasks := normalizedFinalMaskTCPMasks(finalmask)
	udpMasks := normalizedFinalMaskUDPMasks(finalmask)
	quicParams, hasQuicParams := finalmask["quicParams"].(map[string]any)

	if len(tcpMasks) == 0 && len(udpMasks) == 0 && !hasQuicParams {
		return nil
	}

	result := map[string]any{}
	if len(tcpMasks) > 0 {
		result["tcp"] = tcpMasks
	}
	if len(udpMasks) > 0 {
		result["udp"] = udpMasks
	}
	if hasQuicParams && len(quicParams) > 0 {
		result["quicParams"] = quicParams
	}
	return result
}

func normalizedFinalMaskTCPMasks(value any) []any {
	finalmask, _ := value.(map[string]any)
	if finalmask == nil {
		return nil
	}
	rawMasks, _ := finalmask["tcp"].([]any)
	if len(rawMasks) == 0 {
		return nil
	}

	normalized := make([]any, 0, len(rawMasks))
	for _, rawMask := range rawMasks {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		maskType, _ := mask["type"].(string)
		if _, ok := validFinalMaskTCPTypes[maskType]; !ok || maskType == "" {
			continue
		}

		normalizedMask := map[string]any{"type": maskType}
		if settings, ok := mask["settings"].(map[string]any); ok && len(settings) > 0 {
			normalizedMask["settings"] = settings
		}
		normalized = append(normalized, normalizedMask)
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func normalizedFinalMaskUDPMasks(value any) []any {
	finalmask, _ := value.(map[string]any)
	if finalmask == nil {
		return nil
	}
	rawMasks, _ := finalmask["udp"].([]any)
	if len(rawMasks) == 0 {
		return nil
	}

	normalized := make([]any, 0, len(rawMasks))
	for _, rawMask := range rawMasks {
		mask, _ := rawMask.(map[string]any)
		if mask == nil {
			continue
		}
		maskType, _ := mask["type"].(string)
		if _, ok := validFinalMaskUDPTypes[maskType]; !ok || maskType == "" {
			continue
		}

		normalizedMask := map[string]any{"type": maskType}
		if settings, ok := mask["settings"].(map[string]any); ok && len(settings) > 0 {
			normalizedMask["settings"] = settings
		}
		normalized = append(normalized, normalizedMask)
	}

	if len(normalized) == 0 {
		return nil
	}
	return normalized
}

func hasFinalMaskContent(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return len(v) > 0
	case map[string]any:
		for _, item := range v {
			if hasFinalMaskContent(item) {
				return true
			}
		}
		return false
	case []any:
		return slices.ContainsFunc(v, hasFinalMaskContent)
	default:
		return true
	}
}

func searchHost(headers any) string {
	data, _ := headers.(map[string]any)
	for k, v := range data {
		if strings.EqualFold(k, "host") {
			switch v.(type) {
			case []any:
				hosts, _ := v.([]any)
				if len(hosts) > 0 {
					h, _ := hosts[0].(string)
					return h
				}
				return ""
			case any:
				h, _ := v.(string)
				return h
			}
		}
	}

	return ""
}

// PageData is a view model for subpage.html
// PageData contains data for rendering the subscription information page.
type PageData struct {
	Host               string
	BasePath           string
	SId                string
	Enabled            bool
	IsOnline           bool
	Download           string
	Upload             string
	Total              string
	Used               string
	Remained           string
	Expire             int64
	LastOnline         int64
	Datepicker         string
	DownloadByte       int64
	UploadByte         int64
	TotalByte          int64
	SubUrl             string
	SubJsonUrl         string
	SubClashUrl        string
	Format             string
	SubTitle           string
	SubSupportUrl      string
	SubAnnounce        string
	Result             []string
	Emails             []string
	LinkRemarks        []string
	PlaceholderMessage string
	VirtualConnections []virtualtunnel.ClientConnection
}

// ResolveRequest extracts scheme, host, and header information from an HTTP request.
// X-Real-IP names the visitor, never the panel, so it is no host source (#6589).
func (s *SubService) ResolveRequest(c *gin.Context) (scheme string, host string, hostWithPort string, hostHeader string) {
	trusted := s.forwardedHeadersTrusted(c)
	if !trusted {
		warnSuppressedForwardedHeaders(c)
	}
	forwarded := func(name string) string {
		if !trusted {
			return ""
		}
		return c.GetHeader(name)
	}

	// scheme
	scheme = "http"
	if c.Request.TLS != nil || strings.EqualFold(forwarded("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}

	// base host (no port): trusted X-Forwarded-Host, then the dialed request Host.
	if h, err := getHostFromXFH(forwarded("X-Forwarded-Host")); err == nil && h != "" {
		host = h
	}
	if host == "" {
		var err error
		host, _, err = net.SplitHostPort(c.Request.Host)
		if err != nil {
			host = c.Request.Host
		}
	}

	// host:port for URLs
	hostWithPort = forwarded("X-Forwarded-Host")
	if hostWithPort == "" {
		hostWithPort = c.Request.Host
	}
	if hostWithPort == "" {
		hostWithPort = host
	}

	// header display host
	hostHeader = forwarded("X-Forwarded-Host")
	if hostHeader == "" {
		hostHeader = host
	}
	return
}

// BuildURLs constructs absolute subscription and JSON subscription URLs for a given subscription ID.
// It prioritizes configured URIs, then individual settings, and finally falls back to request-derived components.
func (s *SubService) BuildURLs(subPath, subJsonPath, subClashPath, subId string) (subURL, subJsonURL, subClashURL string) {
	if subId == "" {
		return "", "", ""
	}

	configuredSubURI, _ := s.settingService.GetSubURI()
	configuredSubJsonURI, _ := s.settingService.GetSubJsonURI()
	configuredSubClashURI, _ := s.settingService.GetSubClashURI()

	// Same base as the panel's Client Information page; s.address is the
	// subscriber's host already normalized away from any loopback/bind IP.
	base := s.settingService.BuildSubURIBase(s.address)

	subURL = s.buildSingleURL(configuredSubURI, base, subPath, subId)

	// When subURI is explicitly configured (reverse-proxy setup), use its
	// scheme+host as the base for JSON and Clash URLs so they match the
	// reverse-proxy endpoint instead of the raw sub-server port. Fall back
	// to the request-derived base if subURI is empty or can't be parsed
	// into a scheme+host (e.g. a malformed value with no scheme).
	jsonClashBase := base
	if configuredSubURI != "" {
		if derived := s.extractBaseFromURI(configuredSubURI); derived != "" {
			jsonClashBase = derived
		}
	}

	subJsonURL = s.buildSingleURL(configuredSubJsonURI, jsonClashBase, subJsonPath, subId)
	subClashURL = s.buildSingleURL(configuredSubClashURI, jsonClashBase, subClashPath, subId)

	return subURL, subJsonURL, subClashURL
}

// extractBaseFromURI extracts scheme://host from a configured URI.
// e.g., "https://example.com/sub-xxx/" → "https://example.com".
// Returns "" when the URI is empty or lacks a scheme/host, so callers can
// fall back to the request-derived base instead of emitting a broken value.
func (s *SubService) extractBaseFromURI(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return fmt.Sprintf("%s://%s", u.Scheme, u.Host)
}

// buildSingleURL constructs a single URL using configured URI or base components
func (s *SubService) buildSingleURL(configuredURI, base, basePath, subId string) string {
	var result string
	if configuredURI != "" {
		result = common.SubscriptionURL(configuredURI, subId)
	} else {
		result = common.SubscriptionURL(base+basePath, subId)
	}
	if s.wireguardDevice == "" {
		return result
	}
	parsed, err := url.Parse(result)
	if err != nil {
		return result
	}
	query := parsed.Query()
	query.Set("wgDevice", s.wireguardDevice)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// BuildPageData parses header and prepares the template view model.
// BuildPageData constructs page data for rendering the subscription information page.
func (s *SubService) BuildPageData(subId string, hostHeader string, traffic xray.ClientTraffic, lastOnline int64, subs []string, emails []string, subURL, subJsonURL, subClashURL string, basePath string, subTitle string, subSupportUrl string) PageData {
	download := common.FormatTraffic(traffic.Down)
	upload := common.FormatTraffic(traffic.Up)
	total := "∞"
	used := common.FormatTraffic(traffic.Up + traffic.Down)
	remained := ""
	if traffic.Total > 0 {
		total = common.FormatTraffic(traffic.Total)
		left := max(traffic.Total-(traffic.Up+traffic.Down), 0)
		remained = common.FormatTraffic(left)
	}

	datepicker := s.datepicker
	if datepicker == "" {
		datepicker = "gregorian"
	}

	pageLinks := make([]string, 0, len(subs))
	pageEmails := make([]string, 0, len(subs))
	pageRemarks := make([]string, 0, len(subs))
	for i, sub := range subs {
		email := ""
		if i < len(emails) {
			email = emails[i]
		}
		for _, link := range splitLinkLines(sub) {
			pageLinks = append(pageLinks, link)
			pageEmails = append(pageEmails, email)
			pageRemarks = append(pageRemarks, s.linkRemarks[link])
		}
	}
	// Owners of left-out configs the listed links lack follow them, so emails[i] still owns links[i].
	for _, owner := range s.omittedOwners {
		if !slices.Contains(pageEmails, owner) {
			pageEmails = append(pageEmails, owner)
		}
	}

	return PageData{
		Host:          hostHeader,
		BasePath:      basePath,
		SId:           subId,
		Enabled:       traffic.Enable,
		IsOnline:      subIsOnline(append(slices.Clip(emails), s.omittedOwners...), s.inboundService.GetOnlineClients()),
		Download:      download,
		Upload:        upload,
		Total:         total,
		Used:          used,
		Remained:      remained,
		Expire:        traffic.ExpiryTime / 1000,
		LastOnline:    lastOnline,
		Datepicker:    datepicker,
		DownloadByte:  traffic.Down,
		UploadByte:    traffic.Up,
		TotalByte:     traffic.Total,
		SubUrl:        subURL,
		SubJsonUrl:    subJsonURL,
		SubClashUrl:   subClashURL,
		SubTitle:      subTitle,
		SubSupportUrl: subSupportUrl,
		Result:        pageLinks,
		Emails:        pageEmails,
		LinkRemarks:   pageRemarks,
	}
}

func subIsOnline(subEmails, onlineEmails []string) bool {
	if len(subEmails) == 0 || len(onlineEmails) == 0 {
		return false
	}
	onlineSet := make(map[string]struct{}, len(onlineEmails))
	for _, email := range onlineEmails {
		onlineSet[email] = struct{}{}
	}
	for _, email := range subEmails {
		if _, online := onlineSet[email]; online {
			return true
		}
	}
	return false
}

func getHostFromXFH(s string) (string, error) {
	if strings.Contains(s, ":") {
		realHost, _, err := net.SplitHostPort(s)
		if err != nil {
			return "", err
		}
		return realHost, nil
	}
	return s, nil
}

// extraSalamanderKeys lists salamander settings unexpressible in hysteria2 URI;
// a server using any reported key rejects clients built from the link.
func extraSalamanderKeys(settings map[string]any, expressedPacketSize bool) []string {
	var extra []string
	for k := range settings {
		if k == "password" || (k == "packetSize" && expressedPacketSize) {
			continue
		}
		extra = append(extra, k)
	}
	sort.Strings(extra)
	return extra
}

// socketFrontKey names a unix socket on one host: 0 is this panel, else the node id.
type socketFrontKey struct {
	node int
	dest string
}

func nodeKeyOf(nodeID *int) int {
	if nodeID == nil {
		return 0
	}
	return *nodeID
}

// socketFront resolves a legacy unix-socket child to its front. That means parsing the
// settings JSON of every inbound, so the scan runs once per request, not once per child.
func (s *SubService) socketFront(key socketFrontKey) *model.Inbound {
	if s.socketFronts == nil {
		s.socketFronts = map[socketFrontKey]*model.Inbound{}
		var fronts []struct {
			NodeID         *int
			Listen         string
			Port           int
			StreamSettings string
			Settings       string
		}
		// Parsed here, not with SQL JSON functions, so the lookup works on PostgreSQL too and one
		// inbound with unreadable settings cannot hide every front.
		if err := s.db().Model(model.Inbound{}).
			Select("node_id, listen, port, stream_settings, settings").
			Where("settings LIKE ?", "%fallbacks%").
			Order("id ASC").Scan(&fronts).Error; err != nil {
			return nil
		}
		for _, front := range fronts {
			var parsed struct {
				Fallbacks []any `json:"fallbacks"`
			}
			_ = json.Unmarshal([]byte(front.Settings), &parsed)
			for _, fallback := range parsed.Fallbacks {
				rule, _ := fallback.(map[string]any)
				dest, _ := rule["dest"].(string)
				k := socketFrontKey{node: nodeKeyOf(front.NodeID), dest: dest}
				if _, taken := s.socketFronts[k]; taken || !strings.HasPrefix(dest, "@") {
					continue
				}
				s.socketFronts[k] = &model.Inbound{Listen: front.Listen, Port: front.Port, StreamSettings: front.StreamSettings}
			}
		}
	}
	return s.socketFronts[key]
}
