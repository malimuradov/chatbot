package cache_test

import (
	"context"
	"testing"
	"time"

	"chatbot.local/bot/internal/answer"
	"chatbot.local/bot/internal/cache"
)

type clock struct {
	now time.Time
}

func (c *clock) Now() time.Time          { return c.now }
func (c *clock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func TestExactCacheLangAndTTL(t *testing.T) {
	c := cache.New(true, true, time.Minute, 4, false, 0, time.Minute, 4)
	clk := &clock{now: time.Unix(1000, 0)}
	c.SetClock(clk.Now)
	entry := cache.Entry{Text: "answer", Lang: "en", Citations: []int{1}}
	c.PutExact("k", entry)

	got, ok := c.GetExact("k", "en")
	if !ok || got.Text != "answer" {
		t.Fatalf("get = %+v %v", got, ok)
	}
	if _, ok := c.GetExact("k", "ru"); ok {
		t.Fatal("language mismatch should miss")
	}
	clk.Advance(61 * time.Second)
	if _, ok := c.GetExact("k", "en"); ok {
		t.Fatal("entry survived TTL")
	}
}

func TestExactCacheEvictsOldest(t *testing.T) {
	c := cache.New(true, true, time.Hour, 2, false, 0, time.Hour, 2)
	clk := &clock{now: time.Unix(1000, 0)}
	c.SetClock(clk.Now)
	for _, k := range []string{"a", "b"} {
		c.PutExact(k, cache.Entry{Text: k, Lang: "en"})
		clk.Advance(time.Second)
	}
	c.PutExact("c", cache.Entry{Text: "c", Lang: "en"})
	if _, ok := c.GetExact("a", "en"); ok {
		t.Fatal("oldest entry survived")
	}
	if _, ok := c.GetExact("c", "en"); !ok {
		t.Fatal("newest entry missing")
	}
}

func TestSemanticCacheThresholdAndLang(t *testing.T) {
	c := cache.New(true, false, time.Hour, 4, true, 0.95, time.Minute, 4)
	clk := &clock{now: time.Unix(1000, 0)}
	c.SetClock(clk.Now)
	c.PutSemantic([]float32{1, 0}, cache.Entry{Text: "vpn answer", Lang: "en"})

	if got, ok := c.GetSemantic([]float32{0.99, 0.141}, "en"); !ok || got.Text != "vpn answer" {
		t.Fatalf("near query = %+v %v", got, ok)
	}
	if _, ok := c.GetSemantic([]float32{0, 1}, "en"); ok {
		t.Fatal("dissimilar query hit")
	}
	if _, ok := c.GetSemantic([]float32{1, 0}, "ru"); ok {
		t.Fatal("language mismatch hit")
	}
	clk.Advance(61 * time.Second)
	if _, ok := c.GetSemantic([]float32{1, 0}, "en"); ok {
		t.Fatal("semantic entry survived TTL")
	}
}

func TestSemanticCacheExactThresholdBoundary(t *testing.T) {
	c := cache.New(true, false, time.Hour, 4, true, 0.5, time.Hour, 4)
	c.PutSemantic([]float32{1, 0}, cache.Entry{Text: "x", Lang: "en"})
	if _, ok := c.GetSemantic([]float32{0.5, 0}, "en"); !ok {
		t.Fatal("score equal to threshold should hit")
	}
	if _, ok := c.GetSemantic([]float32{0.49, 0}, "en"); ok {
		t.Fatal("score below threshold hit")
	}
}

func TestSemanticCacheEviction(t *testing.T) {
	c := cache.New(true, false, time.Hour, 4, true, 0.1, time.Hour, 2)
	clk := &clock{now: time.Unix(1000, 0)}
	c.SetClock(clk.Now)
	c.PutSemantic([]float32{1, 0}, cache.Entry{Text: "a", Lang: "en"})
	clk.Advance(time.Second)
	c.PutSemantic([]float32{0, 1}, cache.Entry{Text: "b", Lang: "en"})
	clk.Advance(time.Second)
	c.PutSemantic([]float32{-1, 0}, cache.Entry{Text: "c", Lang: "en"})
	exact, semantic := c.Stats()
	if exact != 0 || semantic != 2 {
		t.Fatalf("stats = %d/%d", exact, semantic)
	}
	if _, ok := c.GetSemantic([]float32{1, 0}, "en"); ok {
		t.Fatal("oldest semantic entry survived")
	}
}

func TestCacheMasterSwitchAndNil(t *testing.T) {
	off := cache.New(false, true, time.Hour, 4, true, 0, time.Hour, 4)
	if off.Enabled() {
		t.Fatal("disabled cache reports enabled")
	}
	off.PutExact("k", cache.Entry{Text: "x", Lang: "en"})
	if _, ok := off.GetExact("k", "en"); ok {
		t.Fatal("disabled cache hit")
	}
	var nilCache *cache.Cache
	if nilCache.Enabled() {
		t.Fatal("nil cache reports enabled")
	}
	if _, ok := nilCache.GetExact("k", "en"); ok {
		t.Fatal("nil cache hit")
	}
	nilCache.PutExact("k", cache.Entry{})
	if _, ok := nilCache.GetSemantic([]float32{1}, "en"); ok {
		t.Fatal("nil semantic hit")
	}
}

func TestCacheReturnsCopies(t *testing.T) {
	c := cache.New(true, true, time.Hour, 4, false, 0, time.Hour, 4)
	c.PutExact("k", cache.Entry{
		Text:      "x",
		Lang:      "en",
		Citations: []int{1},
		Sources:   []answer.Source{{Index: 1, DocTitle: "t"}},
	})
	got, _ := c.GetExact("k", "en")
	got.Citations[0] = 9
	got.Sources[0].DocTitle = "changed"
	again, _ := c.GetExact("k", "en")
	if again.Citations[0] != 1 || again.Sources[0].DocTitle != "t" {
		t.Fatal("cache returned aliased slices")
	}
}

var _ = context.Background
