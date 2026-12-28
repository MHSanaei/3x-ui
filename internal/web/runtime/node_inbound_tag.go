package runtime

import (
	"strings"

	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// An inbound the panel calls n<id>-x is x on node id. A node with nodes of its own can have an n<id>-x as
// well, which the panel calls n<id>-n<id>-x, so a tag names an inbound only together with its server.

// SameNodeServer compares where two inbounds of node run, by their origins. One of the node itself is never
// one of a node below it; two below it may be the same server under a new GUID.
func SameNodeServer(node *model.Node, a, b string) (same, possible bool) {
	below, otherBelow := node.ServerBelow(a), node.ServerBelow(b)
	return below == otherBelow, (below == "") == (otherBelow == "")
}

// heldInbound is what the node says about an inbound under one of its tags.
type heldInbound struct {
	id int
	// origin is empty while the node has not told it, as builds before it was part of the catalog.
	origin string
}

// NodeInboundIndex looks inbounds up in one listing of a node.
type NodeInboundIndex struct{ byTag map[string]heldInbound }

func IndexNodeInbounds(listed []RemoteInboundOption) NodeInboundIndex {
	held := make(map[string]heldInbound, len(listed))
	for _, ib := range listed {
		held[ib.Tag] = heldInbound{id: ib.Id, origin: ib.OriginNodeGuid}
	}
	return NodeInboundIndex{held}
}

// Find gives the id of the inbound of origin that the panel calls tag.
func (l NodeInboundIndex) Find(node *model.Node, tag, origin string) (int, bool) {
	return findHeld(l.byTag, node, tag, origin)
}

// findHeld looks under the tag a push gives the inbound, then under the n<id>- form older builds left on
// one side only.
func findHeld(held map[string]heldInbound, node *model.Node, tag, origin string) (int, bool) {
	prefix := nodeInboundTagPrefix(node.Id)
	forms := []string{tag, prefix + tag}
	if bare, prefixed := strings.CutPrefix(tag, prefix); prefixed {
		forms = []string{bare, tag}
	}
	likely := 0
	for _, form := range forms {
		entry, ok := held[form]
		if !ok {
			continue
		}
		if entry.origin == "" {
			return entry.id, true
		}
		same, possible := SameNodeServer(node, entry.origin, origin)
		if same {
			return entry.id, true
		}
		if possible && likely == 0 {
			likely = entry.id
		}
	}
	return likely, likely != 0
}

// cachedInboundID requires r.mu to be held.
func (r *Remote) cachedInboundID(tag, origin string) (int, bool) {
	if id, ok := findHeld(r.heldByTag, r.node, tag, origin); ok {
		return id, true
	}
	held, ok := r.heldByTag[r.adoptedAliases[tag]]
	return held.id, ok
}

// InboundID is the id the node gave ib, as last listed or pushed.
func (r *Remote) InboundID(ib *model.Inbound) (int, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cachedInboundID(ib.Tag, ib.OriginNodeGuid)
}

// noteHeld records that the node's inbound id now has the tag a push of tag gives it.
func (r *Remote) noteHeld(tag string, id int) {
	tag = stripNodeInboundTagPrefix(r.node.Id, tag)
	r.mu.Lock()
	defer r.mu.Unlock()
	next := heldInbound{id: id, origin: r.node.Guid}
	for known, held := range r.heldByTag {
		if held.id == id {
			next.origin = held.origin
			if known != tag {
				delete(r.heldByTag, known)
			}
		}
	}
	// Settings-only pushes do not supersede the catalog's ID mapping.
	if r.heldByTag[tag].id != id {
		r.catalogVersion++
	}
	r.heldByTag[tag] = next
}
