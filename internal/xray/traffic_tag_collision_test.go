package xray

import (
	"errors"
	"sync"
	"testing"
)

// TestProcessTrafficDoesNotCollideInboundAndOutboundTags verifies that an
// inbound and an outbound sharing the same tag maintain independent counters.
func TestProcessTrafficDoesNotCollideInboundAndOutboundTags(t *testing.T) {
	trafficMap := make(map[string]*Traffic)

	processTraffic([]string{"inbound>>>shared>>>uplink", "inbound", "shared", "uplink"}, 111, trafficMap)
	processTraffic([]string{"inbound>>>shared>>>downlink", "inbound", "shared", "downlink"}, 222, trafficMap)
	processTraffic([]string{"outbound>>>shared>>>uplink", "outbound", "shared", "uplink"}, 333, trafficMap)
	processTraffic([]string{"outbound>>>shared>>>downlink", "outbound", "shared", "downlink"}, 444, trafficMap)

	if len(trafficMap) != 2 {
		t.Fatalf("len(trafficMap) = %d, want 2 (separate inbound and outbound entries)", len(trafficMap))
	}

	var gotIn, gotOut *Traffic
	for _, tr := range trafficMap {
		if tr.Tag != "shared" {
			t.Fatalf("unexpected tag %q", tr.Tag)
		}
		if tr.IsInbound && !tr.IsOutbound {
			gotIn = tr
		} else if tr.IsOutbound && !tr.IsInbound {
			gotOut = tr
		} else {
			t.Fatalf("invalid direction flags: %+v", tr)
		}
	}
	if gotIn == nil || gotIn.Up != 111 || gotIn.Down != 222 {
		t.Fatalf("inbound traffic = %+v, want Up=111 Down=222", gotIn)
	}
	if gotOut == nil || gotOut.Up != 333 || gotOut.Down != 444 {
		t.Fatalf("outbound traffic = %+v, want Up=333 Down=444", gotOut)
	}
}

// TestStartFencedConcurrentSetConfigRaceSafe exercises StartFenced snapshotting
// p.config under p.mu.RLock while SetConfig mutates it concurrently.
func TestStartFencedConcurrentSetConfigRaceSafe(t *testing.T) {
	t.Setenv("XUI_LOG_FOLDER", t.TempDir())
	p := NewProcess(&Config{
		InboundConfigs: []InboundConfig{{Tag: "api", Port: 10085}},
	})
	abortLaunch := errors.New("abort before launch")

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Go(func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			p.SetConfig(&Config{
				InboundConfigs: []InboundConfig{{Tag: "api", Port: 10085 + (i % 3)}},
			})
		}
	})

	for range 50 {
		err := p.StartFenced(func(func() error) error {
			return abortLaunch
		})
		if !errors.Is(err, abortLaunch) {
			close(stop)
			wg.Wait()
			t.Fatalf("StartFenced() err = %v, want %v", err, abortLaunch)
		}
	}
	close(stop)
	wg.Wait()
}
