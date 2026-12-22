package job

import (
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/virtualtunnel"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// VirtualTrafficJob meters OpenVPN sessions and feeds them into normal client accounting.
type VirtualTrafficJob struct {
	inboundService service.InboundService
}

func NewVirtualTrafficJob() *VirtualTrafficJob { return new(VirtualTrafficJob) }

// virtualInboundTraffics turns tunnel session deltas into inbound and client
// rows, plus the direct outbound row the same bytes would have crossed.
func virtualInboundTraffics(usages []virtualtunnel.OpenVPNUsage) ([]*xray.Traffic, []*xray.ClientTraffic) {
	traffics := make([]*xray.Traffic, 0, len(usages)*2)
	var clients []*xray.ClientTraffic
	for _, usage := range usages {
		traffics = append(traffics,
			&xray.Traffic{IsInbound: true, Tag: usage.Tag, Up: usage.Up, Down: usage.Down},
			&xray.Traffic{IsOutbound: true, Tag: "direct", Up: usage.Up, Down: usage.Down},
		)
		for _, client := range usage.Clients {
			clients = append(clients, &xray.ClientTraffic{Email: client.Email, Up: client.Up, Down: client.Down})
		}
	}
	return traffics, clients
}

func (j *VirtualTrafficJob) Run() {
	usages, err := virtualtunnel.CollectOpenVPNUsage()
	if err != nil {
		logger.Warning("OpenVPN traffic collection:", err)
		return
	}
	traffics, clients := virtualInboundTraffics(usages)
	if len(traffics) > 0 {
		_, clientsDisabled, err := j.inboundService.AddTraffic(traffics, clients)
		if err != nil {
			logger.Warning("OpenVPN traffic accounting:", err)
		} else if clientsDisabled {
			virtualtunnel.RestartEnabledInbounds()
		}
	}
	emails, tags, err := virtualtunnel.OpenVPNOnline()
	if err != nil {
		logger.Warning("OpenVPN online collection:", err)
		return
	}
	j.inboundService.RefreshLocalOnlineClients(emails, tags)
}
