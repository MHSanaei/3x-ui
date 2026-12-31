package service

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// nodeInboundView is what one reconcile pass knows about the inbounds its node holds.
type nodeInboundView struct {
	node   *model.Node
	links  nodeInboundLinks
	fences nodeMoveFences
	remote []runtime.RemoteInboundOption
	byTag  runtime.NodeInboundIndex
	// prepare builds an inbound the way a push sends it; fetch reads the node's inbounds whole.
	prepare func(ctx context.Context, ib *model.Inbound, at *runtime.RemoteInboundOption) (*model.Inbound, error)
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

// find looks up what the node has under a tag of ib.
func (v *nodeInboundView) find(ib *model.Inbound, tag string) *runtime.RemoteInboundOption {
	id, ok := v.byTag.Find(v.node, tag, ib.OriginNodeGuid)
	if !ok {
		return nil
	}
	if idx := slices.IndexFunc(v.remote, func(held runtime.RemoteInboundOption) bool { return held.Id == id }); idx >= 0 {
		return &v.remote[idx]
	}
	return nil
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

// shares compares the config itself. An inbound the node never confirmed can serve the same clients as one of
// the node's own, so it also has to be where it was sent, or where it is to be.
func (v *nodeInboundView) shares(ctx context.Context, ib *model.Inbound, held *runtime.RemoteInboundOption) (bool, error) {
	copied, err := v.content(ctx, held.Id)
	if err != nil || copied == nil {
		return false, err
	}
	sentAs := v.links.byInbound[ib.Id].RemoteTag
	if !ib.KnownToNode() && listenerOf(ib) != listenerOf(copied) && (sentAs == "" || sentAs != held.Tag) {
		return false, nil
	}
	if sharesInboundIdentity(ib, copied) {
		return true, nil
	}
	pushed, err := v.prepare(ctx, ib, held)
	return err == nil && sharesInboundIdentity(pushed, copied), err
}

// nodeInboundMatch is where one inbound of the panel sits on the node.
type nodeInboundMatch struct {
	at *runtime.RemoteInboundOption
	// blocked is an inbound of the node's own, on the tag or the listener this one needs.
	blocked *runtime.RemoteInboundOption
	// behind are the panel's inbounds whose copies must leave that tag or listener first.
	behind []*model.Inbound
	err    error
}

// match finds the node's copy of every inbound: by its id there, the tag it had there, its tag here, then
// its listener. Each copy is claimed once, and one that is being moved is claimed by the move.
func (v *nodeInboundView) match(ctx context.Context, desired []*model.Inbound) map[int]nodeInboundMatch {
	inbounds := slices.DeleteFunc(slices.Clone(desired), v.fences.protectsInbound)
	v.byTag = runtime.IndexNodeInbounds(v.remote)
	matches := make(map[int]nodeInboundMatch, len(inbounds))
	claimed := make(map[int]*model.Inbound, len(v.remote))
	try := func(ib *model.Inbound, held *runtime.RemoteInboundOption, check func(context.Context, *model.Inbound, *runtime.RemoteInboundOption) (bool, error)) bool {
		if held == nil || claimed[held.Id] != nil || v.links.elsewhere(ib, held.OriginNodeGuid) {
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
				try(ib, v.find(ib, tagOf(ib)), v.recognises)
			}
		}
	}
	for _, ib := range inbounds {
		if !open(ib) || v.find(ib, ib.Tag) != nil {
			continue
		}
		var alike []*runtime.RemoteInboundOption
		var unread error
		for i := range v.remote {
			held := &v.remote[i]
			if claimed[held.Id] != nil || refOfOption(*held).nodeMoveListener != listenerOf(ib) {
				continue
			}
			copied, err := v.content(ctx, held.Id)
			if err != nil {
				unread = err
			} else if copied != nil && v.onServerOf(ib, copied) {
				alike = append(alike, held)
			}
		}
		if unread != nil {
			matches[ib.Id] = nodeInboundMatch{err: unread}
		} else if len(alike) > 1 {
			matches[ib.Id] = nodeInboundMatch{err: errAmbiguousNodeInbound}
		} else if len(alike) == 1 && try(ib, alike[0], v.recognises) && open(ib) {
			matches[ib.Id] = nodeInboundMatch{blocked: alike[0]}
		}
	}
	v.findObstacles(ctx, inbounds, matches, claimed)
	return matches
}

// movingInbound stands for whatever an unfinished move keeps on the node.
var movingInbound = &model.Inbound{}

var errAmbiguousNodeInbound = errors.New("ambiguous compatible remote inbounds")

// errNodeInboundNotOurs keeps an inbound pending instead of writing over one the node runs for itself.
type errNodeInboundNotOurs struct{ tag string }

func (e *errNodeInboundNotOurs) Error() string {
	return fmt.Sprintf("the node already holds %q, an inbound this panel did not create; change the port or tag here, or remove it on the node", e.tag)
}

// refusal is why an inbound cannot be pushed in this pass, nil when it can.
func (m nodeInboundMatch) refusal(owed map[int]struct{}, outcome map[int]error, ring []*model.Inbound) error {
	if m.err != nil {
		return m.err
	}
	if m.blocked == nil {
		return m.waits(outcome, ring)
	}
	if _, deleted := owed[m.blocked.Id]; deleted {
		return fmt.Errorf("the node has not dropped %q yet", m.blocked.Tag)
	}
	return &errNodeInboundNotOurs{tag: m.blocked.Tag}
}
