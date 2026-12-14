package service

import (
	"fmt"

	"google.golang.org/grpc/status"
)

// XrayOrigin identifies the panel path that initiated a lifecycle operation.
type XrayOrigin string

const (
	XrayOriginManual               XrayOrigin = "manual"
	XrayOriginConfigChange         XrayOrigin = "config_change"
	XrayOriginPendingRestart       XrayOrigin = "pending_restart"
	XrayOriginPanelStartup         XrayOrigin = "panel_startup"
	XrayOriginPanelShutdown        XrayOrigin = "panel_shutdown"
	XrayOriginWatchdog             XrayOrigin = "watchdog"
	XrayOriginClientDepletion      XrayOrigin = "client_depletion"
	XrayOriginTrafficAccounting    XrayOrigin = "traffic_accounting"
	XrayOriginNodeTrafficSync      XrayOrigin = "node_traffic_sync"
	XrayOriginTunnelHealth         XrayOrigin = "tunnel_health"
	XrayOriginSignal               XrayOrigin = "signal"
	XrayOriginBinaryUpdate         XrayOrigin = "binary_update"
	XrayOriginDatabaseRestore      XrayOrigin = "database_restore"
	XrayOriginInboundMoveCompleted XrayOrigin = "inbound_move_completed"
	XrayOriginGeodataUpdate        XrayOrigin = "geodata_update"
)

type hotApplyOutcome string

const (
	hotApplied        hotApplyOutcome = "applied"
	hotUnsupported    hotApplyOutcome = "unsupported_config"
	hotClientsRemoved hotApplyOutcome = "clients_removed"
	hotAPIUnavailable hotApplyOutcome = "api_unavailable"
	hotFailed         hotApplyOutcome = "failed"
)

type hotApplyFailure struct {
	uncertain bool
	step      string
	subject   string
	err       error
}

// code keeps the lifecycle entry to fixed fields; cause carries the core's own words.
func (f hotApplyFailure) code() string {
	return status.Code(f.err).String()
}

func (f hotApplyFailure) cause() string {
	if f.subject == "" {
		return fmt.Sprintf("hot apply: %s failed: %v", f.step, f.err)
	}
	return fmt.Sprintf("hot apply: %s %s failed: %v", f.step, f.subject, f.err)
}
