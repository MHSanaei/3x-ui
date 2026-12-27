package service

import (
	"context"
	"errors"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// launchedState is the config a launched core serves and the authority it was built at.
type launchedState struct {
	config        *xray.Config
	applySeq      uint64
	configEpoch   uint64
	dropGen       uint64
	revocationGen uint64
	// The core granted a client the desired config had lost, so it may hold that client's sessions.
	grantedRemovedClient bool
}

var errLaunchedCoreNeedsRestart = errors.New("the change has no runtime API on the launched core")

// applyChangesToLaunchedCore brings a core launched from an older config to the desired one
// over its own API: a removal made while it started is taken out here, not by starting over.
func (s *XrayService) applyChangesToLaunchedCore(ctx context.Context, core *xray.Process, failure *hotApplyFailure) (*launchedState, error) {
	// Read before the database: a removal committed after this build then shows as newer.
	state := &launchedState{dropGen: sessionDropRequestedGen.Load(), applySeq: xrayApplySeq.Add(1)}
	state.configEpoch, state.revocationGen = xrayState.currentBuildState()
	desired, err := s.getXrayConfig(database.GetDB().WithContext(ctx), false)
	if err != nil {
		return nil, err
	}
	launched := core.GetConfig()
	diff, hot := xray.ComputeHotDiff(launched, desired)
	if hot && len(diff.TuicRelayChanges) > 0 {
		desired = keepLaunchedTuicRelays(desired, diff.TuicRelayChanges)
		diff, hot = xray.ComputeHotDiff(launched, desired)
		s.SetToNeedReconcile()
	}
	if !hot {
		panelOpenVPN.Release(desired.OpenVPN)
		return nil, errLaunchedCoreNeedsRestart
	}
	if !diff.Empty() {
		api := xray.XrayAPI{}
		if err := api.InitForProcess(core.GetAPIPort(), core); err != nil {
			panelOpenVPN.Release(desired.OpenVPN)
			return nil, err
		}
		defer api.Close()
		if *failure = applyXrayHotDiffForProcess(core, &api, diff); failure.step != "" {
			panelOpenVPN.Release(desired.OpenVPN)
			return nil, errors.New(failure.cause())
		}
	}
	core.SetConfig(desired)
	persistHotConfig(core)
	state.config, state.grantedRemovedClient = desired, diff.DropsUsers()
	return state, nil
}

// keepLaunchedTuicRelays leaves relay replacement to the regular reconcile, which stages
// it behind the relay's readiness gate; the launched core keeps the relays it started with.
func keepLaunchedTuicRelays(desired *xray.Config, changes []xray.InboundReplacement) *xray.Config {
	kept := *desired
	kept.InboundConfigs = slices.Clone(desired.InboundConfigs)
	for _, change := range changes {
		if change.Next != nil {
			kept.InboundConfigs = slices.DeleteFunc(kept.InboundConfigs, func(inbound xray.InboundConfig) bool {
				return inbound.Tag == change.Next.Tag
			})
		}
		if change.Previous != nil {
			kept.InboundConfigs = append(kept.InboundConfigs, *change.Previous)
		}
	}
	return &kept
}
