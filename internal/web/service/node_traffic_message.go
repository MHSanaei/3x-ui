package service

import (
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
)

// NodeTrafficTitle keeps node names and tags separate so each notifier can escape them.
func NodeTrafficTitle(e eventbus.Event, tr func(string, ...string) string) string {
	if e.Type == eventbus.EventNodeTrafficRecovered {
		return tr("tgbot.messages.eventNodeTrafficRecovered")
	}
	data, _ := e.Data.(*eventbus.NodeTrafficData)
	if data == nil || data.Failures <= 0 {
		return tr("pages.settings.eventNodeTrafficFailed")
	}
	title := tr("tgbot.messages.eventNodeTrafficFailed", "Failures=="+strconv.Itoa(data.Failures))
	if data.Reason != "" {
		title += " · " + tr("pages.nodes.trafficMonitor.reasons."+data.Reason)
	}
	return title
}
