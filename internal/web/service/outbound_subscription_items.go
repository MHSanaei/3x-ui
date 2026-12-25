package service

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/util/link"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service/outbound"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// SubscriptionItem names one imported outbound for the panel. Issue says why it has no switch.
type SubscriptionItem struct {
	SubscriptionId int    `json:"subscriptionId"`
	Key            string `json:"key,omitempty"`
	Issue          string `json:"issue,omitempty"`
}

// UnlistedItem is a disabled outbound that the provider does not list now. Its tag stays reserved
// until it is enabled.
type UnlistedItem struct {
	SubscriptionItem
	Tag string `json:"tag"`
}

const (
	// itemUnknown: no stored identity belongs to the outbound, as in a row an old release fetched.
	itemUnknown = "unknown"
	// itemRepeated: the provider lists the same identity more than once.
	itemRepeated = "repeated"
)

// SubscriptionSwitch turns one imported outbound on or off.
type SubscriptionSwitch struct {
	SubscriptionId int    `json:"subscriptionId"`
	Key            string `json:"key"`
	Enabled        bool   `json:"enabled"`
}

// ParseSubscriptionSwitches reads the optional form field; an empty one changes nothing.
func ParseSubscriptionSwitches(raw string) ([]SubscriptionSwitch, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var switches []SubscriptionSwitch
	if err := json.Unmarshal([]byte(raw), &switches); err != nil {
		return nil, common.NewError("invalid subscription outbound switches:", err)
	}
	return switches, nil
}

// heldItem keeps an item's tag: the admin disabled the item, or it left the provider's list
// while traffic was pinned to it.
type heldItem struct {
	Tag      string `json:"tag"`
	Disabled bool   `json:"disabled,omitempty"`
}

func readHeldItems(raw string) (map[string]heldItem, error) {
	held := map[string]heldItem{}
	if strings.TrimSpace(raw) == "" {
		return held, nil
	}
	if err := json.Unmarshal([]byte(raw), &held); err != nil {
		return nil, fmt.Errorf("the subscription's disabled outbounds are unreadable: %w", err)
	}
	return held, nil
}

func encodeHeldItems(held map[string]heldItem) string {
	if len(held) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(held)
	return string(encoded)
}

// itemKey hides the identity, which holds the link's credentials.
func itemKey(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:16])
}

type itemIdentity struct {
	key string
	// exact also tells the copies of a repeated link apart.
	exact    string
	repeated bool
}

// itemIdentities maps each stored tag to its item, leaving out a tag that does not name exactly one.
func itemIdentities(sub *model.OutboundSubscription, stored []any) map[string]itemIdentity {
	var tagOf map[string]string
	if json.Unmarshal([]byte(sub.LinkIdentities), &tagOf) != nil {
		return nil
	}
	copies, claims, listed := map[string]int{}, map[string]int{}, map[string]int{}
	for identity, tag := range tagOf {
		base, _ := link.SplitRepeatedIdentity(identity)
		copies[base]++
		claims[tag]++
	}
	for _, item := range stored {
		listed[stringField(item, "tag")]++
	}
	items := make(map[string]itemIdentity, len(tagOf))
	for identity, tag := range tagOf {
		if tag == "" || claims[tag] != 1 || listed[tag] != 1 {
			continue
		}
		base, repeated := link.SplitRepeatedIdentity(identity)
		items[tag] = itemIdentity{key: itemKey(base), exact: itemKey(identity), repeated: repeated || copies[base] > 1}
	}
	return items
}

// subscribedOutbounds is what the subscriptions add to a config, under their final tags. An
// outbound the admin disabled carries the same `enabled: false` as one of the template.
type subscribedOutbounds struct {
	prepend, appended []any
	// items says which item each outbound of prepend and then appended is.
	items []SubscriptionItem
	// owners tells the items behind the tags apart, the held ones included.
	owners   map[string]string
	unlisted []UnlistedItem
	// missing are tags that only a pin still depends on.
	missing []string
}

func (s subscribedOutbounds) all() []any { return slices.Concat(s.prepend, s.appended) }

func (s subscribedOutbounds) hasDisabled() bool {
	return len(s.unlisted) > 0 || slices.ContainsFunc(s.all(), func(item any) bool {
		ob, _ := item.(map[string]any)
		return ob["enabled"] == false
	})
}

// mergeInto adds the outbounds to cfg and takes the disabled ones out again, in that order, so
// that their tags stay reserved. It returns every disabled tag, or nil when nothing is disabled.
func (s subscribedOutbounds) mergeInto(cfg *xray.Config, disabled map[string]bool) map[string]bool {
	mergeSubscriptionOutbounds(cfg, s.prepend, s.appended)
	if !s.hasDisabled() {
		return disabled
	}
	all := map[string]bool{}
	maps.Copy(all, disabled)
	maps.Copy(all, dropDisabledOutbounds(cfg))
	for _, item := range s.unlisted {
		all[item.Tag] = true
	}
	return all
}

// markItems switches the disabled outbounds of one subscription off and returns every item in
// the order of outbounds. What is held but not listed goes to unlisted or missing.
func (s *subscribedOutbounds) markItems(sub *model.OutboundSubscription, stored, outbounds []any) ([]SubscriptionItem, []string, error) {
	held, err := readHeldItems(sub.HeldItems)
	if err != nil {
		return nil, nil, fmt.Errorf("outbound subscription %d: %w", sub.Id, err)
	}
	identities := itemIdentities(sub, stored)
	items := make([]SubscriptionItem, len(outbounds))
	owners := make([]string, len(outbounds))
	listed := map[string]bool{}
	for i, item := range outbounds {
		items[i].SubscriptionId = sub.Id
		ob, _ := item.(map[string]any)
		identity, known := identities[stringField(item, "tag")]
		if !known {
			items[i].Issue = itemUnknown
			owners[i] = contentOwner(ob)
			continue
		}
		items[i].Key = identity.key
		if identity.repeated {
			items[i].Issue = itemRepeated
		}
		owners[i] = itemOwner(sub.Id, identity.exact)
		listed[identity.key] = true
		if held[identity.key].Disabled {
			ob["enabled"] = false
		}
	}
	for _, key := range slices.Sorted(maps.Keys(held)) {
		// The refresh that lists a missing item again ends its hold, so one that is held is missing.
		if held[key].Disabled && listed[key] {
			continue
		}
		if held[key].Disabled && sub.Enabled {
			s.unlisted = append(s.unlisted, UnlistedItem{SubscriptionItem{SubscriptionId: sub.Id, Key: key}, held[key].Tag})
		} else {
			s.missing = append(s.missing, held[key].Tag)
		}
		s.owners[held[key].Tag] = itemOwner(sub.Id, key)
	}
	return items, owners, nil
}

func itemOwner(subID int, key string) string { return fmt.Sprintf("subscription %d %s", subID, key) }

func contentOwner(ob map[string]any) string {
	content := maps.Clone(ob)
	delete(content, "tag")
	encoded, _ := json.Marshal(content)
	return "subscription " + string(encoded)
}

// applySubscriptionSwitches stores the switches. Only an item the provider lists exactly once can
// be disabled; enabling works for every item that is held.
func applySubscriptionSwitches(tx *gorm.DB, switches []SubscriptionSwitch) error {
	bySub := map[int][]SubscriptionSwitch{}
	for _, change := range switches {
		bySub[change.SubscriptionId] = append(bySub[change.SubscriptionId], change)
	}
	for _, id := range slices.Sorted(maps.Keys(bySub)) {
		var sub model.OutboundSubscription
		if err := tx.First(&sub, id).Error; database.IsNotFound(err) {
			return common.NewErrorf("outbound subscription %d no longer exists; reload the page", id)
		} else if err != nil {
			return err
		}
		held, err := readHeldItems(sub.HeldItems)
		if err != nil {
			return err
		}
		var stored []any
		_ = json.Unmarshal([]byte(sub.LastFetchedOutbounds), &stored)
		listed := map[string]heldItem{}
		repeated := map[string]bool{}
		for tag, identity := range itemIdentities(&sub, stored) {
			listed[identity.key] = heldItem{Tag: tag, Disabled: true}
			repeated[identity.key] = identity.repeated
		}
		for _, change := range bySub[id] {
			if change.Enabled {
				if held[change.Key].Disabled {
					delete(held, change.Key)
				}
				continue
			}
			if held[change.Key].Disabled {
				continue
			}
			item, ok := listed[change.Key]
			if !ok {
				return common.NewErrorf("subscription %q does not list this outbound any more; reload the page and try again", sub.Remark)
			}
			if repeated[change.Key] {
				return common.NewErrorf("outbound %q cannot be disabled by itself: subscription %q lists the same server more than once", item.Tag, sub.Remark)
			}
			held[change.Key] = item
		}
		res := tx.Model(&model.OutboundSubscription{}).
			Where("id = ? AND COALESCE(held_items,'') = ? AND COALESCE(link_identities,'') = ?", id, sub.HeldItems, sub.LinkIdentities).
			Update("held_items", encodeHeldItems(held))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return common.NewErrorf("subscription %q was refreshed meanwhile; reload the page and try again", sub.Remark)
		}
	}
	return nil
}

// egressPin is a tag that traffic of the panel itself is pinned to.
type egressPin struct {
	tag, consumer string
	enabled       bool
}

const (
	panelTraffic   = "the panel's own traffic"
	geodataUpdates = "geodata updates"
)

func egressPins(db *gorm.DB) ([]egressPin, error) {
	var pins []egressPin
	panelTag, err := getStringSetting(db, "panelOutbound")
	if err != nil {
		return nil, err
	}
	if panelTag != "" {
		pins = append(pins, egressPin{panelTag, panelTraffic, true})
	}
	var nodes []*model.Node
	if err := db.Where("outbound_tag <> ''").Order("id asc").Find(&nodes).Error; err != nil {
		return nil, err
	}
	for _, node := range nodes {
		pins = append(pins, egressPin{node.OutboundTag, fmt.Sprintf("node %q", node.Name), node.Enable})
	}
	var inbounds []*model.Inbound
	if err := db.Where("node_id IS NULL AND protocol = ?", model.MTProto).Order("id asc").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	for _, inbound := range inbounds {
		if tag := mtprotoEgressTag(inbound); tag != "" {
			pins = append(pins, egressPin{tag, fmt.Sprintf("inbound %q", inbound.Tag), inbound.Enable})
		}
	}
	return pins, nil
}

// lockOutboundChange lets one change of the outbounds be checked and stored at a time. PostgreSQL
// would let two of them each keep the outbound the other takes away; SQLite has one writer anyway.
func lockOutboundChange(tx *gorm.DB) error {
	if tx.Name() != database.DialectPostgres {
		return nil
	}
	// Core recovery locks settings first too, so the two cannot deadlock.
	return tx.Exec("LOCK TABLE settings IN SHARE ROW EXCLUSIVE MODE").Error
}

// changeSubscriptions makes a change the admin asked for, unless it takes the target of a pinned
// egress away. Nothing would remember that target, and the pin would dial directly.
func changeSubscriptions(change func(tx *gorm.DB) error) error {
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := lockOutboundChange(tx); err != nil {
			return err
		}
		template, err := getStringSetting(tx, "xrayTemplateConfig")
		if err != nil {
			return err
		}
		before, err := reachOfTemplate(tx, template)
		if err != nil {
			logger.Warning("cannot check what the subscription change takes away:", err)
			return change(tx)
		}
		if err := change(tx); err != nil {
			return err
		}
		after, err := reachOfTemplate(tx, template)
		if err != nil {
			return err
		}
		if after.noneLeft && !before.noneLeft {
			return errNoOutboundLeft
		}
		left := before.importedWithout(after)
		if len(left) == 0 {
			return checkPinnedEgress(tx, before, after)
		}
		without, err := reachOfTemplate(tx, template, left...)
		if err != nil {
			return err
		}
		if err := checkPinnedEgress(tx, before, without); err != nil {
			return err
		}
		// Whatever the change makes the panel forget must not turn a refused pin into a direct one.
		pins, err := egressPins(tx)
		if err != nil {
			return err
		}
		for _, pin := range pins {
			if without.isLost(without.target(pin)) && !after.isLost(after.target(pin)) {
				return pinnedEgressError(fmt.Sprintf("this change leaves %q unavailable", pin.tag), pin.consumer)
			}
		}
		return nil
	})
}

func (r templateReach) importedWithout(other templateReach) []string {
	var tags []string
	for _, tag := range slices.Sorted(maps.Keys(r.imported)) {
		if !other.imported[tag] {
			tags = append(tags, tag)
		}
	}
	return tags
}

// errRefreshRefused keeps the old list: the admin has to decide before the new one can be used.
var errRefreshRefused = errors.New("refresh not applied")

// storeRefresh runs store, which writes a fetch without the missing items, and holds those a pinned
// egress still needs: it is refused instead of dialing directly.
func storeRefresh(tx *gorm.DB, sub *model.OutboundSubscription, fetched *subscriptionFetch, store func() error) error {
	template, err := getStringSetting(tx, "xrayTemplateConfig")
	if err != nil {
		return err
	}
	before, beforeErr := reachOfTemplate(tx, template)
	if err := store(); err != nil {
		return err
	}
	if beforeErr != nil {
		logger.Warning("cannot check what the subscription refresh takes away:", beforeErr)
		return nil
	}
	after, err := reachOfTemplate(tx, template)
	if err != nil {
		return err
	}
	if after.noneLeft && !before.noneLeft {
		return fmt.Errorf("%w: %w", errRefreshRefused, errNoOutboundLeft)
	}
	pins, err := egressPins(tx)
	if err != nil {
		return err
	}
	if after.geodata != "" {
		pins = append(pins, egressPin{after.geodata, geodataUpdates, true})
	}
	for _, pin := range pins {
		// The pins may have changed since the tags were given out.
		was, now := before.owner(before.target(pin)), after.owner(after.target(pin))
		if was != "" && now != "" && was != now && !fetched.rotated[pin.tag] {
			return fmt.Errorf("%w: %w", errRefreshRefused, pinnedEgressError(fmt.Sprintf("it gives %q to another outbound", pin.tag), pin.consumer))
		}
	}
	left := before.importedWithout(after)
	if len(left) == 0 {
		return nil
	}
	without, err := reachOfTemplate(tx, template, left...)
	if err != nil {
		return err
	}
	needed := map[string]bool{}
	var carried []string
	for _, pin := range pins {
		target := without.target(pin)
		if !without.isLost(target) || after.isLost(target) {
			continue
		}
		// The panel fetches through its own pin, so it could never undo this.
		if pin.consumer == panelTraffic {
			return fmt.Errorf("%w: %w", errRefreshRefused, pinnedEgressError(fmt.Sprintf("it leaves %q unavailable", pin.tag), pin.consumer))
		}
		maps.Copy(needed, without.gone.roots(target))
		carried = append(carried, fmt.Sprintf("%s (%q)", pin.consumer, pin.tag))
	}
	if len(carried) == 0 {
		return nil
	}
	var stored []any
	_ = json.Unmarshal([]byte(sub.LastFetchedOutbounds), &stored)
	keys := map[string]string{}
	for tag, identity := range itemIdentities(sub, stored) {
		keys[tag] = identity.exact
	}
	for key, item := range fetched.held {
		keys[item.Tag] = key
	}
	holding := disabledItems(fetched.held)
	for _, tag := range left {
		if needed[tag] {
			holding[cmp.Or(keys[tag], "tag:"+tag)] = heldItem{Tag: tag}
		}
	}
	return tx.Model(&model.OutboundSubscription{}).Where("id = ?", sub.Id).Updates(map[string]any{
		"held_items": encodeHeldItems(holding),
		"last_error": common.TruncateStatusText("an outbound that left the subscription carried " +
			strings.Join(carried, ", ") + "; those connections are refused until another outbound is selected"),
	}).Error
}

func disabledItems(held map[string]heldItem) map[string]heldItem {
	disabled := maps.Clone(held)
	maps.DeleteFunc(disabled, func(_ string, item heldItem) bool { return !item.Disabled })
	return disabled
}

func hasMissingItem(held map[string]heldItem) bool {
	for _, item := range held {
		if !item.Disabled {
			return true
		}
	}
	return false
}

// fetchTags are the constraints the held and pinned items put on the tags of a new fetch.
type fetchTags struct {
	held map[string]heldItem
	// reserved tags belong to held or pinned items and pass only to the same server.
	reserved map[string]bool
	// rotated maps the identity of a server that only got new credentials to its tag.
	rotated map[string]string
}

// heldTag is the tag that waits for the identity. Every copy of a repeated link is disabled with
// it, while a missing one waits for itself alone.
func (f fetchTags) heldTag(identity string) string {
	base, _ := link.SplitRepeatedIdentity(identity)
	if item := f.held[itemKey(base)]; item.Disabled {
		return item.Tag
	}
	return f.held[itemKey(identity)].Tag
}

// constrain reserves the held and pinned tags and gives them in prev to the items they belong to.
func (f *fetchTags) constrain(links []link.Outbound, identities []string, prev map[string]string, previous []any, pinned map[string]bool) {
	for _, item := range f.held {
		f.reserved[item.Tag] = true
	}
	for _, identity := range identities {
		if tag := f.heldTag(identity); tag != "" && prev[identity] == "" {
			prev[identity] = tag
		}
	}
	if len(pinned) == 0 {
		return
	}
	f.rotated = map[string]string{}
	// An identity can also change while the outbound stays what it was.
	for _, proof := range []func(any) string{outboundContent, serverOf} {
		pairMoved(f.rotated, proof, links, identities, prev, previous, f.reserved)
	}
	for _, item := range previous {
		if tag := stringField(item, "tag"); pinned[tag] {
			f.reserved[tag] = true
		}
	}
	for identity, tag := range f.rotated {
		if pinned[tag] {
			prev[identity] = tag
		}
	}
}

// pairMoved pairs each outbound that left with the new one that has the same proof, as long as
// neither has a second candidate. A remark or a place in the list proves nothing.
func pairMoved(moved map[string]string, proof func(any) string, links []link.Outbound, identities []string, prev map[string]string, previous []any, held map[string]bool) {
	kept := map[string]bool{}
	arrived, left := map[string][]string{}, map[string][]string{}
	for i, identity := range identities {
		if tag := cmp.Or(prev[identity], moved[identity]); tag != "" {
			kept[tag] = true
		} else if key := proof(links[i]); key != "" {
			arrived[key] = append(arrived[key], identity)
		}
	}
	for _, item := range previous {
		tag := stringField(item, "tag")
		if tag == "" || kept[tag] || held[tag] {
			continue
		}
		if key := proof(item); key != "" {
			left[key] = append(left[key], tag)
		}
	}
	for key, tags := range left {
		if len(tags) == 1 && len(arrived[key]) == 1 {
			moved[arrived[key][0]] = tags[0]
		}
	}
}

// settle returns what stays held once every link has its tag.
func (f fetchTags) settle(identities, assigned []string) map[string]heldItem {
	held := maps.Clone(f.held)
	for i, identity := range identities {
		base, repeated := link.SplitRepeatedIdentity(identity)
		if item, ok := held[itemKey(base)]; ok && item.Disabled && !repeated {
			held[itemKey(base)] = heldItem{Tag: assigned[i], Disabled: true}
		}
	}
	return held
}

// plainOutbound brings a parsed outbound into the shape of a stored one, which went through JSON.
func plainOutbound(item any) map[string]any {
	encoded, err := json.Marshal(item)
	var ob map[string]any
	if err != nil || json.Unmarshal(encoded, &ob) != nil {
		return nil
	}
	return ob
}

func outboundContent(item any) string { return contentOwner(plainOutbound(item)) }

// serverOf names the protocol and the addresses an outbound dials, or "" when it dials none.
func serverOf(item any) string {
	ob := plainOutbound(item)
	endpoints := outbound.Endpoints(ob)
	if len(endpoints) == 0 {
		return ""
	}
	return strings.Join(append(endpoints, stringField(ob, "protocol")), " ")
}

// pinnedTags are the outbound tags a refresh must not hand to an unrelated server. A balancer picks
// its members by prefix, so a pin to one names no tag, but it still counts as pinned.
func pinnedTags(db *gorm.DB) (tags map[string]bool, pinned bool, err error) {
	pins, err := egressPins(db)
	if err != nil {
		return nil, false, err
	}
	template, err := getStringSetting(db, "xrayTemplateConfig")
	if err != nil {
		return nil, false, err
	}
	var cfg struct {
		Geodata struct {
			Outbound string `json:"outbound"`
		} `json:"geodata"`
		Routing json.RawMessage `json:"routing"`
	}
	// A template the core cannot read pins nothing.
	_ = json.Unmarshal([]byte(template), &cfg)
	balancers := balancerTargetTags(cfg.Routing)
	tags = map[string]bool{}
	for _, pin := range pins {
		if !balancers[pin.tag] {
			tags[pin.tag] = true
		}
	}
	if cfg.Geodata.Outbound != "" {
		tags[cfg.Geodata.Outbound] = true
	}
	return tags, len(pins) > 0 || len(tags) > 0, nil
}
