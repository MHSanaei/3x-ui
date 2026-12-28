package eventbus

import (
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

// admit reports whether e goes out now.
func (p *healthPace) admit(e Event, now time.Time) bool {
	if !IsHealth(e.Type) {
		return true
	}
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
	return out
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
