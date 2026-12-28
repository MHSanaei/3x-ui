package eventbus

import (
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// A node that went down for good within a minute of coming back was last reported as up.
func TestAlertsEndOnTheStateThatHolds(t *testing.T) {
	const down, up = EventNodeDown, EventNodeUp
	type news struct {
		at     time.Duration
		kind   EventType
		source string
	}
	every10 := func(kinds ...EventType) (out []news) {
		for i, kind := range kinds {
			out = append(out, news{time.Duration(i) * 10 * time.Second, kind, "a"})
		}
		return out
	}
	for _, tc := range []struct {
		name      string
		published []news
		want      []news
	}{
		{
			"down for good after a short return", every10(down, up, down),
			[]news{{0, down, "a"}, {10 * time.Second, up, "a"}, {time.Minute, down, "a"}},
		},
		{
			"back again before the minute is over", every10(down, up, down, up),
			[]news{{0, down, "a"}, {10 * time.Second, up, "a"}},
		},
		{
			"flapping for two minutes", every10(down, up, down, up, down, up, down, up, down, up, down, up, down),
			[]news{{0, down, "a"}, {10 * time.Second, up, "a"}, {60 * time.Second, down, "a"}, {70 * time.Second, up, "a"}, {120 * time.Second, down, "a"}},
		},
		{
			"each source and kind for itself",
			[]news{{0, down, "a"}, {time.Second, down, "b"}, {2 * time.Second, EventOutboundDown, "a"}},
			[]news{{0, down, "a"}, {time.Second, down, "b"}, {2 * time.Second, EventOutboundDown, "a"}},
		},
		{
			"other events are not paced",
			[]news{{0, EventLoginAttempt, "a"}, {0, EventLoginAttempt, "a"}},
			[]news{{0, EventLoginAttempt, "a"}, {0, EventLoginAttempt, "a"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := New(0)
				defer bus.Stop()
				start := time.Now()
				var got []news
				bus.SubscribeAlerts("chat", func(e Event) { got = append(got, news{time.Since(start), e.Type, e.Source}) })
				for _, n := range tc.published {
					time.Sleep(n.at - time.Since(start))
					bus.Publish(Event{Type: n.kind, Source: n.source})
					synctest.Wait()
				}
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if !slices.Equal(got, tc.want) {
					t.Fatalf("told %v, want %v", got, tc.want)
				}
			})
		})
	}
}

// More than five nodes changing in one tick are told of in one message, but each of them recovers on its own.
func TestAlertsOfManyNodesAtOnceEndOnTheStateThatHolds(t *testing.T) {
	const down, up = EventNodeDown, EventNodeUp
	all := []string{"n1", "n2", "n3", "n4", "n5", "n6"}
	type tick struct {
		at    time.Duration
		kind  EventType
		nodes []string
	}
	for _, tc := range []struct {
		name  string
		ticks []tick
		want  []string
	}{
		{
			"back in two ticks, then down for good",
			[]tick{{0, down, all}, {15 * time.Second, up, all[:3]}, {20 * time.Second, up, all[3:]}, {40 * time.Second, down, all}},
			[]string{"0s node.down n1, n2, n3, n4, n5, n6", "15s node.up n1", "15s node.up n2", "15s node.up n3", "20s node.up n4", "20s node.up n5", "20s node.up n6", "1m0s node.down n1, n2, n3, n4, n5, n6"},
		},
		{
			"one of them down again for good",
			[]tick{{0, down, all[:1]}, {5 * time.Second, down, all[1:]}, {20 * time.Second, up, all}, {40 * time.Second, down, all[:1]}},
			[]string{"0s node.down n1", "5s node.down n2", "5s node.down n3", "5s node.down n4", "5s node.down n5", "5s node.down n6", "20s node.up n1, n2, n3, n4, n5, n6", "1m0s node.down n1"},
		},
		{
			"one of them told of shortly before",
			[]tick{{0, down, all[:1]}, {10 * time.Second, up, all[:1]}, {20 * time.Second, down, all}},
			[]string{"0s node.down n1", "10s node.up n1", "20s node.down n2, n3, n4, n5, n6", "1m0s node.down n1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bus := New(0)
				defer bus.Stop()
				start := time.Now()
				var got []string
				bus.SubscribeAlerts("chat", func(e Event) { got = append(got, fmt.Sprint(time.Since(start), " ", e.Type, " ", e.Source)) })
				for _, tick := range tc.ticks {
					time.Sleep(tick.at - time.Since(start))
					var events []Event
					for _, node := range tick.nodes {
						events = append(events, Event{Type: tick.kind, Source: node})
					}
					bus.PublishHealth(events)
					synctest.Wait()
				}
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if !slices.Equal(got, tc.want) {
					t.Fatalf("told %q\nwant %q", got, tc.want)
				}
			})
		})
	}
}
