// Package session stores per-user conversation state. The memory store is the
// default; Redis is optional for multi-instance deployments. Both apply TTL
// and a maximum entry count.
package session

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Turn is one stored conversation turn.
type Turn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// State is the per-user conversation state. FlowID and NodeID are empty when no
// guided flow is active.
type State struct {
	UserID    string    `json:"user_id"`
	FlowID    string    `json:"flow_id,omitempty"`
	NodeID    string    `json:"node_id,omitempty"`
	Stack     []string  `json:"stack,omitempty"`
	History   []Turn    `json:"history,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ActiveFlow reports whether a flow is waiting for input.
func (s State) ActiveFlow() bool { return s.FlowID != "" && s.NodeID != "" }

// Clone returns a deep copy safe to mutate outside the store.
func (s State) Clone() State {
	out := s
	out.Stack = append([]string(nil), s.Stack...)
	out.History = append([]Turn(nil), s.History...)
	return out
}

// Store is the session backend contract.
type Store interface {
	Get(ctx context.Context, userID string) (State, bool, error)
	Put(ctx context.Context, state State) error
	Delete(ctx context.Context, userID string) error
}

// Memory is a bounded, TTL-driven in-process store.
type Memory struct {
	mu      sync.Mutex
	entries map[string]memoryEntry
	ttl     time.Duration
	max     int
	now     func() time.Time
}

type memoryEntry struct {
	state     State
	expiresAt time.Time
}

// NewMemory builds a memory store. ttl <= 0 falls back to one hour, max <= 0
// falls back to 50k entries.
func NewMemory(ttl time.Duration, max int) *Memory {
	if ttl <= 0 {
		ttl = time.Hour
	}
	if max <= 0 {
		max = 50000
	}
	return &Memory{
		entries: make(map[string]memoryEntry, minInt(max, 1024)),
		ttl:     ttl,
		max:     max,
		now:     time.Now,
	}
}

// SetClock replaces the clock (tests only).
func (m *Memory) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

func (m *Memory) Get(_ context.Context, userID string) (State, bool, error) {
	if userID == "" {
		return State{}, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	entry, ok := m.entries[userID]
	if !ok {
		return State{}, false, nil
	}
	if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
		delete(m.entries, userID)
		return State{}, false, nil
	}
	return entry.state.Clone(), true, nil
}

func (m *Memory) Put(_ context.Context, state State) error {
	if state.UserID == "" {
		return fmt.Errorf("session: empty user id")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = now
	}
	m.purge(now)
	if _, exists := m.entries[state.UserID]; !exists && len(m.entries) >= m.max {
		m.evictOldest()
	}
	m.entries[state.UserID] = memoryEntry{
		state:     state.Clone(),
		expiresAt: now.Add(m.ttl),
	}
	return nil
}

func (m *Memory) Delete(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, userID)
	return nil
}

func (m *Memory) purge(now time.Time) {
	for id, entry := range m.entries {
		if !entry.expiresAt.IsZero() && !now.Before(entry.expiresAt) {
			delete(m.entries, id)
		}
	}
}

func (m *Memory) evictOldest() {
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		return m.entries[ids[i]].state.UpdatedAt.Before(m.entries[ids[j]].state.UpdatedAt)
	})
	if len(ids) > 0 {
		delete(m.entries, ids[0])
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
