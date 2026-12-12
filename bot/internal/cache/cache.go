// Package cache implements the bundle's exact-match and semantic answer
// caches. Entries are scoped by language; the semantic cache compares a
// normalized query vector against stored vectors and requires the configured
// cosine threshold.
package cache

import (
	"sync"
	"time"

	"chatbot.local/bot/internal/answer"
)

// Entry is a cached final answer.
type Entry struct {
	Text      string          `json:"text"`
	Sources   []answer.Source `json:"sources,omitempty"`
	Citations []int           `json:"citations,omitempty"`
	Lang      string          `json:"lang"`
	Handoff   bool            `json:"handoff,omitempty"`
}

// Cache holds both cache layers under one lock.
type Cache struct {
	enabled bool

	exactOn     bool
	exactTTL    time.Duration
	exactMax    int
	exact       map[string]exactEntry
	semanticOn  bool
	semanticTTL time.Duration
	semanticMax int
	threshold   float64
	semantic    []semanticEntry

	mu  sync.Mutex
	now func() time.Time
}

type exactEntry struct {
	entry    Entry
	expires  time.Time
	storedAt time.Time
}

type semanticEntry struct {
	entry    Entry
	vec      []float32
	expires  time.Time
	storedAt time.Time
}

// New builds a cache. enabled is the deployment master switch; per-layer
// switches and TTLs come from the bundle.
func New(enabled bool, exactOn bool, exactTTL time.Duration, exactMax int,
	semanticOn bool, threshold float64, semanticTTL time.Duration, semanticMax int) *Cache {
	if exactTTL <= 0 {
		exactTTL = time.Hour
	}
	if semanticTTL <= 0 {
		semanticTTL = time.Hour
	}
	if exactMax <= 0 {
		exactMax = 1000
	}
	if semanticMax <= 0 {
		semanticMax = 2000
	}
	return &Cache{
		enabled:     enabled && (exactOn || semanticOn),
		exactOn:     exactOn,
		exactTTL:    exactTTL,
		exactMax:    exactMax,
		exact:       make(map[string]exactEntry, minInt(exactMax, 128)),
		semanticOn:  semanticOn,
		semanticTTL: semanticTTL,
		semanticMax: semanticMax,
		threshold:   threshold,
		now:         time.Now,
	}
}

// SetClock replaces the cache clock (tests only).
func (c *Cache) SetClock(now func() time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = now
}

// Enabled reports whether any layer is active.
func (c *Cache) Enabled() bool { return c != nil && c.enabled }

func (c *Cache) GetExact(key, lang string) (Entry, bool) {
	if c == nil || !c.enabled || !c.exactOn || key == "" {
		return Entry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.exact[key]
	if !ok {
		return Entry{}, false
	}
	now := c.now()
	if !now.Before(item.expires) || item.entry.Lang != lang {
		delete(c.exact, key)
		return Entry{}, false
	}
	return cloneEntry(item.entry), true
}

func (c *Cache) PutExact(key string, entry Entry) {
	if c == nil || !c.enabled || !c.exactOn || key == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.purgeExact(now)
	if _, exists := c.exact[key]; !exists && len(c.exact) >= c.exactMax {
		c.evictExact()
	}
	c.exact[key] = exactEntry{
		entry:    cloneEntry(entry),
		expires:  now.Add(c.exactTTL),
		storedAt: now,
	}
}

func (c *Cache) GetSemantic(vec []float32, lang string) (Entry, bool) {
	if c == nil || !c.enabled || !c.semanticOn || len(vec) == 0 {
		return Entry{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	best := -1
	bestScore := c.threshold
	for i := 0; i < len(c.semantic); i++ {
		item := &c.semantic[i]
		if !now.Before(item.expires) {
			continue
		}
		if item.entry.Lang != lang || len(item.vec) != len(vec) {
			continue
		}
		score := dot(vec, item.vec)
		if score >= bestScore {
			bestScore = score
			best = i
		}
	}
	if best < 0 {
		return Entry{}, false
	}
	return cloneEntry(c.semantic[best].entry), true
}

func (c *Cache) PutSemantic(vec []float32, entry Entry) {
	if c == nil || !c.enabled || !c.semanticOn || len(vec) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.purgeSemantic(now)
	if len(c.semantic) >= c.semanticMax {
		c.evictSemantic()
	}
	c.semantic = append(c.semantic, semanticEntry{
		entry:    cloneEntry(entry),
		vec:      append([]float32(nil), vec...),
		expires:  now.Add(c.semanticTTL),
		storedAt: now,
	})
}

// Stats returns live entry counts (expired entries are not purged).
func (c *Cache) Stats() (exact, semantic int) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.exact), len(c.semantic)
}

func (c *Cache) purgeExact(now time.Time) {
	for k, v := range c.exact {
		if !now.Before(v.expires) {
			delete(c.exact, k)
		}
	}
}

func (c *Cache) evictExact() {
	oldest := ""
	var oldestAt time.Time
	for k, v := range c.exact {
		if oldest == "" || v.storedAt.Before(oldestAt) {
			oldest = k
			oldestAt = v.storedAt
		}
	}
	if oldest != "" {
		delete(c.exact, oldest)
	}
}

func (c *Cache) purgeSemantic(now time.Time) {
	out := c.semantic[:0]
	for _, item := range c.semantic {
		if now.Before(item.expires) {
			out = append(out, item)
		}
	}
	c.semantic = out
}

func (c *Cache) evictSemantic() {
	if len(c.semantic) == 0 {
		return
	}
	oldest := 0
	for i := 1; i < len(c.semantic); i++ {
		if c.semantic[i].storedAt.Before(c.semantic[oldest].storedAt) {
			oldest = i
		}
	}
	c.semantic = append(c.semantic[:oldest], c.semantic[oldest+1:]...)
}

func cloneEntry(e Entry) Entry {
	out := e
	out.Sources = append([]answer.Source(nil), e.Sources...)
	out.Citations = append([]int(nil), e.Citations...)
	return out
}

func dot(a, b []float32) float64 {
	var sum float64
	for i := 0; i < len(a); i++ {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
