package main

import (
	"sync"
	"time"
)

// deduper remembers recently processed event keys. Event delivery is not
// exactly-once: a broken connection can replay events that were already
// acknowledged, so a duplicate must not reach the chatbot twice.
//
// The store is bounded: expired entries are pruned, and when the map is still
// full it is dropped wholesale (a lost entry may cause one repeated reply,
// which is cheaper than unbounded memory).
type deduper struct {
	mu   sync.Mutex
	ttl  time.Duration
	max  int
	now  func() time.Time
	seen map[string]time.Time
}

func newDeduper(ttl time.Duration, max int) *deduper {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if max <= 0 {
		max = 10000
	}
	return &deduper{
		ttl:  ttl,
		max:  max,
		now:  time.Now,
		seen: make(map[string]time.Time),
	}
}

// markSeen records key and reports whether it is new. It returns false for a
// key seen within the TTL, meaning the caller must skip the event.
func (d *deduper) markSeen(key string) bool {
	if key == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	if at, ok := d.seen[key]; ok && now.Sub(at) < d.ttl {
		return false
	}
	if len(d.seen) >= d.max {
		d.pruneLocked(now)
		if len(d.seen) >= d.max {
			d.seen = make(map[string]time.Time)
		}
	}
	d.seen[key] = now
	return true
}

func (d *deduper) pruneLocked(now time.Time) {
	for k, at := range d.seen {
		if now.Sub(at) >= d.ttl {
			delete(d.seen, k)
		}
	}
}
