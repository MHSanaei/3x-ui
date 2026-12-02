package job

import (
	"github.com/mhsanaei/3x-ui/v3/internal/logger"
	"github.com/mhsanaei/3x-ui/v3/internal/mtproto"
	"github.com/mhsanaei/3x-ui/v3/internal/web/service"
	"github.com/mhsanaei/3x-ui/v3/internal/xray"
)

// MtprotoJob reconciles the running mtg sidecar processes against the enabled
// mtproto inbounds in the database, restarts any that crashed, and folds the
// per-client traffic scraped from each mtg /stats endpoint into the usual client
// and inbound traffic accounting.
type MtprotoJob struct {
	inboundService service.InboundService
}

// NewMtprotoJob creates a new mtproto reconcile/traffic job instance.
func NewMtprotoJob() *MtprotoJob {
	return new(MtprotoJob)
}

// Run reconciles desired mtproto inbounds with running mtg processes and records
// per-client traffic deltas and online status.
func (j *MtprotoJob) Run() {
	desired, err := j.inboundService.DesiredMtprotoInstances()
	if err != nil {
		logger.Warning("mtproto job: get desired instances failed:", err)
		return
	}

	routedTags := make(map[string]bool)
	for _, inst := range desired {
		if inst.RouteThroughXray {
			routedTags[inst.Tag] = true
		}
	}

	mgr := mtproto.GetManager()
	mgr.Reconcile(desired)

	deltas, fronted, onlineEmails, observedTags := mgr.CollectTraffic()
	traffics, clientTraffics := rollUpMtprotoTraffic(deltas, fronted, routedTags)

	if len(traffics) > 0 || len(clientTraffics) > 0 {
		if _, _, err := j.inboundService.AddTraffic(traffics, clientTraffics); err != nil {
			logger.Warning("mtproto job: add traffic failed:", err)
		}
	}

	j.inboundService.RefreshLocalOnlineClients(onlineEmails, observedTags)
}

// rollUpMtprotoTraffic turns scraped mtg deltas into inbound and client traffic.
// Fronted bytes join every inbound's total: mtg dials the fronting target itself, past Xray.
func rollUpMtprotoTraffic(
	deltas []mtproto.Traffic,
	fronted []mtproto.FrontedTraffic,
	routedTags map[string]bool,
) ([]*xray.Traffic, []*xray.ClientTraffic) {
	// xray_traffic_job already meters a routed inbound's client bytes through the bridge;
	// per-client deltas are always kept, since the bridge cannot tell mtproto users apart.
	clientTraffics := make([]*xray.ClientTraffic, 0, len(deltas))
	inboundUp := make(map[string]int64)
	inboundDown := make(map[string]int64)
	for _, d := range deltas {
		clientTraffics = append(clientTraffics, &xray.ClientTraffic{
			Email:                  d.Email,
			Up:                     d.Up,
			Down:                   d.Down,
			TrafficInboundID:       d.InboundID,
			TrafficObservationOnly: d.Up == 0 && d.Down == 0,
		})
		if !routedTags[d.Tag] && (d.Up > 0 || d.Down > 0) {
			inboundUp[d.Tag] += d.Up
			inboundDown[d.Tag] += d.Down
		}
	}
	for _, f := range fronted {
		inboundUp[f.Tag] += f.Up
		inboundDown[f.Tag] += f.Down
	}

	traffics := make([]*xray.Traffic, 0, len(inboundUp))
	for tag, up := range inboundUp {
		traffics = append(traffics, &xray.Traffic{
			IsInbound: true,
			Tag:       tag,
			Up:        up,
			Down:      inboundDown[tag],
		})
	}
	return traffics, clientTraffics
}
