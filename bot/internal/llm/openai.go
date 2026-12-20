package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// defaultTimeout leaves enough room for reasoning models that think before
// producing the first visible token.
const defaultTimeout = 120 * time.Second

var retriableStatus = map[int]bool{
	408: true, 409: true, 429: true,
	500: true, 502: true, 503: true, 504: true,
}

// HTTPClient talks to one OpenAI-compatible /chat/completions endpoint.
type HTTPClient struct {
	BaseURL     string
	APIKey      string
	Model       string
	Timeout     time.Duration
	MaxRetries  int
	BackoffBase time.Duration
	HTTP        *http.Client
	// ReasoningEffort, when non-empty, is sent as reasoning_effort. Empty
	// values fall back to the LLM_REASONING_EFFORT environment variable.
	ReasoningEffort string
	// MaxTokens, when positive, overrides the request token budget. Zero
	// falls back to LLM_MAX_TOKENS and then to Request.MaxTokens.
	MaxTokens int
}

// NewHTTP builds a client. baseURL is expected to include the API prefix, e.g.
// http://127.0.0.1:8099/v1.
func NewHTTP(baseURL, apiKey, model string, timeout time.Duration, maxRetries int) *HTTPClient {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if maxRetries < 0 {
		maxRetries = 0
	}
	return &HTTPClient{
		BaseURL:         strings.TrimSpace(baseURL),
		APIKey:          apiKey,
		Model:           model,
		Timeout:         timeout,
		MaxRetries:      maxRetries,
		BackoffBase:     150 * time.Millisecond,
		HTTP:            &http.Client{},
		ReasoningEffort: strings.TrimSpace(os.Getenv("LLM_REASONING_EFFORT")),
		MaxTokens:       envPositiveInt("LLM_MAX_TOKENS"),
	}
}

func envPositiveInt(key string) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// Chat implements Client.
func (c *HTTPClient) Chat(ctx context.Context, req Request) (Response, error) {
	if c.BaseURL == "" {
		return Response{}, &Error{Err: errors.New("chat base URL is empty; set the configured env var")}
	}
	if c.Model == "" {
		return Response{}, &Error{Err: errors.New("chat model name is empty")}
	}
	var last error
	for attempt := 0; attempt <= c.MaxRetries; attempt++ {
		resp, err := c.once(ctx, req)
		if err == nil {
			return resp, nil
		}
		last = err
		if ctx.Err() != nil || !IsRetriable(err) || attempt == c.MaxRetries {
			return Response{}, err
		}
		if err := backoff(ctx, c.BackoffBase, attempt); err != nil {
			return Response{}, &Error{Err: err}
		}
	}
	return Response{}, last
}

func (c *HTTPClient) once(ctx context.Context, req Request) (Response, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	payload := map[string]any{
		"model":    c.Model,
		"messages": req.Messages,
		"stream":   req.Stream,
	}
	if req.Temperature > 0 {
		payload["temperature"] = req.Temperature
	}
	maxTokens := req.MaxTokens
	if c.MaxTokens > 0 {
		maxTokens = c.MaxTokens
	} else if envMax := envPositiveInt("LLM_MAX_TOKENS"); envMax > 0 {
		maxTokens = envMax
	}
	if maxTokens > 0 {
		payload["max_tokens"] = maxTokens
	}
	reasoning := strings.TrimSpace(c.ReasoningEffort)
	if reasoning == "" {
		reasoning = strings.TrimSpace(os.Getenv("LLM_REASONING_EFFORT"))
	}
	if reasoning != "" {
		payload["reasoning_effort"] = reasoning
	}
	if req.Stream {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, &Error{Err: fmt.Errorf("encode request: %w", err)}
	}
	url := strings.TrimRight(c.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return Response{}, &Error{Err: fmt.Errorf("build request: %w", err)}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}

	start := time.Now()
	resp, err := c.client().Do(httpReq)
	if err != nil {
		return Response{}, &Error{Err: err, Retriable: ctx.Err() == nil}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return Response{}, &Error{
			Status:    resp.StatusCode,
			Retriable: retriableStatus[resp.StatusCode],
			Err:       fmt.Errorf("chat completion failed"),
		}
	}
	if req.Stream {
		return streamResponse(resp.Body, start, req.OnDelta)
	}
	return jsonResponse(resp.Body, start, c.Model)
}

func (c *HTTPClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

type chatCompletion struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage Usage `json:"usage"`
}

func jsonResponse(body io.Reader, start time.Time, fallbackModel string) (Response, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 8<<20))
	if err != nil {
		return Response{}, &Error{Err: fmt.Errorf("read response: %w", err), Retriable: true}
	}
	var data chatCompletion
	if err := json.Unmarshal(raw, &data); err != nil {
		return Response{}, &Error{Err: fmt.Errorf("decode response: %w", err)}
	}
	if len(data.Choices) == 0 {
		return Response{}, &Error{Err: errors.New("chat response has no choices")}
	}
	latency := float64(time.Since(start).Microseconds()) / 1000.0
	model := data.Model
	if model == "" {
		model = fallbackModel
	}
	finish := data.Choices[0].FinishReason
	if finish == "" {
		finish = "stop"
	}
	return Response{
		Text:         data.Choices[0].Message.Content,
		Model:        model,
		Usage:        data.Usage,
		LatencyMS:    latency,
		TTFTMS:       latency,
		FinishReason: finish,
	}, nil
}

func streamResponse(body io.Reader, start time.Time, onDelta func(delta, full string) error) (Response, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 2<<20)
	var text strings.Builder
	var usage Usage
	model := ""
	finish := "stop"
	ttft := 0.0
	emitted := false
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			break
		}
		var chunk chatCompletion
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Model != "" {
			model = chunk.Model
		}
		if chunk.Usage.Total() > 0 {
			usage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				finish = choice.FinishReason
			}
			delta := choice.Delta.Content
			if delta == "" {
				continue
			}
			if !emitted {
				emitted = true
				ttft = float64(time.Since(start).Microseconds()) / 1000.0
			}
			text.WriteString(delta)
			if onDelta != nil {
				if err := onDelta(delta, text.String()); err != nil {
					return Response{}, &Error{Err: fmt.Errorf("stream consumer: %w", err)}
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		// Retrying after deltas were delivered would duplicate text.
		return Response{}, &Error{Err: fmt.Errorf("read stream: %w", err), Retriable: !emitted}
	}
	latency := float64(time.Since(start).Microseconds()) / 1000.0
	if model == "" {
		model = "streamed"
	}
	if ttft == 0 {
		ttft = latency
	}
	return Response{
		Text:         text.String(),
		Model:        model,
		Usage:        usage,
		LatencyMS:    latency,
		TTFTMS:       ttft,
		FinishReason: finish,
	}, nil
}
