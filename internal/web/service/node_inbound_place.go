package service

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database/inboundmove"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/util/wirecodec"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
)

// An inbound's place on a node is its tag and its listener. Two inbounds cannot share one, so an inbound
// that moves waits for whoever leaves its new place, and a ring is opened by setting one member aside.

// asideTag names the node's inbound while it is set aside; the node's own id keeps it apart from any other.
func asideTag(remoteID int) string { return fmt.Sprintf("moving-%d", remoteID) }

// findObstacles notes who holds the place each inbound still has to take on the node.
func (v *nodeInboundView) findObstacles(ctx context.Context, inbounds []*model.Inbound, matches map[int]nodeInboundMatch, claimed map[int]*model.Inbound) {
	for _, ib := range inbounds {
		m := matches[ib.Id]
		if m.err != nil || m.blocked != nil {
			continue
		}
		if m.at != nil && !runtime.InboundMovedSinceBase(ib, v.node.Id) {
			// It stays where the node has it, whoever runs in the place this panel knows of.
			continue
		}
		for i := range v.remote {
			held := &v.remote[i]
			if m.at != nil && m.at.Id == held.Id {
				continue
			}
			owner := claimed[held.Id]
			tagged := v.wantsTagOf(ib, m.at, held, owner)
			if !tagged {
				inTheWay, err := v.wantsListenerOf(ctx, ib, m.at, held)
				if err != nil {
					m.err = err
					break
				}
				if !inTheWay {
					continue
				}
			}
			switch owner {
			case nil:
				m.blocked = held
			case movingInbound:
				m.err = inboundmove.ErrReserved
			default:
				m.behind = append(m.behind, owner)
			}
		}
		matches[ib.Id] = m
	}
}

func (v *nodeInboundView) wantsTagOf(ib *model.Inbound, at, held *runtime.RemoteInboundOption, owner *model.Inbound) bool {
	if at != nil && v.links.sameTag(at.Tag, ib.Tag) {
		return false
	}
	if holder := v.find(ib, ib.Tag); holder == nil || holder.Id != held.Id {
		return false
	}
	// A copy the node keeps under a name of its own takes the panel's tag only when that comes free.
	alias := at != nil && !v.links.renaming(ib) && ib.KnownToNode()
	return !alias || owner != nil && owner != movingInbound && !v.links.sameTag(held.Tag, owner.Tag)
}

func (v *nodeInboundView) wantsListenerOf(ctx context.Context, ib *model.Inbound, at, held *runtime.RemoteInboundOption) (bool, error) {
	if held.Port != ib.Port || at != nil && refOfOption(*at).nodeMoveListener == listenerOf(ib) {
		return false, nil
	}
	copied, err := v.content(ctx, held.Id)
	return err == nil && copied != nil && v.onServerOf(ib, copied) && sharedTransports(ib, copied) != 0, err
}

// onServerOf reports that the node's inbound shares its ports with ib, not with an inbound of a node below.
func (v *nodeInboundView) onServerOf(ib, held *model.Inbound) bool {
	server := v.node.ServerBelow(held.OriginNodeGuid)
	if held.NodeID == nil {
		server = ""
	} else if server == "" {
		return false
	}
	return server == v.node.ServerBelow(ib.OriginNodeGuid)
}

// nodeInboundStep delivers an inbound, or with a ring sets it aside so that the ring's others can move.
type nodeInboundStep struct {
	ib   *model.Inbound
	ring []*model.Inbound
}

// planNodeInbounds keeps the order of inbounds except that one comes after those whose place it takes.
func planNodeInbounds(inbounds []*model.Inbound, matches map[int]nodeInboundMatch) []nodeInboundStep {
	steps := make([]nodeInboundStep, 0, len(inbounds))
	seen := make(map[int]struct{}, len(inbounds))
	var waiting []*model.Inbound
	var deliver func(ib *model.Inbound)
	deliver = func(ib *model.Inbound) {
		seen[ib.Id] = struct{}{}
		waiting = append(waiting, ib)
		for _, owner := range matches[ib.Id].behind {
			if _, planned := seen[owner.Id]; !planned {
				deliver(owner)
				continue
			}
			aside := slices.ContainsFunc(steps, func(step nodeInboundStep) bool { return step.ib == owner })
			if at := slices.Index(waiting, owner); at >= 0 && !aside {
				steps = append(steps, nodeInboundStep{ib: owner, ring: slices.Clone(waiting[at:])})
			}
		}
		waiting = waiting[:len(waiting)-1]
		steps = append(steps, nodeInboundStep{ib: ib})
	}
	for _, ib := range inbounds {
		if _, planned := seen[ib.Id]; !planned {
			deliver(ib)
		}
	}
	return steps
}

// setAside opens a ring: ib's copy goes to a free port, switched off, under a tag nobody waits for. Every
// member's config is tried where it is first, so one the node refuses cannot leave another set aside.
func (s *InboundService) setAside(ctx context.Context, rt *runtime.Remote, view *nodeInboundView, step nodeInboundStep,
	matches map[int]nodeInboundMatch, refusal func(nodeInboundMatch) error, dbGen uint64,
) error {
	var aside *model.Inbound
	for _, member := range step.ring {
		m := matches[member.Id]
		if err := refusal(m); err != nil {
			return fmt.Errorf("reconcile inbound %d: %w", member.Id, err)
		}
		built, err := view.prepare(ctx, member, m.at)
		if err != nil {
			return fmt.Errorf("prepare inbound %d: %w", member.Id, err)
		}
		built, _, err = view.pushFallbacks(ctx, built, m.at, func(sent *model.Inbound) error {
			here := view.where(sent, *m.at)
			if err := loosenInboundBase(ctx, here, view.node.Id); err != nil {
				return fmt.Errorf("record the push: %w", err)
			}
			return rt.PlaceInbound(ctx, sent, here, *m.at)
		})
		if err != nil {
			return fmt.Errorf("reconcile inbound %d: %w", member.Id, err)
		}
		if member == step.ib {
			aside = built
		}
	}
	at := *matches[step.ib.Id].at
	moved := *aside
	moved.Tag, moved.Port, moved.Enable = asideTag(at.Id), view.freePort(), false
	if err := loosenInboundBase(ctx, &moved, view.node.Id); err != nil {
		return fmt.Errorf("record the push of inbound %d: %w", step.ib.Id, err)
	}
	if err := rt.PlaceInbound(ctx, aside, &moved, at); err != nil {
		return fmt.Errorf("set inbound %d aside: %w", step.ib.Id, err)
	}
	link := view.links.to(step.ib.Id, at.Id, moved.Tag, moved.Tag, rt.CatalogConfigMark())
	if err := persistInboundLink(ctx, deliveredFingerprintGuard{
		inboundID: step.ib.Id, nodeID: view.node.Id, generation: dbGen, remote: rt, links: view.links, link: &link,
	}); err != nil {
		return fmt.Errorf("set inbound %d aside: %w", step.ib.Id, err)
	}
	view.links.byInbound[step.ib.Id] = link
	at.Tag, at.Port = moved.Tag, moved.Port
	m := matches[step.ib.Id]
	m.at = &at
	matches[step.ib.Id] = m
	return nil
}

// where is built with the tag and the listener that the node still has for it.
func (v *nodeInboundView) where(built *model.Inbound, at runtime.RemoteInboundOption) *model.Inbound {
	here := *built
	here.Tag, here.Port, here.Listen = at.Tag, at.Port, at.Listen
	if known := v.links.nodeTag(built); v.links.sameTag(known, here.Tag) {
		here.Tag = known
	}
	return &here
}

// pushWhereItIs brings the node everything new about an inbound but the place it cannot take yet: a client
// cut off here must not stay connected there because of a port.
func (s *InboundService) pushWhereItIs(ctx context.Context, rt *runtime.Remote, view *nodeInboundView, built *model.Inbound,
	at runtime.RemoteInboundOption, dbGen uint64,
) error {
	if at.Tag == asideTag(at.Id) {
		// It is switched off there until its own place comes free.
		return nil
	}
	here := view.where(built, at)
	if len(here.RemovedClients) == 0 && !runtime.InboundChangedSinceBase(here, view.node.Id) {
		return nil
	}
	built, _, err := view.pushFallbacks(ctx, built, &at, func(sent *model.Inbound) error {
		here = view.where(sent, at)
		return rt.PlaceInbound(ctx, sent, here, at)
	})
	if err != nil {
		return errors.Join(err, loosenInboundBase(ctx, here, view.node.Id))
	}
	guard := deliveredFingerprintGuard{inboundID: built.Id, nodeID: view.node.Id, generation: dbGen, remote: rt, rosterMark: built.RosterRemovalMark}
	return persistInboundDeliveredFingerprint(ctx, guard, here)
}

// pushFallbacks sends built. A node that takes no fallback to what does not serve there gets it again without the
// rules it refused, as they must not keep the rest back; withheld is then why those are still owed.
func (v *nodeInboundView) pushFallbacks(ctx context.Context, built *model.Inbound, at *runtime.RemoteInboundOption,
	send func(*model.Inbound) error,
) (sent *model.Inbound, withheld, err error) {
	refused := send(built)
	if !errors.Is(refused, wirecodec.InboundFallbackInvalid) {
		return built, nil, refused
	}
	dests, named := errors.AsType[wirecodec.RefusedFallbacks](refused)
	if !named {
		// A build that does not tell takes any rule to where the inbound has one already.
		for _, rule := range settingsFallbacks(built.Settings) {
			dests = append(dests, ruleDest(rule))
		}
		if dests, err = v.notThere(ctx, dests, at); err != nil {
			return built, nil, errors.Join(refused, err)
		}
	}
	reduced, err := withFallbacksWhere(built, func(rule map[string]any) bool { return !slices.Contains(dests, ruleDest(rule)) })
	if err != nil || reduced == built {
		return built, nil, errors.Join(refused, err)
	}
	return reduced, refused, send(reduced)
}

// notThere picks the dests that the node's copy has no fallback to.
func (v *nodeInboundView) notThere(ctx context.Context, dests []string, at *runtime.RemoteInboundOption) ([]string, error) {
	if len(dests) == 0 || at == nil {
		return dests, nil
	}
	copied, err := v.content(ctx, at.Id)
	if err != nil || copied == nil {
		return dests, err
	}
	there := settingsFallbacks(copied.Settings)
	return slices.DeleteFunc(slices.Clone(dests), func(dest string) bool {
		return slices.ContainsFunc(there, func(rule map[string]any) bool { return ruleDest(rule) == dest })
	}), nil
}

func (v *nodeInboundView) freePort() int {
	for {
		port := 20000 + rand.N(40000)
		if !slices.ContainsFunc(v.remote, func(held runtime.RemoteInboundOption) bool { return held.Port == port }) {
			return port
		}
	}
}

var errPlaceNotLeft = errors.New("the node has not moved it yet")

// waits is why an inbound cannot take its place yet; outcome has the inbounds this pass has tried, with a
// nil error for one that is out of its old place.
func (m nodeInboundMatch) waits(outcome map[int]error, ring []*model.Inbound) error {
	for _, owner := range m.behind {
		if slices.Contains(ring, owner) {
			continue
		}
		cause, tried := outcome[owner.Id]
		if !tried {
			cause = errPlaceNotLeft
		}
		if cause != nil {
			return fmt.Errorf("its place on the node is still held by inbound %d: %w", owner.Id, cause)
		}
	}
	return nil
}
