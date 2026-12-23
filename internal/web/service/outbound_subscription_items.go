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
		if listed[key] {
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

const panelTraffic = "the panel's own traffic"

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

// changeSubscriptions makes a change the admin asked for, unless it takes the target of a pinned
// egress away. Nothing would remember that target, and the pin would dial directly.
func changeSubscriptions(change func(tx *gorm.DB) error) error {
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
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
			if without.gone.pinLost(pin.tag, without.balancers) && !after.gone.pinLost(pin.tag, after.balancers) {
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

func (r templateReach) lostPins(pins []egressPin) []egressPin {
	var lost []egressPin
	for _, pin := range pins {
		if r.gone.pinLost(pin.tag, r.balancers) {
			lost = append(lost, pin)
		}
	}
	if r.geodata != "" && r.gone.outbounds[r.geodata] {
		lost = append(lost, egressPin{r.geodata, "geodata updates", true})
	}
	return lost
}

// errPanelCutOff refuses a refresh the panel could not undo, since it fetches through its own pin.
var errPanelCutOff = errors.New("refresh not applied")

// storeRefresh runs store, which writes a fetch without the missing items, and holds those a pinned
// egress still needs: it is refused instead of dialing directly.
func storeRefresh(tx *gorm.DB, sub *model.OutboundSubscription, held map[string]heldItem, store func() error) error {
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
	left := before.importedWithout(after)
	if len(left) == 0 {
		return nil
	}
	without, err := reachOfTemplate(tx, template, left...)
	if err != nil {
		return err
	}
	pins, err := egressPins(tx)
	if err != nil {
		return err
	}
	lostAnyway := after.lostPins(pins)
	var carried []string
	for _, pin := range without.lostPins(pins) {
		if slices.Contains(lostAnyway, pin) {
			continue
		}
		if pin.consumer == panelTraffic {
			return fmt.Errorf("%w: %w", errPanelCutOff, pinnedEgressError(fmt.Sprintf("it leaves %q unavailable", pin.tag), pin.consumer))
		}
		carried = append(carried, fmt.Sprintf("%s (%q)", pin.consumer, pin.tag))
	}
	if len(carried) == 0 {
		return nil
	}
	var stored []any
	_ = json.Unmarshal([]byte(sub.LastFetchedOutbounds), &stored)
	keys := map[string]string{}
	for tag, identity := range itemIdentities(sub, stored) {
		keys[tag] = identity.key
	}
	for key, item := range held {
		keys[item.Tag] = key
	}
	holding := disabledItems(held)
	for _, tag := range left {
		holding[cmp.Or(keys[tag], "tag:"+tag)] = heldItem{Tag: tag}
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
	// reserved tags belong to disabled items and never pass to another one.
	reserved map[string]bool
}

// constrain gives a returning item its tag back in prev and stops prevTagByIndex from handing a
// pinned tag to a server that only took the old one's place in the list.
func (f fetchTags) constrain(links []link.Outbound, identities []string, prev map[string]string, prevTagByIndex map[int]string, previous []any, pinned map[string]bool) {
	for _, item := range f.held {
		if item.Disabled {
			f.reserved[item.Tag] = true
		}
	}
	for i, identity := range identities {
		if prev[identity] == "" {
			base, _ := link.SplitRepeatedIdentity(identity)
			if item, ok := f.held[itemKey(base)]; ok {
				prev[identity] = item.Tag
			}
		}
		tag := prevTagByIndex[i]
		if !pinned[tag] || i >= len(previous) {
			continue
		}
		if !sameServer(previous[i], links[i]) {
			delete(prevTagByIndex, i)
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

func sameServer(previous any, current link.Outbound) bool {
	before, _ := previous.(map[string]any)
	if stringField(previous, "protocol") != stringField(map[string]any(current), "protocol") {
		return false
	}
	// The stored side went through JSON, so its numbers must be compared in the same shape.
	encoded, err := json.Marshal(current)
	var now map[string]any
	if err != nil || json.Unmarshal(encoded, &now) != nil {
		return false
	}
	server := outbound.Endpoints(before)
	return len(server) > 0 && slices.Equal(server, outbound.Endpoints(now))
}

// pinnedTags are the tags a refresh must not hand to an unrelated server.
func pinnedTags(db *gorm.DB) (map[string]bool, error) {
	pins, err := egressPins(db)
	if err != nil {
		return nil, err
	}
	tags := map[string]bool{}
	for _, pin := range pins {
		tags[pin.tag] = true
	}
	template, err := getStringSetting(db, "xrayTemplateConfig")
	if err != nil {
		return nil, err
	}
	var geodata struct {
		Geodata struct {
			Outbound string `json:"outbound"`
		} `json:"geodata"`
	}
	// A template the core cannot read pins nothing.
	if err := json.Unmarshal([]byte(template), &geodata); err == nil && geodata.Geodata.Outbound != "" {
		tags[geodata.Geodata.Outbound] = true
	}
	return tags, nil
}
