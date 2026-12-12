package ratelimit

import (
	"sync"
	"testing"
	"time"
)

func TestBurstThenRefill(t *testing.T) {
	now := time.Unix(0, 0)
	l := New(true, 2, 2, 100, func() time.Time { return now })
	if !l.Allow("u") || !l.Allow("u") {
		t.Fatal("burst not allowed")
	}
	if l.Allow("u") {
		t.Fatal("third message allowed")
	}
	now = now.Add(500 * time.Millisecond)
	if !l.Allow("u") {
		t.Fatal("refill after 0.5s at 2 rps not applied")
	}
	if l.Allow("u") {
		t.Fatal("refill produced more than one token")
	}
	now = now.Add(10 * time.Second)
	if !l.Allow("u") {
		t.Fatal("bucket did not refill")
	}
}

func TestUsersAreIsolated(t *testing.T) {
	l := New(true, 1, 1, 100, nil)
	if !l.Allow("a") {
		t.Fatal("a burst")
	}
	if l.Allow("a") {
		t.Fatal("a exceeded")
	}
	if !l.Allow("b") {
		t.Fatal("b inherited a's bucket")
	}
}

func TestDisabledAndNil(t *testing.T) {
	l := New(false, 1, 1, 1, nil)
	for i := 0; i < 10; i++ {
		if !l.Allow("u") {
			t.Fatal("disabled limiter rejected")
		}
	}
	if l.Enabled() {
		t.Fatal("disabled limiter reports enabled")
	}
	var nilLimiter *Limiter
	if !nilLimiter.Allow("u") || nilLimiter.Enabled() || nilLimiter.Users() != 0 {
		t.Fatal("nil limiter")
	}
}

func TestEvictionBoundsMemory(t *testing.T) {
	now := time.Unix(0, 0)
	l := New(true, 1, 1, 2, func() time.Time { return now })
	l.Allow("a")
	now = now.Add(time.Second)
	l.Allow("b")
	now = now.Add(time.Second)
	l.Allow("c") // evicts a
	if l.Users() != 2 {
		t.Fatalf("users = %d", l.Users())
	}
	if !l.Allow("a") {
		t.Fatal("evicted user should get a fresh bucket")
	}
}

func TestConcurrentAllow(t *testing.T) {
	fixed := time.Unix(0, 0)
	l := New(true, 1, 100, 1000, func() time.Time { return fixed })
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Allow("same") {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if allowed != 100 {
		t.Fatalf("allowed = %d, want burst 100", allowed)
	}
}
