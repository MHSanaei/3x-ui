package job

import (
	"sync"

	"github.com/mhsanaei/3x-ui/v3/internal/database"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// unsavedUsage holds what a protocol server counted while the database could not take it. The server only
// tells what is new since the last reading, so that usage would never be charged otherwise.
type unsavedUsage struct {
	mu       sync.Mutex
	inbounds map[string]xray.Traffic
	// restores tells which data the usage was made on: a restore replaces it, and what it was charged to.
	restores uint64
	clients  map[unsavedClient]xray.ClientTraffic
}

type unsavedClient struct {
	inboundID int
	email     string
}

// Shared by the job and the flush at shutdown.
var unsavedMtprotoUsage, unsavedKernelUsage unsavedUsage

// submit charges the usage together with what is still unsaved, and keeps all of it when that fails.
func (u *unsavedUsage) submit(inboundService *service.InboundService, inbounds []*xray.Traffic, clients []*xray.ClientTraffic) (needRestart, clientsDisabled bool, err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if restores := database.RestoreGeneration(); u.inbounds == nil || u.restores != restores {
		u.restores = restores
		u.inbounds, u.clients = make(map[string]xray.Traffic), make(map[unsavedClient]xray.ClientTraffic)
	}
	for _, traffic := range inbounds {
		sum := *traffic
		sum.Up += u.inbounds[traffic.Tag].Up
		sum.Down += u.inbounds[traffic.Tag].Down
		u.inbounds[traffic.Tag] = sum
	}
	for _, traffic := range clients {
		client := unsavedClient{traffic.InboundId, traffic.Email}
		sum := *traffic
		sum.Up += u.clients[client].Up
		sum.Down += u.clients[client].Down
		u.clients[client] = sum
	}
	if len(u.inbounds) == 0 && len(u.clients) == 0 {
		return false, false, nil
	}
	allInbounds, allClients := make([]*xray.Traffic, 0, len(u.inbounds)), make([]*xray.ClientTraffic, 0, len(u.clients))
	for _, traffic := range u.inbounds {
		allInbounds = append(allInbounds, &traffic)
	}
	for _, traffic := range u.clients {
		allClients = append(allClients, &traffic)
	}
	if needRestart, clientsDisabled, err = inboundService.AddTraffic(allInbounds, allClients); err == nil {
		clear(u.inbounds)
		clear(u.clients)
	}
	return needRestart, clientsDisabled, err
}
