package service

import (
	"context"
	"sync"
)

var nodeHealthEnrollments = struct {
	sync.Mutex
	byNode map[int]map[context.Context]context.CancelFunc
}{byNode: make(map[int]map[context.Context]context.CancelFunc)}

// WatchNodeHealthEnrollment cancels the observation when a node is enabled,
// disabled or deleted. The caller releases its registration when done.
func WatchNodeHealthEnrollment(parent context.Context, id int) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	nodeHealthEnrollments.Lock()
	if nodeHealthEnrollments.byNode[id] == nil {
		nodeHealthEnrollments.byNode[id] = make(map[context.Context]context.CancelFunc)
	}
	nodeHealthEnrollments.byNode[id][ctx] = cancel
	nodeHealthEnrollments.Unlock()
	return ctx, func() {
		cancel()
		nodeHealthEnrollments.Lock()
		defer nodeHealthEnrollments.Unlock()
		watches := nodeHealthEnrollments.byNode[id]
		delete(watches, ctx)
		if len(watches) == 0 {
			delete(nodeHealthEnrollments.byNode, id)
		}
	}
}

func invalidateNodeHealthEnrollment(id int) {
	nodeTraffic.Lock()
	delete(nodeTraffic.watches, id)
	nodeTraffic.Unlock()

	nodeHealthEnrollments.Lock()
	defer nodeHealthEnrollments.Unlock()
	for _, cancel := range nodeHealthEnrollments.byNode[id] {
		cancel()
	}
	delete(nodeHealthEnrollments.byNode, id)
}
