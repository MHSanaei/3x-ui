package service

import (
	"strconv"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
)

// TrafficCheckTitle keeps node names and tags separate so each notifier can escape them.
func TrafficCheckTitle(e eventbus.Event, tr func(string, ...string) string) string {
	key := "tgbot.messages.eventNodeTrafficFailed"
	switch e.Type {
	case eventbus.EventOutboundTrafficFailed:
		key = "tgbot.messages.eventOutboundTrafficFailed"
	case eventbus.EventOutboundTrafficRecovered:
		return tr("tgbot.messages.eventOutboundTrafficRecovered")
	case eventbus.EventNodeTrafficRecovered:
		return tr("tgbot.messages.eventNodeTrafficRecovered")
	}
	data, _ := e.Data.(*eventbus.NodeTrafficData)
	if data == nil || data.Failures <= 0 {
		return tr("pages.settings.eventNodeTrafficFailed")
	}
	title := tr(key, "Failures=="+strconv.Itoa(data.Failures))
	if data.Reason != "" {
		title += " · " + tr("pages.nodes.trafficMonitor.reasons."+data.Reason)
	}
	return title
}
