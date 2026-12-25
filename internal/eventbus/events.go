package eventbus

import "time"

// EventType identifies the kind of event flowing through the bus.
type EventType string

const (
	// Outbound health (observatory-driven)
	EventOutboundDown EventType = "outbound.down"
	EventOutboundUp   EventType = "outbound.up"

	// Xray core (local)
	EventXrayCrash EventType = "xray.crash"

	// Node health (heartbeat-driven)
	EventNodeDown EventType = "node.down"
	EventNodeUp   EventType = "node.up"

	// Proxy transfer checks
	EventNodeTrafficFailed        EventType = "node.traffic.failed"
	EventNodeTrafficRecovered     EventType = "node.traffic.recovered"
	EventOutboundTrafficFailed    EventType = "outbound.traffic.failed"
	EventOutboundTrafficRecovered EventType = "outbound.traffic.recovered"

	// System health
	EventCPUHigh    EventType = "cpu.high"
	EventMemoryHigh EventType = "memory.high"

	// Security
	EventLoginAttempt EventType = "login.attempt"

	// Client usage
	EventClientTrafficHigh EventType = "client.traffic.high"

	// Subscription leak detection
	EventSubLeakDetected EventType = "sub.leak.detected"
)

// Event is the unit of information flowing through the bus.
type Event struct {
	Type      EventType
	Source    string    // outbound tag, node name, client email, IP, etc.
	Data      any       // event-specific payload, may be nil
	Timestamp time.Time // when the event was detected
}

// OutboundHealthData carries observatory details for outbound events.
type OutboundHealthData struct {
	Delay int64  // last measured delay in ms, 0 if unknown
	Error string // last error if probe failed, empty if up
}

// NodeHealthData carries heartbeat details for node events.
type NodeHealthData struct {
	NodeId    int
	LatencyMs int
	CpuPct    float64
	MemPct    float64
	XrayState string // "running", "stopped", etc.
	XrayError string
}

// NodeTrafficData identifies the checked outbound and its consecutive failures.
type NodeTrafficData struct {
	Reason   string
	Failures int
	Tag      string
}

// IsOutboundTransfer identifies checks that already use the outbound tag as their source.
func (t EventType) IsOutboundTransfer() bool {
	return t == EventOutboundTrafficFailed || t == EventOutboundTrafficRecovered
}

// NotificationSource keeps each outbound on a node in a separate alert cooldown and Telegram card.
func (e Event) NotificationSource() string {
	if data, ok := e.Data.(*NodeTrafficData); !e.Type.IsOutboundTransfer() && ok && data != nil && data.Tag != "" {
		return e.Source + " → " + data.Tag
	}
	return e.Source
}

// LoginEventData carries login attempt details.
type LoginEventData struct {
	Username string
	IP       string
	Time     string
	Status   string // "success" or "fail"
	Reason   string
}

// SystemMetricData carries raw system metric values for threshold-based events.
type SystemMetricData struct {
	Percent   float64 // current usage percentage
	Threshold int     // configured threshold
}

// ClientTrafficData lists the clients one check found over the traffic limit,
// heaviest first; More counts those left off the list.
type ClientTrafficData struct {
	Clients []ClientTrafficUsage
	More    int
	LimitMB int
	Minutes int
}

// ClientTrafficUsage is the traffic one client used inside the window.
type ClientTrafficUsage struct {
	Email string
	Bytes int64
}

// SubLeakData reports subscriptions one check found fetched from more than LimitIPs distinct
// addresses within WindowHours. What does not fit one alert follows in the next.
type SubLeakData struct {
	Subscriptions []SubLeak
	LimitIPs      int
	WindowHours   int
}

// SubLeak is one such subscription. Label stands for it without being its bearer id.
type SubLeak struct {
	Label                 string
	Emails                []string
	MoreEmails            int
	MoreEmailsApprox      bool
	DistinctIPs           int
	DistinctIPsLowerBound bool
	SampleIPs             []string
}
