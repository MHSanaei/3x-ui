package service

import (
	"testing"
	"time"
)

func TestClientFanoutAdmitsHealthyNodeBeforeSlowNodeFillsSlots(t *testing.T) {
	slow, healthy := 1, 2
	release := make(chan struct{})
	healthyStarted := make(chan struct{})
	applies := make([]inboundApply, 0, inboundFanoutConcurrency+1)
	for i := range inboundFanoutConcurrency {
		applies = append(applies, inboundApply{id: i + 1, nodeID: &slow, run: func() (bool, error) {
			<-release
			return false, nil
		}})
	}
	applies = append(applies, inboundApply{id: len(applies) + 1, nodeID: &healthy, run: func() (bool, error) {
		close(healthyStarted)
		return false, nil
	}})
	done := make(chan error, 1)
	go func() {
		_, err := fanoutInboundApplies(applies)
		done <- err
	}()
	defer func() {
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-healthyStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("healthy node waited for a slow node to free a slot")
	}
}
