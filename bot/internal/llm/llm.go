// Package llm provides the chat-model contract, an OpenAI-compatible HTTP
// client (streaming included), a deterministic mock for offline tests, and a
// primary/fallback chain.
package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Message is one chat turn.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Usage is token accounting as reported by the provider.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

func (u Usage) Total() int { return u.PromptTokens + u.CompletionTokens }

// Request is one chat completion request.
type Request struct {
	Messages    []Message
	Temperature float64
	MaxTokens   int
	Stream      bool
	// OnDelta receives each streamed fragment and the accumulated text. A
	// non-nil error aborts the call.
	OnDelta func(delta, full string) error
}

// Response is a completed chat answer.
type Response struct {
	Text         string
	Model        string
	Usage        Usage
	LatencyMS    float64
	TTFTMS       float64
	FinishReason string
}

// Client is the chat-model contract. Implementations must be safe for
// concurrent use.
type Client interface {
	Chat(ctx context.Context, req Request) (Response, error)
}

// Error is a provider failure. It never contains credentials.
type Error struct {
	Status    int
	Retriable bool
	Err       error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("llm: HTTP %d: %v", e.Status, e.Err)
	}
	return "llm: " + e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// IsRetriable reports whether err is a provider error marked retriable.
func IsRetriable(err error) bool {
	var pe *Error
	return errors.As(err, &pe) && pe.Retriable
}

// Chain tries the primary client and falls back only on failure. A fallback is
// optional; without one the primary error is returned unchanged.
type Chain struct {
	Primary  Client
	Fallback Client
	// OnFallback is called with the primary error before the fallback runs.
	OnFallback func(error)
}

func (c *Chain) Chat(ctx context.Context, req Request) (Response, error) {
	if c.Primary == nil {
		return Response{}, &Error{Err: errors.New("no primary model configured")}
	}
	started := false
	inner := req.OnDelta
	if inner != nil {
		req.OnDelta = func(delta, full string) error {
			started = true
			return inner(delta, full)
		}
	}
	resp, err := c.Primary.Chat(ctx, req)
	if err == nil {
		return resp, nil
	}
	// Once a streamed fragment reached the caller, replaying the answer from
	// the fallback would duplicate text. Fail instead; the caller degrades.
	if c.Fallback == nil || ctx.Err() != nil || started {
		return Response{}, err
	}
	if c.OnFallback != nil {
		c.OnFallback(err)
	}
	if inner != nil {
		req.OnDelta = inner
	}
	return c.Fallback.Chat(ctx, req)
}

// EstimateTokens is a cheap deterministic count used by the mock provider.
func EstimateTokens(s string) int {
	return len(strings.Fields(s))
}

// backoff sleeps between retries, honouring context cancellation.
func backoff(ctx context.Context, base time.Duration, attempt int) error {
	if base <= 0 {
		base = 100 * time.Millisecond
	}
	d := base << attempt
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
