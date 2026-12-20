// Package trafficalert finds clients that used more than a limit within a
// sliding window, from periodic snapshots of their lifetime traffic counters.
package trafficalert

import (
	"cmp"
	"slices"
	"time"
)

// maxSlots bounds one client's window: longer windows count in coarser steps
// instead of more of them, so a day costs the same memory as an hour.
const maxSlots = 60

// minRepeat is the shortest time between two reports of the same client.
const minRepeat = time.Hour

// Counter is one client's lifetime usage as committed at a check.
type Counter struct {
	ID   int
	Used int64
}

// Offender is a client over the limit, with the bytes counted in its window.
type Offender struct {
	ID    int
	Bytes int64
}

type usage struct {
	last       int64
	ring       []int64
	sum        int64
	reportedAt time.Time
	recovered  bool
	check      uint64
}

// Detector holds the window of every client in memory; a restart empties it.
type Detector struct {
	period  time.Duration
	repeat  time.Duration
	slots   int
	perSlot int
	head    int
	filled  int
	lastAt  time.Time
	check   uint64
	clients map[int]*usage
}

// New returns a detector for a window observed once per period.
func New(window, period time.Duration) *Detector {
	checks := max(1, int(window/period))
	perSlot := (checks + maxSlots - 1) / maxSlots
	return &Detector{
		period:  period,
		repeat:  max(window, minRepeat),
		slots:   checks / perSlot,
		perSlot: perSlot,
		clients: make(map[int]*usage),
	}
}

// Observe takes the counters of every client and returns those newly over
// limit, heaviest first. A missed check drops all history: its bytes have no date.
func (d *Detector) Observe(at time.Time, limit int64, counters []Counter) []Offender {
	missed := d.lastAt.IsZero() || at.Before(d.lastAt) || at.Sub(d.lastAt) > d.period+d.period/2
	d.lastAt = at
	d.check++
	switch {
	case missed:
		d.forgetHistory()
	case d.filled == d.perSlot:
		d.openNextSlot()
	}
	if !missed {
		d.filled++
	}

	for _, c := range counters {
		u, known := d.clients[c.ID]
		if !known {
			u = &usage{last: c.Used}
			d.clients[c.ID] = u
		}
		u.check = d.check
		delta := c.Used - u.last
		u.last = c.Used
		if missed || delta <= 0 {
			continue
		}
		if u.ring == nil {
			u.ring = make([]int64, d.slots)
		}
		u.ring[d.head] += delta
		u.sum += delta
	}

	var over []Offender
	for id, u := range d.clients {
		if u.check != d.check {
			delete(d.clients, id)
			continue
		}
		if u.sum <= limit {
			u.recovered = true
			continue
		}
		if !u.reportedAt.IsZero() && (!u.recovered || at.Sub(u.reportedAt) < d.repeat) {
			continue
		}
		u.reportedAt, u.recovered = at, false
		over = append(over, Offender{ID: id, Bytes: u.sum})
	}
	slices.SortFunc(over, func(a, b Offender) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), cmp.Compare(a.ID, b.ID))
	})
	return over
}

func (d *Detector) forgetHistory() {
	d.head, d.filled = 0, 0
	for _, u := range d.clients {
		u.ring, u.sum = nil, 0
	}
}

func (d *Detector) openNextSlot() {
	d.head = (d.head + 1) % d.slots
	d.filled = 0
	for _, u := range d.clients {
		if u.ring == nil {
			continue
		}
		u.sum -= u.ring[d.head]
		u.ring[d.head] = 0
		if u.sum == 0 {
			u.ring = nil
		}
	}
}
