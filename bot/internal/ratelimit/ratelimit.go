// Package ratelimit implements a small per-user token bucket with a bounded
// number of tracked users.
//
// It is deliberately allocation-light and has no background goroutines: state
// is refilled lazily on each Allow call. This keeps the bot's idle footprint
// flat and makes behavior deterministic in tests with an injected clock.
package ratelimit

import (
	"sync"
	"time"
)

type bucket struct {
	tokens   float64
	last     time.Time
	lastSeen time.Time
}

// Limiter allows bursty traffic up to Burst messages and then refills at RPS
// tokens per second. A nil Limiter allows everything.
type Limiter struct {
	mu       sync.Mutex
	users    map[string]*bucket
	rps      float64
	burst    float64
	maxUsers int
	enabled  bool
	now      func() time.Time
}

// New builds a limiter. When enabled is false, Allow always returns true and no
// state is kept.
func New(enabled bool, rps float64, burst, maxUsers int, now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	if rps <= 0 {
		rps = 1
	}
	if burst <= 0 {
		burst = 1
	}
	if maxUsers <= 0 {
		maxUsers = 10000
	}
	return &Limiter{
		users:    make(map[string]*bucket, 64),
		rps:      rps,
		burst:    float64(burst),
		maxUsers: maxUsers,
		enabled:  enabled,
		now:      now,
	}
}

// Enabled reports whether the limiter rejects traffic.
func (l *Limiter) Enabled() bool { return l != nil && l.enabled }

// Allow consumes one token for user and reports whether the message may be
// processed.
func (l *Limiter) Allow(user string) bool {
	if l == nil || !l.enabled {
		return true
	}
	if user == "" {
		user = "anonymous"
	}
	now := l.now()

	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.users[user]
	if !ok {
		if len(l.users) >= l.maxUsers {
			l.evictOldestLocked()
		}
		l.users[user] = &bucket{tokens: l.burst - 1, last: now, lastSeen: now}
		return true
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * l.rps
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
	b.lastSeen = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// evictOldestLocked drops the least recently used user. Called only when the
// map is full; O(n) is acceptable because the map is bounded and this happens
// at most once per new user.
func (l *Limiter) evictOldestLocked() {
	var oldestKey string
	var oldest time.Time
	for key, b := range l.users {
		if oldestKey == "" || b.lastSeen.Before(oldest) {
			oldestKey = key
			oldest = b.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.users, oldestKey)
	}
}

// Users reports the number of tracked users (tests and diagnostics).
func (l *Limiter) Users() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.users)
}
