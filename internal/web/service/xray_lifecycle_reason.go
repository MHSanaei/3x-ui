package service

// XrayOrigin identifies the panel path that initiated a lifecycle operation.
type XrayOrigin string

const (
	XrayOriginManual          XrayOrigin = "manual"
	XrayOriginConfigChange    XrayOrigin = "config_change"
	XrayOriginPendingRestart  XrayOrigin = "pending_restart"
	XrayOriginPanelStartup    XrayOrigin = "panel_startup"
	XrayOriginPanelShutdown   XrayOrigin = "panel_shutdown"
	XrayOriginWatchdog        XrayOrigin = "watchdog"
	XrayOriginClientDepletion XrayOrigin = "client_depletion"
	XrayOriginTunnelHealth    XrayOrigin = "tunnel_health"
	XrayOriginSignal          XrayOrigin = "signal"
	XrayOriginBinaryUpdate    XrayOrigin = "binary_update"
	XrayOriginDatabaseRestore XrayOrigin = "database_restore"
	XrayOriginGeodataUpdate   XrayOrigin = "geodata_update"
)

type hotApplyOutcome string

const (
	hotApplied        hotApplyOutcome = "applied"
	hotUnsupported    hotApplyOutcome = "unsupported_config"
	hotClientsRemoved hotApplyOutcome = "clients_removed"
	hotAPIUnavailable hotApplyOutcome = "api_unavailable"
	hotFailed         hotApplyOutcome = "failed"
)
