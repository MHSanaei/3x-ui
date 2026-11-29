package service

import "google.golang.org/grpc/status"

// XrayOrigin identifies the panel path that initiated a lifecycle operation.
type XrayOrigin string

const (
	XrayOriginManual            XrayOrigin = "manual"
	XrayOriginConfigChange      XrayOrigin = "config_change"
	XrayOriginPendingRestart    XrayOrigin = "pending_restart"
	XrayOriginPanelStartup      XrayOrigin = "panel_startup"
	XrayOriginPanelShutdown     XrayOrigin = "panel_shutdown"
	XrayOriginWatchdog          XrayOrigin = "watchdog"
	XrayOriginClientDepletion   XrayOrigin = "client_depletion"
	XrayOriginTrafficAccounting XrayOrigin = "traffic_accounting"
	XrayOriginNodeTrafficSync   XrayOrigin = "node_traffic_sync"
	XrayOriginTunnelHealth      XrayOrigin = "tunnel_health"
	XrayOriginSignal            XrayOrigin = "signal"
	XrayOriginBinaryUpdate      XrayOrigin = "binary_update"
	XrayOriginDatabaseRestore   XrayOrigin = "database_restore"
	XrayOriginGeodataUpdate     XrayOrigin = "geodata_update"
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
	step string
	err  error
}

func (f hotApplyFailure) code() string {
	// Core error messages can include identifiers or credentials. Log only
	// the fixed operation name and the canonical gRPC code.
	return status.Code(f.err).String()
}
