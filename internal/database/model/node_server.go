package model

import "fmt"

// SyntheticNodeGuid stands for the GUID of a node that reports none, or one that another node has too.
func SyntheticNodeGuid(nodeID int) string { return fmt.Sprintf("node:%d", nodeID) }

// ServerBelow is the origin of an inbound of n that does not run on n itself: a node also lists the
// inbounds of its own nodes. It is empty for one of n, and for all while n's own GUID is unknown.
func (n *Node) ServerBelow(origin string) string {
	if n.Guid == "" || origin == n.Guid || origin == SyntheticNodeGuid(n.Id) {
		return ""
	}
	return origin
}
