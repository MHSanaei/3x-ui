package eventbus

import (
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
