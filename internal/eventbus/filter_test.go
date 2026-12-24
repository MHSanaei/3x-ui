package eventbus

import "testing"

func TestTransferNotificationSettings(t *testing.T) {
	const failed = "outbound.up, node.traffic.failed "
	const recovered = "node.traffic.recovered"
	for _, kind := range []EventType{EventNodeTrafficFailed, EventOutboundTrafficFailed} {
		if !kind.EnabledIn(failed) || kind.EnabledIn(recovered) || kind.EnabledIn("outbound.down") {
			t.Errorf("unexpected failure setting for %q", kind)
		}
	}
	for _, kind := range []EventType{EventNodeTrafficRecovered, EventOutboundTrafficRecovered} {
		if !kind.EnabledIn(recovered) || kind.EnabledIn(failed) || kind.EnabledIn("outbound.up") {
			t.Errorf("unexpected recovery setting for %q", kind)
		}
	}
	if !EventOutboundUp.EnabledIn(failed) || EventOutboundDown.EnabledIn(failed) || EventOutboundTrafficFailed.EnabledIn("") {
		t.Error("unrelated or empty selections must not enable transfer notifications")
	}
}
