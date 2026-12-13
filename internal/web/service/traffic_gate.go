package service

import (
	"errors"
	"sync"
)

var (
	ErrTrafficAccountingUnavailable = errors.New("traffic accounting coordination unavailable")

	trafficAccountingGateMu sync.RWMutex
	trafficAccountingGate   TrafficAccountingGate
)

// TrafficAccountingGate pauses polling and drains its outstanding sample.
type TrafficAccountingGate interface {
	PauseAndDrain() (resume func(), err error)
}

// RegisterTrafficAccountingGate wires the panel's Xray traffic job into rename
// admission; tests replace it with a deterministic gate.
func RegisterTrafficAccountingGate(gate TrafficAccountingGate) {
	trafficAccountingGateMu.Lock()
	trafficAccountingGate = gate
	trafficAccountingGateMu.Unlock()
}

func pauseTrafficAccounting() (func(), error) {
	trafficAccountingGateMu.RLock()
	gate := trafficAccountingGate
	trafficAccountingGateMu.RUnlock()
	if gate == nil {
		return nil, ErrTrafficAccountingUnavailable
	}
	return gate.PauseAndDrain()
}
