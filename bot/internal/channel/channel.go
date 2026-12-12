// Package channel contains one-file-per-channel adapters. A channel translates
// a provider payload into an engine.Request, calls the engine, and renders the
// reply using the provider API. The engine never imports this package.
//
// Adding a channel means adding one file that implements Channel; the HTTP
// server only needs its webhook handler mounted by name.
package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"chatbot.local/bot/internal/engine"
)

// Chatter is the engine surface used by adapters (and by tests).
type Chatter interface {
	Chat(ctx context.Context, req engine.Request) (engine.Response, error)
}

// Channel is one messaging integration. Webhook returns nil for long-poll-only
// channels; Run returns immediately for webhook-only channels and blocks until
// ctx is cancelled for pollers.
type Channel interface {
	Name() string
	Webhook() http.Handler
	Run(ctx context.Context) error
}

// RenderText appends numbered options to a node question. The numbers match
// engine.MatchOption's numeric input handling.
func RenderText(text string, options []engine.Option) string {
	text = strings.TrimSpace(text)
	if len(options) == 0 {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	b.WriteString("\n\n")
	for i, opt := range options {
		fmt.Fprintf(&b, "%d. %s\n", i+1, opt.Label)
	}
	return strings.TrimRight(b.String(), "\n")
}

func lookup(env map[string]string, key string) string {
	if env != nil {
		return strings.TrimSpace(env[key])
	}
	return strings.TrimSpace(os.Getenv(key))
}

func defaultClient(c *http.Client) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// postJSON sends payload as JSON and returns the response body. Non-2xx status
// codes are reported as errors with the (bounded) response body for logs.
func postJSON(ctx context.Context, c *http.Client, url string, payload any, headers map[string]string) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return data, fmt.Errorf("status %d: %s", resp.StatusCode, truncate(string(data), 200))
	}
	return data, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// redactSecret removes tokens from transport errors. Telegram and Max carry
// credentials in the URL, and net/http embeds that URL in *url.Error values, so
// errors must be sanitized before they reach logs.
func redactSecret(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range secrets {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "[redacted]")
		}
	}
	return errors.New(msg)
}
