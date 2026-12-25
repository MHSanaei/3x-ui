package wechat

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v3/internal/eventbus"
)

func TestSubscriberFiltersEventsAndUsesIndependentWechatThresholds(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "cpu.high,memory.high,node.down", "wechatCpu": "80", "wechatMemory": "70",
		"tgCpu": "1", "tgMemory": "1", "discordCpu": "1", "discordMemory": "1", "wechatLang": "en-US",
	})
	var payloads []Envelope
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		var payload Envelope
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		payloads = append(payloads, payload)
	})
	subscriber := NewSubscriber(settings, svc)
	for _, event := range []eventbus.Event{
		{Type: eventbus.EventCPUHigh, Data: eventbus.SystemMetricData{Percent: 79}},
		{Type: eventbus.EventMemoryHigh, Data: &eventbus.SystemMetricData{Percent: 69}},
		{Type: eventbus.EventOutboundDown, Source: "filtered"},
		{Type: eventbus.EventCPUHigh, Data: eventbus.SystemMetricData{Percent: 85}},
		{Type: eventbus.EventMemoryHigh, Data: &eventbus.SystemMetricData{Percent: 75}},
		{Type: eventbus.EventNodeDown, Source: "node-a"},
	} {
		subscriber.HandleEvent(event)
	}
	if len(payloads) != 3 || payloads[0].Event != "cpu.high" || payloads[1].Event != "memory.high" || payloads[2].Event != "node.down" {
		t.Fatalf("event filters or independent thresholds failed: %+v", payloads)
	}
}

func TestSubscriberFailedSendDoesNotConsumeSuccessfulSendCooldown(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "node.down", "wechatLang": "en-US",
	})
	var calls int
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	subscriber := NewSubscriber(settings, svc)
	clock := time.Unix(1000, 0)
	subscriber.now = func() time.Time { return clock }
	event := eventbus.Event{Type: eventbus.EventNodeDown, Source: "node-a"}
	subscriber.HandleEvent(event)
	subscriber.HandleEvent(event)
	subscriber.HandleEvent(event)
	if calls != 2 {
		t.Fatalf("failure consumed cooldown or success was duplicated: %d requests", calls)
	}
	clock = clock.Add(time.Minute)
	subscriber.HandleEvent(event)
	if calls != 3 {
		t.Fatalf("cooldown did not expire: %d requests", calls)
	}
}

func TestLoginFailureDoesNotSuppressSuccessFromTheSameIP(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "login.attempt", "wechatLang": "en-US",
	})
	var texts []string
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		var payload Envelope
		_ = json.NewDecoder(r.Body).Decode(&payload)
		texts = append(texts, payload.Text)
	})
	subscriber := NewSubscriber(settings, svc)
	for _, status := range []string{"fail", "success", "success"} {
		subscriber.HandleEvent(eventbus.Event{
			Type: eventbus.EventLoginAttempt, Source: "203.0.113.10",
			Data: eventbus.LoginEventData{IP: "203.0.113.10", Username: "test", Status: status},
		})
	}
	if len(texts) != 2 || !strings.Contains(texts[0], "Login Failed") || !strings.Contains(texts[1], "Login Success") {
		t.Fatalf("login success was lost after failure: %q", texts)
	}
}

func TestSubscriberSupportsAllNativeEventsWithoutFilesOrGlobalBotLocale(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "outbound.down,outbound.up,node.down,node.up,node.traffic.failed,node.traffic.recovered,xray.crash,cpu.high,memory.high,login.attempt",
		"wechatCpu":           "50", "wechatMemory": "50", "wechatLang": "en-US", "tgLang": "ru-RU",
	})
	var received []string
	var texts []string
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload Envelope
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Error(err)
		}
		if payload.Type != "event" || payload.Text == "" || payload.ID == "" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("invalid event request: %s", body)
		}
		received = append(received, payload.Event)
		texts = append(texts, payload.Text)
	})
	subscriber := NewSubscriber(settings, svc)
	events := []eventbus.Event{
		{Type: eventbus.EventOutboundDown, Source: "proxy-a", Data: eventbus.OutboundHealthData{Error: "connection refused"}},
		{Type: eventbus.EventOutboundUp, Source: "proxy-a", Data: &eventbus.OutboundHealthData{Delay: 18}},
		{Type: eventbus.EventNodeDown, Source: "node-a", Data: &eventbus.NodeHealthData{XrayError: "stopped"}},
		{Type: eventbus.EventNodeUp, Source: "node-a", Data: eventbus.NodeHealthData{LatencyMs: 20}},
		{Type: eventbus.EventXrayCrash, Data: "process exited"},
		{Type: eventbus.EventCPUHigh, Data: eventbus.SystemMetricData{Percent: 90}},
		{Type: eventbus.EventMemoryHigh, Data: eventbus.SystemMetricData{Percent: 90}},
		{Type: eventbus.EventLoginAttempt, Source: "203.0.113.10", Data: eventbus.LoginEventData{Username: "test", IP: "203.0.113.10", Status: "success"}},
		{Type: eventbus.EventNodeTrafficFailed, Source: "node-a", Data: &eventbus.NodeTrafficData{Failures: 3, Tag: "v6"}},
		{Type: eventbus.EventNodeTrafficFailed, Source: "node-a", Data: &eventbus.NodeTrafficData{Failures: 3, Tag: "v4"}},
		{Type: eventbus.EventNodeTrafficRecovered, Source: "node-a", Data: &eventbus.NodeTrafficData{Tag: "v6"}},
		{Type: eventbus.EventOutboundTrafficFailed, Source: "proxy-a", Data: &eventbus.NodeTrafficData{Failures: 3, Tag: "proxy-a"}},
		{Type: eventbus.EventOutboundTrafficRecovered, Source: "proxy-a", Data: &eventbus.NodeTrafficData{Tag: "proxy-a"}},
	}
	for _, event := range events {
		subscriber.HandleEvent(event)
	}
	if len(received) != len(events) {
		t.Fatalf("expected all event types, got %v", received)
	}
	for i, event := range events {
		if received[i] != string(event.Type) {
			t.Fatalf("event %d became %q", i, received[i])
		}
	}
	if !strings.Contains(texts[8], "The node panel is reachable, but the proxy transfer check failed (3 in a row).") || !strings.Contains(texts[8], "node-a → v6") ||
		!strings.Contains(texts[9], "The node panel is reachable") || !strings.Contains(texts[9], "node-a → v4") ||
		!strings.Contains(texts[10], "The proxy transfer check is passing again.") || !strings.Contains(texts[10], "node-a → v6") {
		t.Fatalf("unexpected node traffic messages: %q", texts[8:])
	}
	if !strings.Contains(texts[11], "The outbound transfer check failed (3 in a row).") || strings.Count(texts[11], "proxy-a") != 1 ||
		!strings.Contains(texts[12], "The outbound transfer check is passing again.") || strings.Count(texts[12], "proxy-a") != 1 {
		t.Fatalf("unexpected outbound transfer messages: %q", texts[11:])
	}
	if !strings.Contains(texts[4], "Xray Core Crashed") {
		t.Fatalf("Telegram's global Russian locale changed WeChat text: %s", texts[4])
	}
}

func TestSubscriberListsHeavyClientsOneToALine(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "client.traffic.high", "wechatLang": "en-US",
	})
	var texts []string
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload Envelope
		if err := json.Unmarshal(body, &payload); err != nil || payload.Event != "client.traffic.high" {
			t.Errorf("invalid event request: %s (%v)", body, err)
		}
		// The envelope opens with a line naming this host.
		_, alert, _ := strings.Cut(payload.Text, "\n")
		texts = append(texts, alert)
	})
	clients := []eventbus.ClientTrafficUsage{
		{Email: "alice", Bytes: 7 << 30},
		{Email: "bob", Bytes: 5<<30 + 512<<20},
	}
	const listed = "3x-ui · Client traffic over 5000 MB within 30 minutes\nalice — 7.00GB\nbob — 5.50GB"
	subscriber := NewSubscriber(settings, svc)
	for i, more := range []int{0, 3} {
		subscriber.HandleEvent(eventbus.Event{
			Type:   eventbus.EventClientTrafficHigh,
			Source: clients[i].Email,
			Data:   &eventbus.ClientTrafficData{Clients: clients, More: more, LimitMB: 5000, Minutes: 30},
		})
	}
	want := []string{listed, listed + "\n…and 3 more"}
	if len(texts) != 2 || texts[0] != want[0] || texts[1] != want[1] {
		t.Fatalf("texts = %q\nwant    %q", texts, want)
	}
}

func TestSubscriber_SubLeakDetected(t *testing.T) {
	settings := setupSettings(t, map[string]string{
		"wechatEnable": "true", "wechatMode": "webhook", "wechatWebhookURL": "https://receiver.example/notify",
		"wechatEnabledEvents": "sub.leak.detected", "wechatLang": "en-US",
	})
	var texts []string
	svc := NewService(settings)
	svc.httpClient = localReceiver(t, func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var payload Envelope
		if err := json.Unmarshal(body, &payload); err != nil || payload.Event != "sub.leak.detected" {
			t.Errorf("invalid event request: %s (%v)", body, err)
		}
		texts = append(texts, payload.Text)
	})

	NewSubscriber(settings, svc).HandleEvent(eventbus.Event{
		Type:   eventbus.EventSubLeakDetected,
		Source: "sub-fp",
		Data: &eventbus.SubLeakData{
			LimitIPs:    3,
			WindowHours: 12,
			Subscriptions: []eventbus.SubLeak{
				{
					Label:                 "sub-fp",
					Emails:                []string{"alice\nx", "bob", strings.Repeat("z", 300)},
					MoreEmails:            1,
					MoreEmailsApprox:      true,
					DistinctIPs:           4,
					DistinctIPsLowerBound: true,
					SampleIPs:             []string{"198.51.100.1"},
				},
				{Label: "other-fp", Emails: []string{"carol"}, DistinctIPs: 5, SampleIPs: []string{"203.0.113.9"}},
			},
		},
	})
	if len(texts) != 1 {
		t.Fatalf("a check with two subscriptions sent %d messages, want 1: %q", len(texts), texts)
	}
	for _, want := range []string{
		"Suspected subscription sharing: 4+ distinct addresses (limit 3) within 12 hours",
		"Suspected subscription sharing: 5 distinct addresses (limit 3) within 12 hours",
		"🔖 sub-fp 👤 alice x, bob, zzz",
		"(+1 approx)",
		"🔖 other-fp 👤 carol",
		"🌐 198.51.100.1",
	} {
		if !strings.Contains(texts[0], want) {
			t.Errorf("wechat alert lacks %q:\n%s", want, texts[0])
		}
	}
	if strings.Contains(texts[0], strings.Repeat("z", 129)) {
		t.Errorf("wechat alert did not cap a long label:\n%s", texts[0])
	}
}
