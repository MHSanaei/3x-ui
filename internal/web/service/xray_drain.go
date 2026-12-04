package service

import (
	"context"
	"errors"

	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// GetDrainedXrayTraffic reads the final sample through the normal accounting baseline.
// The caller supplies a runtime worker barrier and holds the inbound fence.
func (s *XrayService) GetDrainedXrayTraffic(ctx context.Context, expected *xray.Process, tag string, port int, checkWorkers func(context.Context) error) ([]*xray.Traffic, []*xray.ClientTraffic, error) {
	s.trafficMu.Lock()
	defer s.trafficMu.Unlock()

	if expected == nil || s.trafficProcess != expected || currentXrayProcess() != expected || !expected.IsRunning() {
		return nil, nil, errors.New("the expected Xray process has no current accounting baseline")
	}
	if checkWorkers == nil {
		return nil, nil, errors.New("final inbound accounting requires a verified runtime worker barrier")
	}
	pid, _ := expected.LifecycleState()
	if err := s.trafficAPI.Init(expected.GetAPIPort()); err != nil {
		return nil, nil, err
	}
	defer s.trafficAPI.Close()

	confirm := func(ctx context.Context) error {
		if currentXrayProcess() != expected || !expected.IsRunning() {
			return errors.New("Xray process changed before inbound drain confirmation")
		}
		if err := s.trafficAPI.CheckTCPInboundSocketsClosed(ctx, pid, tag, port); err != nil {
			return err
		}
		if err := checkWorkers(ctx); err != nil {
			return err
		}
		if currentXrayProcess() != expected || !expected.IsRunning() {
			return errors.New("Xray process changed during inbound drain confirmation")
		}
		return nil
	}
	if err := confirm(ctx); err != nil {
		return nil, nil, err
	}
	return s.trafficAPI.GetCompleteTraffic(ctx, confirm)
}
