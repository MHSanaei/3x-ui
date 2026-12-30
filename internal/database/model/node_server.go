package model

import (
	"fmt"
	"strings"
)

const syntheticNodeGuidPrefix = "node:"

// SyntheticNodeGuid stands for the GUID of a node that reports none, or one that another node has too.
func SyntheticNodeGuid(nodeID int) string {
	return fmt.Sprintf("%s%d", syntheticNodeGuidPrefix, nodeID)
}

// ScopedKey is a server's key as n reports it, made fit for this panel. One that n made up for a node of its
// own counts n's nodes, and would be taken for one of this panel's.
func (n *Node) ScopedKey(reported string) string {
	if !strings.HasPrefix(reported, syntheticNodeGuidPrefix) {
		return reported
	}
	return SyntheticNodeGuid(n.Id) + "/" + reported
}

// NodeTagPrefix marks the tags this panel gives the inbounds of a node whose own tag it cannot use as it is.
func NodeTagPrefix(nodeID int) string { return fmt.Sprintf("n%d-", nodeID) }

// TagThere is what n calls the inbound this panel calls tag. A node can have tags that look like n<id>-x
// itself, and the panel calls such an inbound n<id>-n<id>-x.
func (n *Node) TagThere(tag string) string { return strings.TrimPrefix(tag, NodeTagPrefix(n.Id)) }

// ServerBelow is the origin of an inbound of n that does not run on n itself: a node also lists the
// inbounds of its own nodes. It is empty for one of n, and for all while n's own GUID is unknown.
func (n *Node) ServerBelow(origin string) string {
	if n.Guid == "" || origin == n.Guid || origin == SyntheticNodeGuid(n.Id) {
		return ""
	}
	return origin
}
