package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// nodeInboundView is what one reconcile pass knows about the inbounds its node holds.
type nodeInboundView struct {
	node   *model.Node
	links  nodeInboundLinks
	fences nodeMoveFences
	remote []runtime.RemoteInboundOption
	// prepare builds an inbound the way a push sends it; fetch reads the node's inbounds whole.
	prepare func(*model.Inbound) (*model.Inbound, error)
	fetch   func(context.Context) (map[int]*model.Inbound, error)
	fetched map[int]*model.Inbound
}

// content reads one of the node's inbounds whole. The list costs a full download, so a pass asks once.
func (v *nodeInboundView) content(ctx context.Context, id int) (*model.Inbound, error) {
	if v.fetched == nil {
		fetched, err := v.fetch(ctx)
		if err != nil {
			return nil, err
		}
		v.fetched = fetched
	}
	return v.fetched[id], nil
}

func (v *nodeInboundView) drop(id int) {
	v.remote = slices.DeleteFunc(v.remote, func(ib runtime.RemoteInboundOption) bool { return ib.Id == id })
}

func (v *nodeInboundView) deletedCopy(ctx context.Context, row *model.NodePendingInboundDelete) (*runtime.RemoteInboundOption, error) {
	var found *runtime.RemoteInboundOption
	for i := range v.remote {
		held := &v.remote[i]
		deleted, err := v.links.isDeletedCopy(row, refOfOption(*held), func() (*model.Inbound, error) { return v.content(ctx, held.Id) })
		if err != nil {
			return nil, err
		}
		if deleted && (found == nil || held.Id == row.RemoteId) {
			copied := *held
			found = &copied
		}
	}
	return found, nil
}

// find looks a tag up in either n<id>- form, the exact one first.
func (v *nodeInboundView) find(tag string) *runtime.RemoteInboundOption {
	var found *runtime.RemoteInboundOption
	for i := range v.remote {
		switch held := &v.remote[i]; {
		case held.Tag == tag:
			return held
		case v.links.sameTag(held.Tag, tag):
			found = held
		}
	}
	return found
}

// recognises reports that held, found by a tag or a listener, is ib's copy. While no id was ever recorded,
// the tag the node had for ib is enough, or its report of ib there; anything else has to share its config.
func (v *nodeInboundView) recognises(ctx context.Context, ib *model.Inbound, held *runtime.RemoteInboundOption) (bool, error) {
	if ib.KnownToNode() && v.links.byInbound[ib.Id].RemoteId == 0 {
		reported := ib.OriginNodeGuid != "" && (ib.OriginNodeGuid == v.node.Guid || ib.OriginNodeGuid == synthNodeGuid(v.node.Id))
		if v.links.sameTag(held.Tag, v.links.nodeTag(ib)) || reported && !v.links.renaming(ib) {
			return true, nil
		}
	}
	return v.shares(ctx, ib, held)
}

func (v *nodeInboundView) shares(ctx context.Context, ib *model.Inbound, held *runtime.RemoteInboundOption) (bool, error) {
	copied, err := v.content(ctx, held.Id)
	if err != nil || copied == nil || !ib.KnownToNode() && listenerOf(ib) != listenerOf(copied) {
		return false, err
	}
	if sharesInboundIdentity(ib, copied) {
		return true, nil
	}
	pushed, err := v.prepare(ib)
	return err == nil && sharesInboundIdentity(pushed, copied), err
}

// nodeInboundMatch is where one inbound of the panel sits on the node.
type nodeInboundMatch struct {
	at *runtime.RemoteInboundOption
	// blocked is another inbound of the node, on the tag or the listener this one needs.
	blocked *runtime.RemoteInboundOption
	// after counts the inbounds that must leave a tag before this one can take it, behind the first of them.
	after  int
	behind *model.Inbound
	err    error
}

// match finds the node's copy of every inbound: by its id there, the tag it had there, its tag here, then
// its listener. Each copy is claimed once, and one that is being moved is claimed by the move.
func (v *nodeInboundView) match(ctx context.Context, desired []*model.Inbound) map[int]nodeInboundMatch {
	inbounds := slices.DeleteFunc(slices.Clone(desired), v.fences.protectsInbound)
	matches := make(map[int]nodeInboundMatch, len(inbounds))
	claimed := make(map[int]*model.Inbound, len(v.remote))
	try := func(ib *model.Inbound, held *runtime.RemoteInboundOption, check func(context.Context, *model.Inbound, *runtime.RemoteInboundOption) (bool, error)) bool {
		if held == nil || claimed[held.Id] != nil {
			return false
		}
		ours, err := check(ctx, ib, held)
		if err != nil {
			matches[ib.Id] = nodeInboundMatch{err: err}
		} else if ours {
			matches[ib.Id], claimed[held.Id] = nodeInboundMatch{at: held}, ib
		}
		return true
	}
	byID := make(map[int]*runtime.RemoteInboundOption, len(v.remote))
	for i := range v.remote {
		if v.fences.protectsRemote(v.remote[i]) {
			claimed[v.remote[i].Id] = movingInbound
		} else {
			byID[v.remote[i].Id] = &v.remote[i]
		}
	}
	open := func(ib *model.Inbound) bool { _, done := matches[ib.Id]; return !done }
	for _, ib := range inbounds {
		held := byID[v.links.byInbound[ib.Id].RemoteId]
		if held != nil && v.links.vouches(ib, refOfOption(*held)) {
			matches[ib.Id], claimed[held.Id] = nodeInboundMatch{at: held}, ib
		}
	}
	for _, ib := range inbounds {
		if open(ib) {
			try(ib, byID[v.links.byInbound[ib.Id].RemoteId], v.shares)
		}
	}
	for _, tagOf := range []func(*model.Inbound) string{v.links.nodeTag, func(ib *model.Inbound) string { return ib.Tag }} {
		for _, ib := range inbounds {
			if open(ib) {
				try(ib, v.find(tagOf(ib)), v.recognises)
			}
		}
	}
	for _, ib := range inbounds {
		if !open(ib) || v.find(ib.Tag) != nil {
			continue
		}
		var alike []*runtime.RemoteInboundOption
		for i := range v.remote {
			if held := &v.remote[i]; claimed[held.Id] == nil && refOfOption(*held).nodeMoveListener == listenerOf(ib) {
				alike = append(alike, held)
			}
		}
		if len(alike) > 1 {
			matches[ib.Id] = nodeInboundMatch{err: errAmbiguousNodeInbound}
		} else if len(alike) == 1 && try(ib, alike[0], v.recognises) && open(ib) {
			matches[ib.Id] = nodeInboundMatch{blocked: alike[0]}
		}
	}
	v.freeTags(inbounds, matches, claimed)
	return matches
}

// movingInbound stands for whatever an unfinished move keeps on the node.
var movingInbound = &model.Inbound{}

var errAmbiguousNodeInbound = errors.New("ambiguous compatible remote inbounds")

// freeTags settles who has a tag an inbound still has to take on the node.
func (v *nodeInboundView) freeTags(inbounds []*model.Inbound, matches map[int]nodeInboundMatch, claimed map[int]*model.Inbound) {
	wants := make(map[int]*runtime.RemoteInboundOption, len(inbounds))
	for _, ib := range inbounds {
		m := matches[ib.Id]
		alias := m.at != nil && !v.links.renaming(ib) && ib.KnownToNode()
		if m.err != nil || m.blocked != nil || alias || m.at != nil && v.links.sameTag(m.at.Tag, ib.Tag) {
			continue
		}
		wants[ib.Id] = v.find(ib.Tag)
	}
	for _, ib := range inbounds {
		held := wants[ib.Id]
		if held == nil {
			continue
		}
		// Follow who leaves the tag: a chain ends free and is walked in order, a ring is
		// rewritten tag by tag because no member can move first.
		m, steps, tag := matches[ib.Id], 1, held
		owner := claimed[held.Id]
		leaves := func(owner *model.Inbound, tag *runtime.RemoteInboundOption) bool {
			return owner != nil && v.links.renaming(owner) && !v.links.sameTag(tag.Tag, owner.Tag)
		}
		for leaves(owner, tag) && owner != ib && wants[owner.Id] != nil && steps <= len(inbounds) {
			tag = wants[owner.Id]
			owner = claimed[tag.Id]
			steps++
		}
		switch {
		case owner == ib:
			m.at = held
		case claimed[held.Id] == movingInbound:
			m.err = inboundmove.ErrReserved
		case leaves(owner, tag):
			m.after, m.behind = steps, claimed[held.Id]
		case claimed[held.Id] != nil:
			m.behind = claimed[held.Id]
		default:
			m.blocked = held
		}
		matches[ib.Id] = m
	}
}

// orderNodeInbounds puts an inbound behind the ones that must free its tag first.
func orderNodeInbounds(inbounds []*model.Inbound, matches map[int]nodeInboundMatch) []*model.Inbound {
	if !slices.ContainsFunc(inbounds, func(ib *model.Inbound) bool { return matches[ib.Id].after > 0 }) {
		return inbounds
	}
	ordered := slices.Clone(inbounds)
	slices.SortStableFunc(ordered, func(a, b *model.Inbound) int { return matches[a.Id].after - matches[b.Id].after })
	return ordered
}

// errNodeInboundNotOurs keeps an inbound pending instead of writing over one the node runs for itself.
type errNodeInboundNotOurs struct{ tag string }

func (e *errNodeInboundNotOurs) Error() string {
	return fmt.Sprintf("the node already holds %q, an inbound this panel did not create; change the port or tag here, or remove it on the node", e.tag)
}

// refusal is why an inbound cannot be pushed in this pass, nil when it can.
func (m nodeInboundMatch) refusal(owed, delivered map[int]struct{}) error {
	if m.err != nil {
		return m.err
	}
	if m.behind != nil {
		if _, done := delivered[m.behind.Id]; !done {
			return fmt.Errorf("the node still uses its tag for inbound %d", m.behind.Id)
		}
	}
	if m.blocked == nil {
		return nil
	}
	if _, deleted := owed[m.blocked.Id]; deleted {
		return fmt.Errorf("the node has not dropped %q yet", m.blocked.Tag)
	}
	return &errNodeInboundNotOurs{tag: m.blocked.Tag}
}

func sameNodeInbound(ours, held *model.Inbound) bool {
	return ours.Port == held.Port && strings.TrimSpace(ours.Listen) == strings.TrimSpace(held.Listen) && sharesInboundIdentity(ours, held)
}

// sharesInboundIdentity recognises an inbound by a client credential both sides hold, or by the rest
// of its config when the node's copy has no client yet.
func sharesInboundIdentity(ours, held *model.Inbound) bool {
	if ours.Protocol != held.Protocol {
		return false
	}
	mine, mineErr := ParseInboundSettingsClients(ours.Settings)
	theirs, theirsErr := ParseInboundSettingsClients(held.Settings)
	if mineErr != nil || theirsErr != nil {
		return false
	}
	if len(theirs) == 0 {
		return jsonEqual([]byte(ours.StreamSettings), []byte(held.StreamSettings)) &&
			reflect.DeepEqual(settingsWithoutClients(ours.Settings), settingsWithoutClients(held.Settings))
	}
	credentials := make(map[string]struct{}, len(mine))
	for _, c := range mine {
		credentials[rosterCredential(ours.Protocol, c)] = struct{}{}
	}
	delete(credentials, "")
	return slices.ContainsFunc(theirs, func(c model.Client) bool {
		_, shared := credentials[rosterCredential(held.Protocol, c)]
		return shared
	})
}

func settingsWithoutClients(settings string) map[string]any {
	parsed := make(map[string]any)
	if json.Unmarshal([]byte(settings), &parsed) != nil {
		return nil
	}
	delete(parsed, "clients")
	return parsed
}
