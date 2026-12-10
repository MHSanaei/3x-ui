package service

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/tuic"
	"github.com/mhsanaei/3x-ui/v3/internal/util/common"
	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

const checkpointRefreshDelay = time.Second

type checkpointStamp struct {
	process    *xray.Process
	authority  *runtime.Manager
	config     *xray.Config
	database   uint64
	credential [5]uint64
}

var (
	savedCheckpoint      atomic.Pointer[checkpointStamp]
	checkpointReadyCore  atomic.Pointer[xray.Process]
	checkpointRefreshing atomic.Bool
)

func sampleCheckpointStamp(process *xray.Process) checkpointStamp {
	sample := checkpointStamp{process: process, authority: runtime.GetManager(), database: database.ConnectionGeneration()}
	if process != nil {
		sample.config = process.GetConfig()
	}
	if sample.authority != nil {
		if local, ok := sample.authority.Local().(*runtime.Local); ok {
			sample.credential = local.ClientCredentialEpoch()
		}
	}
	return sample
}

func (sample checkpointStamp) stillCurrent() bool {
	return sample.process != nil && sample.process == currentXrayProcess() && sample.process.IsRunning() &&
		sample.credential[0]%2 == 0 && sample == sampleCheckpointStamp(sample.process)
}

// saveVerifiedCheckpoint is called under the lifecycle lock, after the
// candidate and its relay publication have succeeded.
func (s *XrayService) saveVerifiedCheckpoint(sample checkpointStamp, cfg *xray.Config) {
	if !sample.stillCurrent() {
		return
	}
	if sample.process.GetAPIPort() <= 0 {
		invalidateXrayCheckpoint()
		savedCheckpoint.Store(nil)
		return
	}
	if s.saveXrayCheckpoint(cfg) && sample.stillCurrent() {
		savedCheckpoint.Store(&sample)
		return
	}
	// A concurrent direct mutation could have crossed the atomic rename.
	// Keep the stamp dirty so the next idle tick can retry.
	invalidateXrayCheckpoint()
	savedCheckpoint.Store(nil)
}

// requestCheckpointRefresh never reads a roster or writes disk on the user
// RPC path. Racing mutations share one delayed readback; the restart tick
// retries failed or superseded attempts even if the config diff is empty.
func (s *XrayService) requestCheckpointRefresh() {
	if checkpointRefreshing.Load() {
		return
	}
	process := currentXrayProcess()
	if process == nil || process != checkpointReadyCore.Load() || !process.IsRunning() || process.GetAPIPort() <= 0 {
		return
	}
	sample := sampleCheckpointStamp(process)
	if saved := savedCheckpoint.Load(); sample.authority == nil || saved != nil && *saved == sample {
		return
	}
	if !checkpointRefreshing.CompareAndSwap(false, true) {
		return
	}
	common.GoRecover("xray checkpoint refresh", func() {
		defer checkpointRefreshing.Store(false)
		time.Sleep(checkpointRefreshDelay)
		if runtime.GetManager() == sample.authority && database.ConnectionGeneration() == sample.database && currentXrayProcess() == process {
			s.refreshVerifiedCheckpoint()
		}
	})
}

func (s *XrayService) refreshVerifiedCheckpoint() {
	end, allowed := BeginDatabaseWork()
	if !allowed {
		return
	}
	defer end()
	sample := sampleCheckpointStamp(currentXrayProcess())
	if !sample.stillCurrent() || sample.process != checkpointReadyCore.Load() || sample.process.GetAPIPort() <= 0 || sample.config == nil {
		return
	}
	if saved := savedCheckpoint.Load(); saved != nil && *saved == sample {
		return
	}
	tags := make(map[string]struct{}, len(sample.config.InboundConfigs))
	for i := range sample.config.InboundConfigs {
		tags[sample.config.InboundConfigs[i].Tag] = struct{}{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), xrayRecoveryReadWait+xrayReadinessWindow)
	defer cancel()
	current, err := s.buildXrayConfigFrom(database.GetDB().WithContext(ctx), true, func(inbound *model.Inbound) bool {
		_, ok := tags[inbound.Tag]
		return ok
	})
	// Only credentials on existing handlers can be materialized by this
	// path. Changes to listeners, sidecars, routing or other global sections
	// still require the ordinary reconcile and checkpoint publication.
	// Failed readback is not evidence against the existing checkpoint. Each
	// recovery still independently rechecks current authority and cutoffs.
	if err != nil {
		logger.Debug("xray checkpoint: deferring refresh after configuration read error")
		return
	}
	if !checkpointSameGlobals(sample.config, current) {
		return
	}
	diff, ok := xray.ComputeHotDiff(sample.config, current)
	if !ok || len(diff.AddedInbounds) != 0 || len(diff.RemovedInboundTags) != 0 ||
		len(diff.TuicRelayChanges) != 0 || len(diff.AddedOutbounds) != 0 ||
		len(diff.RemovedOutboundTags) != 0 || diff.RoutingConfig != nil || !sample.stillCurrent() {
		return
	}
	if err := sample.process.CheckEffectiveReady(ctx, xrayReadinessWindow, current); err != nil {
		logger.Debug("xray checkpoint: deferring refresh until the effective roster is confirmed")
		return
	}
	if !lock.TryLock() {
		return
	}
	defer lock.Unlock()
	if !sample.stillCurrent() || sample.process != checkpointReadyCore.Load() {
		return
	}

	// Relay account changes use the normal reconcile. The checkpoint worker
	// must not pause a healthy relay just to save unrelated Xray user edits.
	for _, inbound := range current.InboundConfigs {
		if inbound.TuicRelay {
			if gate := tuic.ManagedRelayGate(inbound.Port); gate != nil && !gate.ReadyFor(inbound.TuicInboundID) {
				return
			}
		}
	}
	s.saveVerifiedCheckpoint(sample, current)
}
