package service

import (
	"bytes"
	"errors"
	"slices"

	"github.com/mhsanaei/3x-ui/v3/internal/web/runtime"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// LocalRuntimeDeps bridges the local runtime to the core this service owns.
func (s *XrayService) LocalRuntimeDeps() runtime.LocalDeps {
	return runtime.LocalDeps{
		APIPort:                 s.GetXrayAPIPort,
		SetNeedRestart:          s.SetToNeedRestart,
		RequestReconcile:        s.SetToNeedReconcile,
		ApplyWithTrafficRouting: s.applyWithTrafficRouting,
		InboundApplied: func(inbound *xray.InboundConfig) {
			if process := currentXrayProcess(); process != nil {
				process.PutInbound(inbound)
			}
		},
		InboundRemoved: func(tag string) {
			if process := currentXrayProcess(); process != nil {
				process.DropInbound(tag)
			}
		},
	}
}

var errTrafficRoutingBusy = errors.New("Xray is reconciling; apply this change through the next reconciliation")

func (s *XrayService) applyWithTrafficRouting(
	api *xray.XrayAPI, change runtime.TrafficRoutingChange, apply func() error,
) error {
	// Ordinary hot adds can overlap. A routing policy change still excludes
	// them, so an account cannot enter the core before its rule is installed.
	if !lock.TryRLock() {
		return errTrafficRoutingBusy
	}
	process := currentXrayProcess()
	if process == nil || process.GetConfig() == nil || len(process.GetConfig().TrafficRoutingTemplate) == 0 {
		defer lock.RUnlock()
		return apply()
	}
	lock.RUnlock()
	// A caller may hold a database transaction needed by the reconcile.
	if !lock.TryLock() {
		return errTrafficRoutingBusy
	}
	defer lock.Unlock()
	process = currentXrayProcess()
	if process == nil {
		return apply()
	}
	current := process.GetConfig()
	if current == nil || len(current.TrafficRoutingTemplate) == 0 {
		return apply()
	}
	if !process.IsRunning() {
		return ErrXrayNotRunning
	}
	next := *current
	next.InboundConfigs = slices.Clone(current.InboundConfigs)
	if change.Inbound != nil {
		index := slices.IndexFunc(next.InboundConfigs, func(inbound xray.InboundConfig) bool {
			return inbound.Tag == change.Inbound.Tag
		})
		if index < 0 {
			next.InboundConfigs = append(next.InboundConfigs, *change.Inbound)
		} else {
			next.InboundConfigs[index] = *change.Inbound
		}
	} else {
		index := slices.IndexFunc(next.InboundConfigs, func(inbound xray.InboundConfig) bool { return inbound.Tag == change.Tag })
		if index < 0 {
			return errors.New("Xray inbound was not found in the routing configuration")
		}
		inbound := &next.InboundConfigs[index]
		if !slices.Contains(inbound.TrafficRoutingUsers, change.Alias) {
			inbound.TrafficRoutingUsers = append(slices.Clone(inbound.TrafficRoutingUsers), change.Alias)
		}
	}
	next.ScopeTrafficRouting(current.TrafficRoutingTemplate)
	changed := !bytes.Equal(next.RouterConfig, current.RouterConfig)
	if changed {
		if err := api.ApplyRoutingConfig(next.RouterConfig); err != nil {
			return err
		}
		balancerOverrides.reapply(process, api, &next)
	}
	if err := apply(); err != nil {
		if change.Inbound != nil {
			if changed {
				if restore := api.ApplyRoutingConfig(current.RouterConfig); restore != nil {
					return errors.Join(err, restore)
				}
				balancerOverrides.reapply(process, api, current)
			}
			return err
		}
		// A multi-peer add can partially succeed. Keep its routing until reconcile.
		process.SetConfig(&next)
		return err
	}
	process.SetConfig(&next)
	return nil
}
