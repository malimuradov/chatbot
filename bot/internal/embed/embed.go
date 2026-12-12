package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Embedder turns a query into a unit-length vector that matches the bundle's
// embedding space.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	Name() string
}

// Mock is the deterministic hash embedder shared with Studio.
type Mock struct {
	Model string
	Dim   int
}

func (m *Mock) Name() string {
	if m.Model == "" {
		return "mock-hash-v1"
	}
	return m.Model
}

func (m *Mock) Embed(_ context.Context, text string) ([]float32, error) {
	if m.Dim <= 0 {
		return nil, fmt.Errorf("mock embedder: dim must be positive")
	}
	return MockEmbed(text, m.Dim), nil
}

var retriableStatus = map[int]bool{
	408: true, 409: true, 429: true,
	500: true, 502: true, 503: true, 504: true,
}

// HTTP is an OpenAI-compatible embeddings client.
type HTTP struct {
	BaseURL     string
	APIKey      string
	Model       string
	Dim         int
	Prefix      string
	Timeout     time.Duration
	MaxRetries  int
	BackoffBase time.Duration
	Client      *http.Client
}

func (h *HTTP) Name() string { return h.Model }

// Embed implements Embedder.
func (h *HTTP) Embed(ctx context.Context, text string) ([]float32, error) {
	if strings.TrimSpace(h.BaseURL) == "" {
		return nil, fmt.Errorf("embeddings: base URL is empty; set the configured env var")
	}
	if h.Model == "" {
		return nil, fmt.Errorf("embeddings: model name is empty")
	}
	if h.Timeout <= 0 {
		h.Timeout = 20 * time.Second
	}
	var last error
	for attempt := 0; attempt <= h.MaxRetries; attempt++ {
		vec, err := h.once(ctx, text)
		if err == nil {
			return vec, nil
		}
		last = err
		if ctx.Err() != nil || !retriable(err) || attempt == h.MaxRetries {
			return nil, err
		}
		if err := sleep(ctx, h.backoffBase(), attempt); err != nil {
			return nil, err
		}
	}
	return nil, last
}

func (h *HTTP) once(ctx context.Context, text string) ([]float32, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, h.Timeout)
	defer cancel()

	payload := map[string]any{
		"model": h.Model,
		"input": []string{h.Prefix + text},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("embeddings: encode request: %w", err)
	}
	url := strings.TrimRight(h.BaseURL, "/") + "/embeddings"
	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("embeddings: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if h.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.APIKey)
	}
	client := h.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &providerError{err: err, retriable: ctx.Err() == nil}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, &providerError{err: fmt.Errorf("read response: %w", err), retriable: true}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &providerError{
			status:    resp.StatusCode,
			err:       fmt.Errorf("embeddings request failed"),
			retriable: retriableStatus[resp.StatusCode],
		}
	}
	var decoded struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, fmt.Errorf("embeddings: decode response: %w", err)
	}
	if len(decoded.Data) == 0 {
		return nil, fmt.Errorf("embeddings: response has no data")
	}
	vec := decoded.Data[0].Embedding
	if h.Dim > 0 && len(vec) != h.Dim {
		return nil, fmt.Errorf("embeddings: dim %d does not match bundle dim %d", len(vec), h.Dim)
	}
	return Normalize(vec), nil
}

func (h *HTTP) backoffBase() time.Duration {
	if h.BackoffBase > 0 {
		return h.BackoffBase
	}
	return 150 * time.Millisecond
}

type providerError struct {
	status    int
	retriable bool
	err       error
}

func (e *providerError) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("embeddings: HTTP %d: %v", e.status, e.err)
	}
	return "embeddings: " + e.err.Error()
}

func (e *providerError) Unwrap() error { return e.err }

func retriable(err error) bool {
	var pe *providerError
	return errors.As(err, &pe) && pe.retriable
}

func sleep(ctx context.Context, base time.Duration, attempt int) error {
	d := base << attempt
	if d > 2*time.Second {
		d = 2 * time.Second
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Normalize returns a unit-length copy. A zero vector stays zero.
func Normalize(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		sum += float64(v) * float64(v)
	}
	if sum == 0 || math.IsNaN(sum) || math.IsInf(sum, 0) {
		return append([]float32(nil), vec...)
	}
	inv := 1 / math.Sqrt(sum)
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = float32(float64(v) * inv)
	}
	return out
}

// Exec runs a local embedding plugin. The protocol is one JSON request on
// stdin and one JSON response on stdout:
//
//	{"text": "...", "prefix": "...", "dim": 384}
//	{"embedding": [0.1, ...]}
//
// The process is killed when the timeout expires. Plugins keep all model
// files local; nothing is sent over the network.
type Exec struct {
	Command []string
	Env     []string
	Timeout time.Duration
	Dim     int
	Prefix  string
	Model   string
}

func (e *Exec) Name() string {
	if e.Model == "" {
		return "exec"
	}
	return e.Model
}

func (e *Exec) Embed(ctx context.Context, text string) ([]float32, error) {
	if len(e.Command) == 0 {
		return nil, fmt.Errorf("exec embedder: command is empty")
	}
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reqBody, err := json.Marshal(map[string]any{
		"text":   e.Prefix + text,
		"prefix": e.Prefix,
		"dim":    e.Dim,
	})
	if err != nil {
		return nil, fmt.Errorf("exec embedder: encode request: %w", err)
	}
	cmd := exec.CommandContext(runCtx, e.Command[0], e.Command[1:]...)
	if len(e.Env) > 0 {
		cmd.Env = append(os.Environ(), e.Env...)
	}
	cmd.Stdin = bytes.NewReader(append(reqBody, '\n'))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("exec embedder: timed out after %s", timeout)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("exec embedder: %v: %s", err, truncate(msg, 300))
		}
		return nil, fmt.Errorf("exec embedder: %v", err)
	}
	var resp struct {
		Embedding []float32 `json:"embedding"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		return nil, fmt.Errorf("exec embedder: decode response: %w", err)
	}
	if len(resp.Embedding) == 0 {
		return nil, fmt.Errorf("exec embedder: empty embedding")
	}
	if e.Dim > 0 && len(resp.Embedding) != e.Dim {
		return nil, fmt.Errorf("exec embedder: dim %d does not match bundle dim %d", len(resp.Embedding), e.Dim)
	}
	return Normalize(resp.Embedding), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
