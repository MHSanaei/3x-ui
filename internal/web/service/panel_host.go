package service

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/database/model"
)

// panelHost is the last host an authenticated panel request arrived on. The bot
// runs without a request, so it borrows this to build links the admin can open.
var (
	panelHost    atomic.Pointer[string]
	panelHostMu  sync.Mutex
	panelHostKey = "webPanelHost"
)

// RememberPanelHost records the host a panel request was served on; the bot
// borrows it and persists it so links survive a restart.
func RememberPanelHost(raw string) {
	host := extractHostname(strings.TrimSpace(raw))
	if !reachablePanelHost(host) || host == PanelHost() {
		return
	}
	panelHostMu.Lock()
	defer panelHostMu.Unlock()
	if current := panelHost.Load(); current != nil && *current == host {
		return
	}
	panelHost.Store(&host)
	if database.GetDB() == nil {
		return
	}
	_ = (&SettingService{}).saveSetting(panelHostKey, host)
}

// PanelHost returns the last usable panel host, or "" before one was seen.
func PanelHost() string {
	if host := panelHost.Load(); host != nil {
		return *host
	}
	panelHostMu.Lock()
	defer panelHostMu.Unlock()
	if host := panelHost.Load(); host != nil {
		return *host
	}
	if database.GetDB() == nil {
		return ""
	}
	setting, err := (&SettingService{}).getSetting(panelHostKey)
	if err != nil || !reachablePanelHost(setting.Value) {
		return ""
	}
	host := setting.Value
	panelHost.Store(&host)
	return host
}

// ForgetPanelHost clears the remembered panel host along with its persisted copy.
func ForgetPanelHost() {
	panelHost.Store(nil)
	if database.GetDB() == nil {
		return
	}
	_ = database.GetDB().Where("key = ?", panelHostKey).Delete(&model.Setting{}).Error
}

func reachablePanelHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" || strings.EqualFold(host, "localhost") {
		return false
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return !ip.IsLoopback() && !ip.IsUnspecified()
	}
	return true
}
