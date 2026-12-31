package eventbus

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// healthRepeatAfter is how soon a subscriber may hear the same news about a node or outbound again.
const healthRepeatAfter = time.Minute

// IsHealth reports an event that says a node or outbound is down or up. SubscribeAlerts paces these, so
// a subscriber must not drop them by a cooldown of its own.
func IsHealth(kind EventType) bool {
	switch kind {
	case EventNodeDown, EventNodeUp, EventOutboundDown, EventOutboundUp:
		return true
	}
	return false
}

// HealthOpposite is the news that takes back kind, or "" when kind is not about health.
func HealthOpposite(kind EventType) EventType {
	switch kind {
	case EventNodeDown:
		return EventNodeUp
	case EventNodeUp:
		return EventNodeDown
	case EventOutboundDown:
		return EventOutboundUp
	case EventOutboundUp:
		return EventOutboundDown
	}
	return ""
}

// More than healthBurst nodes changing together are one message, which names the first healthBurstNames:
// one each would overflow the notifier queues and every chat's rate limit.
const (
	healthBurst      = 5
	healthBurstNames = 10
)

// PublishHealth publishes what one check found out, a burst of the same news as one event.
func (b *Bus) PublishHealth(events []Event) {
	for _, e := range joinHealth(events) {
		b.Publish(e)
	}
}

// joinHealth folds the events of a kind into one when there are too many to tell of each.
func joinHealth(events []Event) []Event {
	byKind := make(map[EventType][]string)
	for _, e := range events {
		byKind[e.Type] = append(byKind[e.Type], e.Source)
	}
	out := make([]Event, 0, len(events))
	for _, e := range events {
		sources := byKind[e.Type]
		if len(sources) <= healthBurst {
			out = append(out, e)
		} else if sources[0] == e.Source {
			out = append(out, jointEvent(e, sources))
		}
	}
	return out
}

func jointEvent(e Event, sources []string) Event {
	sources = slices.Sorted(slices.Values(sources))
	text := strings.Join(sources[:min(len(sources), healthBurstNames)], ", ")
	if extra := len(sources) - healthBurstNames; extra > 0 {
		text += fmt.Sprintf(" (+%d)", extra)
	}
	return Event{Type: e.Type, Source: text, Sources: sources, Timestamp: e.Timestamp}
}

// Subjects lists what the event is about, one by one.
func (e Event) Subjects() []string {
	if len(e.Sources) > 0 {
		return e.Sources
	}
	return []string{e.Source}
}

// healthPace limits what a flapping node or outbound sends without leaving the wrong state as the last
// word: news held back is told when its minute is over, unless the state told before is back by then.
type healthPace struct {
	subjects map[string]*healthSubject
}

type healthSubject struct {
	told   EventType
	toldAt map[EventType]time.Time
	held   *Event
}

func newHealthPace() *healthPace {
	return &healthPace{subjects: make(map[string]*healthSubject)}
}

// admit returns e as it goes out now, if it does: a joint event without the subjects it is held back for.
func (p *healthPace) admit(e Event, now time.Time) (Event, bool) {
	if !IsHealth(e.Type) {
		return e, true
	}
	if len(e.Sources) == 0 {
		return e, p.admitOne(e, now)
	}
	var told []string
	for _, source := range e.Sources {
		if p.admitOne(Event{Type: e.Type, Source: source, Timestamp: e.Timestamp}, now) {
			told = append(told, source)
		}
	}
	if len(told) == 0 {
		return Event{}, false
	}
	return jointEvent(e, told), true
}

func (p *healthPace) admitOne(e Event, now time.Time) bool {
	kind, _, _ := strings.Cut(string(e.Type), ".")
	key := kind + ":" + e.Source
	subject := p.subjects[key]
	if subject == nil {
		p.prune(now)
		subject = &healthSubject{toldAt: make(map[EventType]time.Time, 2)}
		p.subjects[key] = subject
	}
	subject.held = nil
	if now.Before(subject.freeAt(e.Type)) {
		if subject.told != e.Type {
			subject.held = &e
		}
		return false
	}
	subject.tell(e.Type, now)
	return true
}

func (s *healthSubject) freeAt(kind EventType) time.Time {
	at, told := s.toldAt[kind]
	if !told {
		return time.Time{}
	}
	return at.Add(healthRepeatAfter)
}

func (s *healthSubject) tell(kind EventType, now time.Time) {
	s.told, s.toldAt[kind], s.held = kind, now, nil
}

// due hands out the held news whose minute is over.
func (p *healthPace) due(now time.Time) []Event {
	var out []Event
	for _, subject := range p.subjects {
		if held := subject.held; held != nil && !now.Before(subject.freeAt(held.Type)) {
			subject.tell(held.Type, now)
			out = append(out, *held)
		}
	}
	slices.SortFunc(out, func(a, b Event) int { return strings.Compare(a.Source, b.Source) })
	return joinHealth(out)
}

// next returns when the first held news is due.
func (p *healthPace) next() (at time.Time, held bool) {
	for _, subject := range p.subjects {
		if subject.held == nil {
			continue
		}
		if free := subject.freeAt(subject.held.Type); !held || free.Before(at) {
			at, held = free, true
		}
	}
	return at, held
}

// prune forgets the subjects nothing is held back for, so one that was removed does not stay.
func (p *healthPace) prune(now time.Time) {
	for key, subject := range p.subjects {
		if subject.held == nil && !now.Before(subject.freeAt(subject.told)) && !now.Before(subject.freeAt(HealthOpposite(subject.told))) {
			delete(p.subjects, key)
		}
	}
}
