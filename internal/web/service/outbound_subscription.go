package service

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/amneziawg"
	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/openvpn"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netproxy"
	"github.com/mhsanaei/3x-ui/v3/internal/util/netsafe"
	"github.com/mhsanaei/3x-ui/v3/internal/util/outboundcompat"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// filterOutboundsRejectedByCore drops outbounds the vendored xray-core config
// loader refuses to build — since v26.7.11 that includes unencrypted
// vless/trojan outbounds to public addresses — because one such outbound in
// the merged config would keep the whole core from starting. When the running
// core predates that rejection, unencrypted outbounds are kept, mirroring
// CheckXrayConfig's version gate. The core has no amneziawg protocol (it gets a
// socks bridge), so those are checked by amneziawg's own validator instead.
func filterOutboundsRejectedByCore(label string, outbounds []any) ([]any, []string) {
	coreVersion := "Unknown"
	if process := currentXrayProcess(); process != nil {
		coreVersion = process.GetXrayVersion()
	}
	kept := make([]any, 0, len(outbounds))
	var dropped []string
	for _, ob := range outbounds {
		raw, err := json.Marshal(ob)
		if err == nil {
			var buildErr error
			if openvpn.IsOutbound(raw) {
				dropped = append(dropped, "managed OpenVPN is only supported in the local panel template")
				continue
			}
			if amneziawg.IsAmneziaWGOutbound(raw) {
				buildErr = amneziawg.ValidateAmneziaWGOutbound("subscription", raw) // tags may be unassigned yet
			} else if buildErr = xray.ValidateOutboundConfig(raw); buildErr != nil && shouldSkipLegacyUnencryptedOutboundRejection(coreVersion, raw, buildErr) {
				buildErr = nil
			}
			if buildErr != nil {
				tag := ""
				if m, ok := ob.(map[string]any); ok {
					tag, _ = m["tag"].(string)
				}
				logger.Warningf("%s: dropping outbound %q rejected by xray-core: %v", label, tag, buildErr)
				dropped = append(dropped, fmt.Sprintf("%s: %v", tag, buildErr))
				continue
			}
		}
		kept = append(kept, ob)
	}
	return kept, dropped
}

// maxOutboundSubscriptionBytes caps a single outbound subscription response.
// It is larger than the 2 MiB user-facing subscription cap because an outbound
// subscription may aggregate many upstream outbounds into one document.
const maxOutboundSubscriptionBytes int64 = 8 << 20

const defaultOutboundSubscriptionUserAgent = "3x-ui-outbound-sub/1.0"

var errOutboundSubscriptionBodyTooLarge = errors.New("outbound subscription response body exceeds size limit")

var errOutboundSubscriptionHoldsNoLink = errors.New("the reply holds no share link")

func readBoundedOutboundSubscriptionBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxOutboundSubscriptionBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxOutboundSubscriptionBytes {
		return nil, fmt.Errorf("%w (limit: %d bytes)", errOutboundSubscriptionBodyTooLarge, maxOutboundSubscriptionBytes)
	}
	return body, nil
}

// OutboundSubscriptionService manages remote outbound subscriptions.
type OutboundSubscriptionService struct {
	settingService SettingService
}

// NewOutboundSubscriptionService returns a service for managing outbound subscriptions.
func NewOutboundSubscriptionService() *OutboundSubscriptionService {
	return &OutboundSubscriptionService{}
}

// List returns all subscriptions in the order their outbounds are merged.
func (s *OutboundSubscriptionService) List() ([]*model.OutboundSubscription, error) {
	db := database.GetDB()
	var subs []*model.OutboundSubscription
	if err := db.Model(&model.OutboundSubscription{}).Order("priority asc, id asc").Find(&subs).Error; err != nil {
		return nil, err
	}
	for _, sub := range subs {
		sub.OutboundCount = countOutbounds(sub.LastFetchedOutbounds)
		// Don't ship the heavy raw blobs to the list view.
		sub.LastFetchedOutbounds = ""
		sub.LinkIdentities = ""
	}
	return subs, nil
}

// countOutbounds returns the number of outbounds in a stored LastFetchedOutbounds
// JSON array (0 for empty/invalid).
func countOutbounds(raw string) int {
	if strings.TrimSpace(raw) == "" {
		return 0
	}
	var arr []any
	if json.Unmarshal([]byte(raw), &arr) != nil {
		return 0
	}
	return len(arr)
}

// Get returns a single subscription by id.
func (s *OutboundSubscriptionService) Get(id int) (*model.OutboundSubscription, error) {
	db := database.GetDB()
	var sub model.OutboundSubscription
	if err := db.First(&sub, id).Error; err != nil {
		return nil, err
	}
	return &sub, nil
}

// Create persists a new subscription. It does not fetch immediately; the caller
// can call Refresh on the returned id if desired.
var defaultPrefixRe = regexp.MustCompile(`^sub(\d+)-$`)

// defaultPrefixNumber returns the smallest positive integer N that is not already
// in use as a "subN-" tag prefix among the given subscriptions. This is used to
// auto-name a subscription's outbounds when the user leaves the prefix blank, so
// deleting a subscription frees its number for reuse instead of letting the
// number grow forever with the auto-increment DB id. A subscription with a blank
// prefix reserves its own id (it falls back to id-based "sub<id>-" tags).
func defaultPrefixNumber(subs []*model.OutboundSubscription, excludeId int) int {
	used := map[int]bool{}
	for _, sub := range subs {
		if sub.Id == excludeId {
			continue
		}
		if sub.TagPrefix == "" {
			used[sub.Id] = true
			continue
		}
		if m := defaultPrefixRe.FindStringSubmatch(sub.TagPrefix); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				used[n] = true
			}
		}
	}
	n := 1
	for used[n] {
		n++
	}
	return n
}

// nextDefaultSubPrefix builds the default "subN-" prefix for a new/edited
// subscription, picking the smallest free N (excludeId skips a subscription's
// own current prefix when editing).
func (s *OutboundSubscriptionService) nextDefaultSubPrefix(excludeId int) (string, error) {
	var subs []*model.OutboundSubscription
	if err := database.GetDB().Find(&subs).Error; err != nil {
		return "", err
	}
	return fmt.Sprintf("sub%d-", defaultPrefixNumber(subs, excludeId)), nil
}

func (s *OutboundSubscriptionService) Create(remark, rawURL, tagPrefix, userAgent string, enabled bool, updateInterval int, allowPrivate, prepend, allowInsecure bool) (*model.OutboundSubscription, error) {
	cleanURL, err := SanitizePublicHTTPURL(rawURL, allowPrivate)
	if err != nil {
		return nil, common.NewError("invalid subscription URL:", netsafe.WithoutRequestURL(err))
	}
	if cleanURL == "" {
		return nil, common.NewError("subscription URL is required")
	}
	if updateInterval <= 0 {
		updateInterval = 600
	}
	prefix := strings.TrimSpace(tagPrefix)
	if prefix == "" {
		prefix, err = s.nextDefaultSubPrefix(0)
		if err != nil {
			return nil, err
		}
	}
	// New subscriptions go to the end of the priority order.
	var last []int
	if err := database.GetDB().Model(&model.OutboundSubscription{}).Order("priority desc").Limit(1).Pluck("priority", &last).Error; err != nil {
		return nil, err
	}
	priority := 0
	if len(last) > 0 {
		priority = last[0] + 1
	}
	sub := &model.OutboundSubscription{
		Remark:         strings.TrimSpace(remark),
		Url:            cleanURL,
		Enabled:        enabled,
		AllowPrivate:   allowPrivate,
		AllowInsecure:  allowInsecure,
		UserAgent:      strings.TrimSpace(userAgent),
		Prepend:        prepend,
		Priority:       priority,
		TagPrefix:      prefix,
		UpdateInterval: updateInterval,
	}
	if err := database.GetDB().Create(sub).Error; err != nil {
		return nil, err
	}
	// GORM leaves a zero value out of the INSERT, and the column defaults to enabled.
	if !enabled {
		if err := database.GetDB().Model(sub).Update("enabled", false).Error; err != nil {
			return nil, err
		}
	}
	return sub, nil
}

// normalizedSubscriptionPrefix is what link.SuggestTag puts in front of every tag of the
// subscription: the prefix with one trailing dash, or nothing for a dash-only prefix.
func normalizedSubscriptionPrefix(subID int, tagPrefix string) string {
	prefix := strings.TrimSpace(tagPrefix)
	if prefix == "" {
		prefix = fmt.Sprintf("sub%d-", subID)
	}
	if p := strings.TrimSuffix(prefix, "-"); p != "" {
		return p + "-"
	}
	return ""
}

// Update updates editable fields.
func (s *OutboundSubscriptionService) Update(id int, remark, rawURL, tagPrefix, userAgent string, enabled bool, updateInterval int, allowPrivate, prepend, allowInsecure bool) error {
	sub, err := s.Get(id)
	if err != nil {
		return err
	}
	cleanURL, err := SanitizePublicHTTPURL(rawURL, allowPrivate)
	if err != nil {
		return common.NewError("invalid subscription URL:", netsafe.WithoutRequestURL(err))
	}
	if cleanURL == "" {
		return common.NewError("subscription URL is required")
	}
	if updateInterval <= 0 {
		updateInterval = 600
	}
	prefix := strings.TrimSpace(tagPrefix)
	if prefix == "" && sub.TagPrefix != "" {
		prefix, err = s.nextDefaultSubPrefix(sub.Id)
		if err != nil {
			return err
		}
	}
	oldEffective := normalizedSubscriptionPrefix(sub.Id, sub.TagPrefix)
	newEffective := normalizedSubscriptionPrefix(sub.Id, prefix)

	// Only the editable columns: a whole-row save would put back fetch results that a
	// refresh stored meanwhile, or re-create a row deleted meanwhile.
	updates := map[string]any{
		"remark":          strings.TrimSpace(remark),
		"url":             cleanURL,
		"enabled":         enabled,
		"allow_private":   allowPrivate,
		"allow_insecure":  allowInsecure,
		"user_agent":      strings.TrimSpace(userAgent),
		"prepend":         prepend,
		"tag_prefix":      prefix,
		"update_interval": updateInterval,
	}
	// The stored servers came from the old source; an unfetched row is due on the next run.
	if updates["url"] != sub.Url || updates["user_agent"] != sub.UserAgent {
		updates["last_updated"] = 0
	}
	if oldEffective != newEffective {
		s.rewriteStoredPrefix(sub, oldEffective, newEffective, updates)
	}
	return database.GetDB().Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).Updates(updates).Error
}

// rewriteStoredPrefix moves the stored tags and identities to the new prefix at edit time,
// so the panel shows them at once and the next refresh finds nothing stale to reuse.
func (s *OutboundSubscriptionService) rewriteStoredPrefix(sub *model.OutboundSubscription, oldPrefix, newPrefix string, updates map[string]any) {
	if strings.TrimSpace(sub.LinkIdentities) == "" && strings.TrimSpace(sub.LastFetchedOutbounds) == "" {
		return
	}
	externalUsed := s.reservedExternalTags(sub.Id)
	used := make(map[string]bool)
	renamed := make(map[string]string)

	allocate := func(oldTag string) string {
		if oldTag == "" {
			return ""
		}
		if mapped, ok := renamed[oldTag]; ok {
			return mapped
		}
		base := oldTag
		if strings.HasPrefix(oldTag, oldPrefix) {
			rest := strings.TrimPrefix(oldTag, oldPrefix)
			if rest != "" {
				base = newPrefix + rest
			}
		}
		final := base
		for k := 1; used[final] || externalUsed[final]; k++ {
			final = fmt.Sprintf("%s-%d", base, k)
		}
		used[final] = true
		renamed[oldTag] = final
		return final
	}

	if strings.TrimSpace(sub.LastFetchedOutbounds) != "" {
		var obs []any
		if json.Unmarshal([]byte(sub.LastFetchedOutbounds), &obs) == nil {
			for _, item := range obs {
				if m, ok := item.(map[string]any); ok {
					if t, _ := m["tag"].(string); t != "" {
						m["tag"] = allocate(t)
					}
				}
			}
			if b, err := json.Marshal(obs); err == nil {
				updates["last_fetched_outbounds"] = string(b)
			}
		}
	}
	if strings.TrimSpace(sub.LinkIdentities) != "" {
		var prev map[string]string
		if json.Unmarshal([]byte(sub.LinkIdentities), &prev) == nil {
			for id, t := range prev {
				if t != "" {
					prev[id] = allocate(t)
				}
			}
			if b, err := json.Marshal(prev); err == nil {
				updates["link_identities"] = string(b)
			}
		}
	}
}

// Delete removes a subscription.
func (s *OutboundSubscriptionService) Delete(id int) error {
	return database.GetDB().Delete(&model.OutboundSubscription{}, id).Error
}

// GetLastOutbounds returns the last successfully fetched outbounds for a subscription
// (as raw interface slice ready for JSON merge). Returns nil slice when none.
func (s *OutboundSubscriptionService) GetLastOutbounds(id int) ([]any, error) {
	sub, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(sub.LastFetchedOutbounds) == "" {
		return nil, nil
	}
	var arr []any
	if err := json.Unmarshal([]byte(sub.LastFetchedOutbounds), &arr); err != nil {
		return nil, err
	}
	return arr, nil
}

// Refresh fetches the subscription URL, parses the links, assigns stable tags,
// persists the results, and returns the generated outbounds.
func (s *OutboundSubscriptionService) Refresh(id int) ([]any, error) {
	sub, err := s.Get(id)
	if err != nil {
		return nil, err
	}
	outbounds, _, err := s.fetchAndStore(sub)
	return outbounds, err
}

// RefreshAllEnabled fetches due enabled subscriptions (lastUpdated + interval <= now),
// returning how many were refreshed and how many carried changed content.
func (s *OutboundSubscriptionService) RefreshAllEnabled() (refreshed, changed int, err error) {
	db := database.GetDB()
	var subs []*model.OutboundSubscription
	if err := db.Where("enabled = ?", true).Find(&subs).Error; err != nil {
		return 0, 0, err
	}
	now := time.Now().Unix()
	refreshed, changed = 0, 0
	for _, sub := range subs {
		due := sub.LastUpdated + int64(sub.UpdateInterval)
		if sub.LastUpdated == 0 || due <= now {
			if _, contentChanged, ferr := s.fetchAndStore(sub); ferr != nil {
				logger.Warningf("outbound sub %d (%s) refresh failed: %v", sub.Id, sub.Remark, ferr)
				// continue with others
			} else {
				refreshed++
				if contentChanged {
					changed++
				}
			}
		}
	}
	return refreshed, changed, nil
}

// subscriptionFetchClient builds the HTTP client used to fetch a subscription. Whoever connects also checks the
// address, on the connection it makes: this panel, or Xray when the panel is pinned to an outbound.
func (s *OutboundSubscriptionService) subscriptionFetchClient(timeout time.Duration, allowInsecure bool) *http.Client {
	bridge, err := s.settingService.PanelEgressProxyURL()
	if err != nil {
		return &http.Client{Timeout: timeout, Transport: refusedTransport{err}}
	}
	client := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{DialContext: netsafe.SSRFGuardedDialContext},
	}
	if bridge != "" {
		if client, err = netproxy.NewHTTPClient(bridge, timeout); err != nil {
			return &http.Client{Timeout: timeout, Transport: refusedTransport{err}}
		}
	}
	if transport, ok := client.Transport.(*http.Transport); ok {
		if bridge != "" {
			transport.DialContext = dialPublicEgress(transport.DialContext)
		}
		if allowInsecure {
			if transport.TLSClientConfig == nil {
				transport.TLSClientConfig = &tls.Config{}
			}
			transport.TLSClientConfig.InsecureSkipVerify = true
		}
	}
	return client
}

type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// dialPublicEgress sends a request through the bridge that reaches public addresses only, unless the request
// allows private ones: those take the panel's ordinary bridge.
func dialPublicEgress(ordinary dialContextFunc) dialContextFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if netsafe.AllowPrivateFromContext(ctx) {
			return ordinary(ctx, network, addr)
		}
		target, err := tuic.ParseAddress(addr)
		if err != nil {
			return nil, err
		}
		bridge := egressBridgeAddress(PanelEgressPublicInboundTag)
		if bridge == "" {
			return nil, ErrNodeEgressDown
		}
		return (&tuic.Relay{Addr: bridge}).DialTCP(ctx, PanelEgressPublicInboundTag, target)
	}
}

// subscriptionFetch is what one download of a subscription produces, before it is stored.
type subscriptionFetch struct {
	url        string
	links      int // readable links in the reply, refused ones included
	outbounds  []any
	identities string
	lastError  string
}

// fetchAndStore downloads a subscription, stores the result on its row, and
// reports whether the parsed outbounds differ from the stored column.
func (s *OutboundSubscriptionService) fetchAndStore(sub *model.OutboundSubscription) ([]any, bool, error) {
	readURL := sub.Url
	fetched, err := s.fetchOutbounds(sub)
	if err != nil {
		s.recordError(sub, err)
		return nil, false, err
	}
	// An empty body or a maintenance page answered with 200 must not remove working servers.
	// It is an answer all the same: the provider is asked again when the interval has passed.
	if fetched.links == 0 {
		if err := storeFetch(sub, readURL, map[string]any{
			"last_updated": time.Now().Unix(),
			"last_error":   errOutboundSubscriptionHoldsNoLink.Error(),
		}); err != nil {
			return nil, false, err
		}
		return nil, false, errOutboundSubscriptionHoldsNoLink
	}
	obsJSON, err := json.Marshal(fetched.outbounds)
	if err != nil {
		s.recordError(sub, err)
		return nil, false, err
	}
	changed := !storedOutboundsUnchanged(sub.LastFetchedOutbounds, obsJSON)
	updates := map[string]any{
		"url":          fetched.url,
		"last_updated": time.Now().Unix(),
		"last_error":   common.TruncateStatusText(fetched.lastError),
	}
	// Config generation reads only last_fetched_outbounds, so an identical parse
	// must not rewrite content or re-queue reconciliation.
	if changed {
		updates["last_fetched_outbounds"] = string(obsJSON)
	}
	// The identity map only drives tag stability: a link's identity can change while
	// its outbound stays identical, and the next real change must still reuse its tag.
	if changed || strings.TrimSpace(fetched.identities) != strings.TrimSpace(sub.LinkIdentities) {
		updates["link_identities"] = fetched.identities
	}
	if err := storeFetch(sub, readURL, updates); err != nil {
		return nil, false, err
	}
	return fetched.outbounds, changed, nil
}

// storeFetch writes only the fetch's own columns, and only while the row still holds the snapshot
// and fetch inputs this fetch was built from: an edit, delete or refresh must win.
func storeFetch(sub *model.OutboundSubscription, readURL string, updates map[string]any) error {
	res := database.GetDB().Model(&model.OutboundSubscription{}).
		Where("id = ? AND url = ?", sub.Id, readURL).
		// COALESCE: legacy rows hold NULL until the first successful fetch stores them.
		Where("COALESCE(last_fetched_outbounds,'') = ? AND COALESCE(link_identities,'') = ?", sub.LastFetchedOutbounds, sub.LinkIdentities).
		Where("COALESCE(tag_prefix,'') = ? AND COALESCE(user_agent,'') = ?", sub.TagPrefix, sub.UserAgent).
		Where("COALESCE(allow_private,false) = ? AND COALESCE(allow_insecure,false) = ?", sub.AllowPrivate, sub.AllowInsecure).
		Updates(updates)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return common.NewError("subscription was deleted, pointed at another URL, reconfigured, or refreshed concurrently during the fetch")
	}
	return nil
}

// storedOutboundsUnchanged reports whether a fresh parse reproduces the stored column:
// byte-equal canonical output wins; else both sides parse with UseNumber (""/"null"/"[]" empty).
func storedOutboundsUnchanged(stored string, freshJSON []byte) bool {
	// Both sides are this code's own deterministic json.Marshal output: equal bytes
	// are equal documents, and only differing pairs need the canonical compare.
	trimmed := strings.Trim(stored, " \t\r\n") // only JSON whitespace is ignorable; an NBSP-prefixed column is corrupt, not blank.
	if bytes.Equal([]byte(trimmed), freshJSON) {
		return true
	}
	var freshCanonical []any
	freshDecoder := json.NewDecoder(bytes.NewReader(freshJSON))
	freshDecoder.UseNumber()
	if err := freshDecoder.Decode(&freshCanonical); err != nil {
		return false
	}
	var trailing any
	// A second decode must end in io.EOF: a stray ] or } after the document must
	// not pose as the end and defeat the rewrite self-heal.
	if err := freshDecoder.Decode(&trailing); err != io.EOF {
		return false
	}
	var storedCanonical []any
	if trimmed == "" {
		storedCanonical = nil
	} else {
		storedDecoder := json.NewDecoder(strings.NewReader(trimmed))
		storedDecoder.UseNumber()
		if err := storedDecoder.Decode(&storedCanonical); err != nil {
			return false
		}
		if err := storedDecoder.Decode(&trailing); err != io.EOF {
			return false
		}
	}
	return slices.EqualFunc(storedCanonical, freshCanonical, func(a, b any) bool {
		return reflect.DeepEqual(a, b)
	})
}

// Preview downloads and parses a subscription URL without storing anything.
func (s *OutboundSubscriptionService) Preview(rawURL, userAgent string, allowPrivate, allowInsecure bool) ([]any, error) {
	prefix, err := s.nextDefaultSubPrefix(0)
	if err != nil {
		return nil, err
	}
	fetched, err := s.fetchOutbounds(&model.OutboundSubscription{
		Url: rawURL, UserAgent: userAgent, AllowPrivate: allowPrivate, AllowInsecure: allowInsecure, TagPrefix: prefix,
	})
	if err != nil {
		return nil, err
	}
	return fetched.outbounds, nil
}

// fetchOutbounds does the network, parse, filter and tag-stability work for sub.
func (s *OutboundSubscriptionService) fetchOutbounds(sub *model.OutboundSubscription) (*subscriptionFetch, error) {
	// Re-sanitize on every fetch (handles legacy rows + defense in depth against
	// any direct DB tampering). Private targets are blocked unless this
	// subscription was explicitly created with AllowPrivate.
	cleanURL, err := SanitizePublicHTTPURL(sub.Url, sub.AllowPrivate)
	if err != nil {
		return nil, netsafe.WithoutRequestURL(err)
	}
	if cleanURL == "" {
		return nil, common.NewError("subscription has no valid URL")
	}

	client := s.subscriptionFetchClient(30*time.Second, sub.AllowInsecure)
	// The transport lives for this fetch only; left alone, the provider decides how long
	// the connections it parks stay open.
	defer client.CloseIdleConnections()
	// Re-validate every redirect hop: the initial host is checked above, but a
	// redirect could still point at a private/internal address (SSRF). Cap the
	// redirect chain as well.
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if sub.AllowPrivate {
			return nil
		}
		ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
		defer cancel()
		return rejectPrivateHost(ctx, req.URL.Hostname())
	}

	reqCtx := netsafe.ContextWithAllowPrivate(context.Background(), sub.AllowPrivate)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, cleanURL, nil)
	if err != nil {
		return nil, netsafe.WithoutRequestURL(err)
	}
	userAgent := strings.TrimSpace(sub.UserAgent)
	if userAgent == "" {
		userAgent = defaultOutboundSubscriptionUserAgent
	}
	req.Header.Set("User-Agent", userAgent)
	// A 3x-ui donor with an HWID limit answers 404 when the header is empty (#6574).
	if hwid := ExternalSubscriptionHwid(); hwid != "" {
		req.Header.Set("X-HWID", hwid)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, netsafe.WithoutRequestURL(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("http %d", resp.StatusCode)
	}
	body, err := readBoundedOutboundSubscriptionBody(resp.Body)
	if err != nil {
		return nil, err
	}

	parsed, identities, err := link.ParseSubscriptionBody(body)
	if err != nil {
		return nil, err
	}

	prevTagByIndex := map[int]string{}
	if strings.TrimSpace(sub.LastFetchedOutbounds) != "" {
		var prevObs []any
		if json.Unmarshal([]byte(sub.LastFetchedOutbounds), &prevObs) == nil {
			for i, o := range prevObs {
				if m, ok := o.(map[string]any); ok {
					if tag, _ := m["tag"].(string); tag != "" {
						prevTagByIndex[i] = tag
					}
				}
			}
		}
	}
	prev := storedIdentityTags(sub.LinkIdentities, prevTagByIndex)

	// Drop refused and core-rejected links before tagging: prevTagByIndex indexes the
	// persisted (filtered) list, so positions must be counted in that same list.
	var dropped []string
	ownPorts := xrayOwnPorts()
	xmcBudget := maxSubscriptionXMCMasks
	keptLinks, keptIdentities := parsed[:0], identities[:0]
	for i, ob := range parsed {
		reason := internalDialTarget(map[string]any(ob), sub.AllowPrivate, ownPorts)
		if reason == "" && !spendXMCBudget(map[string]any(ob), &xmcBudget) {
			reason = fmt.Sprintf("the subscription uses more than %d xmc masks", maxSubscriptionXMCMasks)
		}
		if reason != "" {
			logger.Warningf("outbound sub %d: dropping outbound %.64q: %s", sub.Id, ob["tag"], reason)
			dropped = append(dropped, fmt.Sprintf("%.64s: %s", ob["tag"], reason))
			continue
		}
		forceUserspaceWireguard(map[string]any(ob))
		if _, rejected := filterOutboundsRejectedByCore(fmt.Sprintf("outbound sub %d", sub.Id), []any{map[string]any(ob)}); len(rejected) > 0 {
			dropped = append(dropped, rejected...)
			continue
		}
		keptLinks = append(keptLinks, ob)
		keptIdentities = append(keptIdentities, identities[i])
	}

	// Identity reuse, positional fallback, then a fresh allocation; tags stay unique in the
	// batch and against the template and the other subscriptions.
	var externalUsed map[string]bool
	if sub.Id > 0 {
		externalUsed = s.reservedExternalTags(sub.Id)
	}
	adoptRenamedCiphers(prev, keptIdentities, prevTagByIndex)
	assigned := assignStableTagsWithExternal(keptLinks, keptIdentities, prev, prevTagByIndex, sub.Id, sub.TagPrefix, externalUsed)

	// Persist identities for next time
	newIdent := map[string]string{}
	for i, id := range keptIdentities {
		newIdent[id] = assigned[i]
	}
	identJSON, _ := json.Marshal(newIdent)

	kept := make([]any, len(keptLinks))
	for i := range keptLinks {
		kept[i] = map[string]any(keptLinks[i])
	}

	fetched := &subscriptionFetch{url: cleanURL, links: len(parsed), outbounds: kept, identities: string(identJSON)}
	if len(dropped) > 0 {
		fetched.lastError = fmt.Sprintf("dropped %d outbound(s): %s", len(dropped), dropped[0])
	}
	if len(parsed) >= link.MaxSubscriptionOutbounds {
		fetched.lastError = strings.TrimPrefix(fetched.lastError+"; ", "; ") +
			fmt.Sprintf("only the first %d links of the document are loaded", link.MaxSubscriptionOutbounds)
	}
	return fetched, nil
}

// maxSubscriptionXMCMasks bounds the RSA keys one subscription costs the core per build;
// the masks can be spread over links, so a per-stream cap alone does not bound it.
const maxSubscriptionXMCMasks = 64

func spendXMCBudget(outbound any, budget *int) bool {
	ob, ok := outbound.(map[string]any)
	if !ok {
		return true
	}
	stream, err := json.Marshal(ob["streamSettings"])
	if err != nil {
		return true
	}
	n := xray.CountXMCMasks(stream)
	if n > *budget {
		return false
	}
	*budget -= n
	return true
}

// forceUserspaceWireguard keeps a provider's wireguard fields off the host: the kernel
// TUN path would install its addresses and routes on the panel's machine.
func forceUserspaceWireguard(outbound any) {
	ob, ok := outbound.(map[string]any)
	if !ok {
		return
	}
	if protocol, _ := ob["protocol"].(string); !strings.EqualFold(protocol, "wireguard") {
		return
	}
	if settings, ok := ob["settings"].(map[string]any); ok {
		settings["noKernelTun"] = true
	} else {
		ob["settings"] = map[string]any{"noKernelTun": true}
	}
}

func (s *OutboundSubscriptionService) recordError(sub *model.OutboundSubscription, err error) {
	sub.LastError = common.TruncateStatusText(err.Error())
	_ = database.GetDB().Model(sub).Update("last_error", sub.LastError).Error
}

// storedIdentityTags reads the tag of each link identity, moving identities an older release stored
// to their current form. Ones that then coincide are numbered in list order, as the parser does.
func storedIdentityTags(raw string, tagByIndex map[int]string) map[string]string {
	tags := map[string]string{}
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &tags) != nil {
		return map[string]string{}
	}
	outdated := map[string]string{} // tag -> current identity
	for stored, tag := range tags {
		if current, ok := link.OutdatedIdentity(stored); ok {
			outdated[tag] = current
			delete(tags, stored)
		}
	}
	seen := map[string]int{}
	for _, i := range slices.Sorted(maps.Keys(tagByIndex)) {
		if current, ok := outdated[tagByIndex[i]]; ok {
			tags[link.RepeatedIdentity(current, seen[current])] = tagByIndex[i]
			seen[current]++
		}
	}
	return tags
}

// adoptRenamedCiphers finds the tag of a shadowsocks server whose provider now gives its cipher another
// name. Identities stay stored as the links write them, so that an older release still finds them.
func adoptRenamedCiphers(tags map[string]string, identities []string, tagByIndex map[int]string) {
	held := map[string]bool{}
	for _, identity := range identities {
		held[tags[identity]] = true
	}
	free := map[string][]string{} // tags no link claims, by server and in list order
	identityOf := make(map[string]string, len(tags))
	for identity, tag := range tags {
		identityOf[tag] = identity
	}
	for _, i := range slices.Sorted(maps.Keys(tagByIndex)) {
		tag := tagByIndex[i]
		if server, ok := link.ShadowsocksServer(identityOf[tag]); ok && !held[tag] {
			free[server] = append(free[server], tag)
		}
	}
	for _, identity := range identities {
		server, ok := link.ShadowsocksServer(identity)
		if _, known := tags[identity]; known || !ok || len(free[server]) == 0 {
			continue
		}
		tags[identity], free[server] = free[server][0], free[server][1:]
	}
}

// assignStableTags keeps a server's tag while its link identity holds, so rules naming the tag
// keep working: the tag of the same identity, else of the same position, else a fresh one.
func assignStableTags(parsed []link.Outbound, identities []string, prev map[string]string, prevTagByIndex map[int]string, subID int, tagPrefix string) []string {
	return assignStableTagsWithExternal(parsed, identities, prev, prevTagByIndex, subID, tagPrefix, nil)
}

func assignStableTagsWithExternal(parsed []link.Outbound, identities []string, prev map[string]string, prevTagByIndex map[int]string, subID int, tagPrefix string, externalUsed map[string]bool) []string {
	prefix := tagPrefix
	if prefix == "" {
		prefix = fmt.Sprintf("sub%d-", subID)
	}
	expectedPrefix := normalizedSubscriptionPrefix(subID, prefix)

	reservedStableTags := map[string]bool{}
	for i := range parsed {
		if i < len(identities) && prev[identities[i]] != "" {
			tag := prev[identities[i]]
			if strings.HasPrefix(tag, expectedPrefix) && !externalUsed[tag] {
				reservedStableTags[tag] = true
			}
		}
	}

	used := map[string]bool{} // uniqueness within this refresh batch
	assigned := make([]string, len(parsed))
	for i := range parsed {
		id := ""
		if i < len(identities) {
			id = identities[i]
		}
		candidate := ""
		identityTag := ""
		if old, ok := prev[id]; ok && old != "" && strings.HasPrefix(old, expectedPrefix) {
			candidate = old
			identityTag = old
		}
		if candidate == "" {
			// try to reuse by rough positional match from previous fetch (best effort)
			if old, ok := prevTagByIndex[i]; ok && old != "" && strings.HasPrefix(old, expectedPrefix) && !reservedStableTags[old] {
				candidate = old
			}
		}
		if candidate == "" {
			// fresh allocation
			remark := ""
			if m, ok := parsed[i]["tag"].(string); ok {
				remark = m
			}
			candidate = link.SuggestTag(prefix, remark, i)
		}
		// ensure uniqueness inside this batch and against template / other subscriptions
		final := candidate
		for k := 1; used[final] || externalUsed[final] || (reservedStableTags[final] && final != identityTag); k++ {
			final = fmt.Sprintf("%s-%d", candidate, k)
		}
		used[final] = true
		assigned[i] = final

		// write back the tag into the outbound
		parsed[i]["tag"] = final
	}
	return assigned
}

// templateOutboundTags is the set of tags the stored Xray template's own outbounds use.
func (s *OutboundSubscriptionService) templateOutboundTags() map[string]bool {
	tpl, _ := s.settingService.GetXrayConfigTemplate()
	return templateOutboundTags(tpl)
}

func templateOutboundTags(tpl string) map[string]bool {
	used := make(map[string]bool)
	var cfg xray.Config
	if err := json.Unmarshal([]byte(tpl), &cfg); err != nil || len(cfg.OutboundConfigs) == 0 {
		return used
	}
	for _, outbound := range readOutboundTargets(cfg.OutboundConfigs) {
		if outbound.Tag != "" {
			used[outbound.Tag] = true
		}
	}
	return used
}

// reservedExternalTags is every tag the template and the other subscriptions hold, so a
// refresh or prefix edit stores tags that already collide with none of them.
func (s *OutboundSubscriptionService) reservedExternalTags(excludeSubID int) map[string]bool {
	used := s.templateOutboundTags()
	db := database.GetDB()
	if db == nil {
		return used
	}
	var subs []*model.OutboundSubscription
	if err := db.Where("id <> ?", excludeSubID).Order("priority asc, id asc").Find(&subs).Error; err != nil {
		return used
	}
	for _, sub := range subs {
		if strings.TrimSpace(sub.LastFetchedOutbounds) == "" {
			continue
		}
		var arr []any
		if json.Unmarshal([]byte(sub.LastFetchedOutbounds), &arr) != nil {
			continue
		}
		for _, item := range arr {
			if ob, ok := item.(map[string]any); ok {
				if tag, _ := ob["tag"].(string); tag != "" {
					used[tag] = true
				}
			}
		}
	}
	return used
}

// dedupeSubscriptionOutboundList gives a colliding outbound a "-N" tag on a copy; Xray
// refuses to start on a duplicate tag ("existing tag found").
func dedupeSubscriptionOutboundList(list []any, usedTags map[string]bool) []any {
	out := make([]any, len(list))
	for i, item := range list {
		ob, ok := item.(map[string]any)
		if !ok {
			out[i] = item
			continue
		}
		tag, _ := ob["tag"].(string)
		if tag == "" {
			out[i] = item
			continue
		}
		if !usedTags[tag] {
			usedTags[tag] = true
			out[i] = item
			continue
		}
		cloned := make(map[string]any, len(ob))
		for k, v := range ob {
			cloned[k] = v
		}
		final := tag
		for k := 1; usedTags[final]; k++ {
			final = fmt.Sprintf("%s-%d", tag, k)
		}
		usedTags[final] = true
		cloned["tag"] = final
		logger.Debugf("outbound subscription tag %q collides with an existing outbound, renamed to %q", tag, final)
		out[i] = cloned
	}
	return out
}

// AllActiveOutbounds returns the concatenation of the last-fetched outbounds
// for every enabled subscription. This is the set that should be merged into
// the final Xray config.
func (s *OutboundSubscriptionService) AllActiveOutbounds() ([]any, error) {
	prepend, appendList, err := s.ActiveOutboundsSplit()
	if err != nil {
		return nil, err
	}
	return append(prepend, appendList...), nil
}

// RunningAmneziaWGOutbounds returns the amneziawg outbounds the generated config bridges, under
// their final tags. The AmneziaWG job calls it every tick, so it reads the kept projection.
func (s *OutboundSubscriptionService) RunningAmneziaWGOutbounds() ([]json.RawMessage, error) {
	reach, err := currentOutboundReach()
	if err != nil {
		return nil, err
	}
	var outbounds []json.RawMessage
	if len(reach.outbounds) > 0 {
		if err := json.Unmarshal(reach.outbounds, &outbounds); err != nil {
			return nil, err
		}
	}
	return slices.DeleteFunc(outbounds, func(raw json.RawMessage) bool {
		return !amneziawg.IsAmneziaWGOutbound(raw)
	}), nil
}

// ActiveOutboundsSplit returns the active subscription outbounds split into those
// that should be placed BEFORE the manual template outbounds (Prepend) and those
// placed AFTER. Within each group, subscriptions are ordered by Priority (then id)
// so the admin can control the merged order.
func (s *OutboundSubscriptionService) ActiveOutboundsSplit() (prepend []any, appendList []any, err error) {
	template, _ := s.settingService.GetXrayConfigTemplate()
	return activeOutboundsSplitOn(database.GetDB(), template)
}

func activeOutboundsSplitOn(db *gorm.DB, template string) (prepend []any, appendList []any, err error) {
	var subs []*model.OutboundSubscription
	if err := db.Where("enabled = ?", true).Order("priority asc, id asc").Find(&subs).Error; err != nil {
		return nil, nil, err
	}
	ownPorts := xrayPortsFromTemplate(template)
	for _, sub := range subs {
		xmcBudget := maxSubscriptionXMCMasks
		if strings.TrimSpace(sub.LastFetchedOutbounds) == "" {
			continue
		}
		// Heal legacy stored VLESS testseed entries on raw bytes before map decoding.
		sanitized, healedTags := xray.SanitizeVLESSOutboundsTestseed([]byte(sub.LastFetchedOutbounds))
		for _, tag := range healedTags {
			logger.Warningf("outbound sub %d: dropping invalid VLESS testseed on stored outbound %q so Xray-core falls back to defaults", sub.Id, tag)
		}
		var arr []any
		if err := json.Unmarshal(sanitized, &arr); err != nil {
			logger.Warningf("outbound sub %d has corrupt LastFetchedOutbounds: %v", sub.Id, err)
			continue
		}
		outboundcompat.UpgradeAll(arr, outboundcompat.Upgrade)
		// Rows stored before the fetch refused these, or while allowPrivate was on.
		arr = slices.DeleteFunc(arr, func(ob any) bool {
			reason := internalDialTarget(ob, sub.AllowPrivate, ownPorts)
			if reason == "" && !spendXMCBudget(ob, &xmcBudget) {
				reason = "over the subscription's xmc mask budget"
			}
			if reason != "" {
				logger.Warningf("outbound sub %d: dropping a stored outbound: %s", sub.Id, reason)
			}
			return reason != ""
		})
		for _, ob := range arr {
			forceUserspaceWireguard(ob)
			// The panel's own switch: a provider's copy of it must not read as disabled here.
			if outbound, ok := ob.(map[string]any); ok {
				delete(outbound, "enabled")
				if stream, ok := outbound["streamSettings"].(map[string]any); ok {
					normalizeStreamSocketMask(stream)
				}
			}
		}
		arr, _ = filterOutboundsRejectedByCore(fmt.Sprintf("outbound sub %d", sub.Id), arr)
		if sub.Prepend {
			prepend = append(prepend, arr...)
		} else {
			appendList = append(appendList, arr...)
		}
	}
	usedTags := templateOutboundTags(template)
	prepend = dedupeSubscriptionOutboundList(prepend, usedTags)
	appendList = dedupeSubscriptionOutboundList(appendList, usedTags)
	return prepend, appendList, nil
}

// Move shifts a subscription one step up or down in the priority order and
// re-normalizes all priorities to a 0..n-1 sequence.
func (s *OutboundSubscriptionService) Move(id int, up bool) error {
	db := database.GetDB()
	var subs []*model.OutboundSubscription
	if err := db.Order("priority asc, id asc").Find(&subs).Error; err != nil {
		return err
	}
	idx := -1
	for i, sub := range subs {
		if sub.Id == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		return common.NewError("subscription not found")
	}
	swap := idx + 1
	if up {
		swap = idx - 1
	}
	if swap < 0 || swap >= len(subs) {
		return nil // already at the edge
	}
	subs[idx], subs[swap] = subs[swap], subs[idx]
	for i, sub := range subs {
		if sub.Priority != i {
			if err := db.Model(sub).Update("priority", i).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// OutboundTags returns the tags of outbounds, for selectors that need no full objects.
func OutboundTags(outbounds []any) []string {
	tags := make([]string, 0, len(outbounds))
	for _, o := range outbounds {
		if m, ok := o.(map[string]any); ok {
			if t, _ := m["tag"].(string); t != "" {
				tags = append(tags, t)
			}
		}
	}
	return tags
}

// xrayOwnPorts lists the ports of Xray's gRPC API and metrics listeners, which ask
// for no credentials: being reachable from loopback only is their whole protection.
func xrayOwnPorts() []string {
	tmpl, _ := (&SettingService{}).GetXrayConfigTemplate()
	return xrayPortsFromTemplate(tmpl)
}

func xrayPortsFromTemplate(tmpl string) []string {
	ports := []string{strconv.Itoa(templateAPIPort(tmpl))}
	metrics, _ := templateMetricsListen(tmpl)
	if _, port, err := net.SplitHostPort(metrics); err == nil {
		ports = append(ports, port)
	}
	return ports
}

// internalDialTarget says why a subscription outbound must not be loaded, or "".
func internalDialTarget(outbound any, allowPrivate bool, ownPorts []string) string {
	if reason := internalKeyTarget(outbound, allowPrivate, ownPorts); reason != "" {
		return reason
	}
	ob, _ := outbound.(map[string]any)
	stream, err := json.Marshal(ob["streamSettings"])
	if err != nil {
		return "its stream settings cannot be read"
	}
	targets := xray.ReadStreamTargets(stream)
	for _, server := range targets.Servers {
		if reason := internalServer(server, allowPrivate, ownPorts); reason != "" {
			return reason
		}
	}
	if allowPrivate {
		return ""
	}
	if targets.MapsRouterPort {
		return "it opens a port on the local router and allowPrivate is off"
	}
	for _, network := range targets.Networks {
		if netsafe.HoldsBlockedIP(network) {
			return fmt.Sprintf("it connects to the private/internal network %s and allowPrivate is off", network)
		}
	}
	return ""
}

// internalServer judges one server, with or without a port, that the core would connect to.
func internalServer(server string, allowPrivate bool, ownPorts []string) string {
	if _, port, err := net.SplitHostPort(strings.TrimSpace(server)); err == nil {
		// A dialer reads "+80" and "080" as 80.
		if number, err := strconv.Atoi(port); err == nil && slices.Contains(ownPorts, strconv.Itoa(number)) {
			return "its port belongs to Xray's own API or metrics listener"
		}
	}
	if !allowPrivate && namesInternalHost(server) {
		return fmt.Sprintf("it connects to the private/internal address %.64q and allowPrivate is off", server)
	}
	return ""
}

// internalKeyTarget looks at the outbound's own servers. Keys match at any depth (xhttp
// downloadSettings is a second server) and case-folded like the core.
func internalKeyTarget(outbound any, allowPrivate bool, ownPorts []string) string {
	switch v := outbound.(type) {
	case map[string]any:
		for key, child := range v {
			text, isText := child.(string)
			switch {
			case strings.EqualFold(key, "port"):
				// A public name may resolve to loopback by dial time, so the port alone decides.
				if slices.Contains(ownPorts, fmt.Sprint(child)) {
					return "its port belongs to Xray's own API or metrics listener"
				}
			case strings.EqualFold(key, "addressPortStrategy"):
				if text != "" && !strings.EqualFold(text, "none") {
					return "addressPortStrategy takes its server from DNS records"
				}
			case strings.EqualFold(key, "address"), strings.EqualFold(key, "endpoint"):
				// WireGuard's settings.address is a list of tunnel addresses, never dialled.
				if !isText {
					break
				}
				if reason := internalServer(text, allowPrivate, ownPorts); reason != "" {
					return reason
				}
			}
			if reason := internalKeyTarget(child, allowPrivate, ownPorts); reason != "" {
				return reason
			}
		}
	case []any:
		for _, child := range v {
			if reason := internalKeyTarget(child, allowPrivate, ownPorts); reason != "" {
				return reason
			}
		}
	}
	return ""
}

// namesInternalHost reports whether host, with or without a port, names this host or
// its network once xray-core and Go's dialer have read it.
func namesInternalHost(host string) bool {
	host = strings.TrimSpace(host)
	// Reject socket-like paths and abstract socket names as defense in depth,
	// independent of which address forms the downstream dialer supports.
	if host == "" || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") ||
		strings.ContainsAny(host, "/\\") {
		return true
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[] ")
	host, _, _ = strings.Cut(host, "%")
	if ip := net.ParseIP(host); ip != nil {
		return isBlockedIP(ip)
	}
	// Classify legacy IPv4 forms used by libc resolvers as defense in depth
	// (e.g. 127.1, 0177.0.0.1, 0x7f.0.0.1, 169.254.43518, 2130706433).
	if ip, ok := parseLegacyIPv4(host); ok {
		return isBlockedIP(ip)
	}
	// An empty host is the local system and a name without a dot comes from
	// /etc/hosts or the search domain ("env:" has none either).
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return !strings.Contains(host, ".") || host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// parseLegacyIPv4 classifies shorthand, octal, hex and integer IPv4 forms
// for defense-in-depth blocking of internal addresses.
func parseLegacyIPv4(s string) (net.IP, bool) {
	if s == "" || strings.Contains(s, "_") {
		return nil, false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" || strings.HasPrefix(p, "+") || strings.HasPrefix(p, "-") {
			return nil, false
		}
		base := 10
		if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
			base, p = 16, p[2:]
		} else if len(p) > 1 && p[0] == '0' {
			base = 8
		}
		v, err := strconv.ParseUint(p, base, 32)
		if err != nil {
			return nil, false
		}
		vals[i] = v
	}
	var addr uint32
	switch len(vals) {
	case 1:
		addr = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xff || vals[3] > 0xff {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return net.IPv4(byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr)), true
}
