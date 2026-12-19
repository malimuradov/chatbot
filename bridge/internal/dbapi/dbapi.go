// Package dbapi is the safe access layer to the external DB HTTP API.
//
// It deliberately exposes two separate types:
//
//   - Reader implements only GET requests. The bridge's auto-reply path
//     receives a Reader and therefore cannot obtain or call a Writer;
//   - Writer exists only when DB_MODE=read_write. It performs one write per
//     call only after a one-time human approval bound to the exact content
//     hash, valid for 5 minutes, and audits every attempt to JSONL.
//
// The API base URL and key come from DB_API_URL / DB_API_KEY. The key is
// attached only to requests to that base URL and is never written to logs,
// audit records, errors or stdout. Responses are raw untrusted bytes: callers
// must never splice them into system prompts or rule instructions.
//
// The concrete DB endpoints and payload fields are supplied by the explicit
// admin caller and are not guessed here.
package dbapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Mode is the DB API write switch.
type Mode string

const (
	// ModeReadOnly forbids creating a Writer (the default).
	ModeReadOnly Mode = "read_only"
	// ModeReadWrite allows creating a Writer, still gated by human approval.
	ModeReadWrite Mode = "read_write"
)

const (
	// DefaultTimeout bounds every HTTP call.
	DefaultTimeout = 10 * time.Second
	// DefaultMaxResponseBytes bounds every response body.
	DefaultMaxResponseBytes int64 = 1 << 20
	// DefaultReadAttempts is the read retry budget. Writes are never retried.
	DefaultReadAttempts = 3
	// DefaultRetryBase is the initial read retry pause.
	DefaultRetryBase = 200 * time.Millisecond
	maxRetryWait     = 30 * time.Second
	// DefaultAuditPath is the default JSONL audit file for writes.
	DefaultAuditPath = "db-write-audit.jsonl"
	// MaxWriteBodyBytes bounds the exact write content.
	MaxWriteBodyBytes = 1 << 20
)

// Sentinel errors. Use errors.Is.
var (
	ErrDisabled             = errors.New("db api: DB_API_URL is not configured")
	ErrMissingConfig        = errors.New("db api: DB_API_URL and DB_API_KEY are required")
	ErrInvalidMode          = errors.New("db api: DB_MODE must be read_only or read_write")
	ErrInvalidRequest       = errors.New("db api: invalid request")
	ErrReadOnly             = errors.New("db api: write rejected: DB_MODE=read_only")
	ErrResponseTooLarge     = errors.New("db api: response body too large")
	ErrApprovalRequired     = errors.New("db api: human approval is required")
	ErrApprovalDenied       = errors.New("db api: write approval denied")
	ErrApprovalHashMismatch = errors.New("db api: approval is bound to different write content")
	ErrApprovalExpired      = errors.New("db api: approval token expired")
	ErrApprovalInvalid      = errors.New("db api: approval token invalid")
	ErrApprovalUsed         = errors.New("db api: approval token already used")
)

// Config is the DB API configuration. Values come from DB_API_URL,
// DB_API_KEY and DB_MODE, or are constructed directly in tests.
type Config struct {
	BaseURL          string
	APIKey           string
	Mode             Mode
	Timeout          time.Duration
	MaxResponseBytes int64
	AuditPath        string
	ReadAttempts     int
	RetryBase        time.Duration
}

// Enabled reports whether a DB API URL is configured. It does not imply that
// the key is present; constructors validate the full configuration.
func (c Config) Enabled() bool {
	return strings.TrimSpace(c.BaseURL) != ""
}

// LoadConfigFrom reads DB_API_URL, DB_API_KEY and DB_MODE from getenv.
// DB_MODE defaults to read_only; any other value than read_only/read_write is
// a configuration error.
func LoadConfigFrom(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	rawMode := strings.ToLower(strings.TrimSpace(getenv("DB_MODE")))
	mode := ModeReadOnly
	if rawMode != "" {
		switch Mode(rawMode) {
		case ModeReadOnly, ModeReadWrite:
			mode = Mode(rawMode)
		default:
			return Config{}, ErrInvalidMode
		}
	}
	cfg := Config{
		BaseURL:          strings.TrimSpace(getenv("DB_API_URL")),
		APIKey:           strings.TrimSpace(getenv("DB_API_KEY")),
		Mode:             mode,
		Timeout:          DefaultTimeout,
		MaxResponseBytes: DefaultMaxResponseBytes,
		AuditPath:        DefaultAuditPath,
		ReadAttempts:     DefaultReadAttempts,
		RetryBase:        DefaultRetryBase,
	}
	if cfg.BaseURL != "" {
		u, err := url.Parse(cfg.BaseURL)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return Config{}, errors.New("db api: DB_API_URL must be an absolute http(s) URL without credentials, query or fragment")
		}
	}
	return cfg, nil
}

func normalizeConfig(cfg Config) (Config, error) {
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	mode := strings.ToLower(strings.TrimSpace(string(cfg.Mode)))
	switch mode {
	case "":
		cfg.Mode = ModeReadOnly
	case string(ModeReadOnly):
		cfg.Mode = ModeReadOnly
	case string(ModeReadWrite):
		cfg.Mode = ModeReadWrite
	default:
		return Config{}, ErrInvalidMode
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = DefaultMaxResponseBytes
	}
	if strings.TrimSpace(cfg.AuditPath) == "" {
		cfg.AuditPath = DefaultAuditPath
	}
	if cfg.ReadAttempts <= 0 {
		cfg.ReadAttempts = DefaultReadAttempts
	}
	if cfg.ReadAttempts > 10 {
		cfg.ReadAttempts = 10
	}
	if cfg.RetryBase <= 0 {
		cfg.RetryBase = DefaultRetryBase
	}
	return cfg, nil
}

func validateEndpointConfig(cfg Config) error {
	if cfg.BaseURL == "" || cfg.APIKey == "" {
		return ErrMissingConfig
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("db api: DB_API_URL must be an absolute http(s) URL without credentials, query or fragment")
	}
	return nil
}

// Response is a raw DB API response. Body is untrusted data from an external
// system: never splice it into a system prompt or rule instructions.
type Response struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// APIError is a non-2xx DB API response. It never carries the response body,
// the request body or the API key.
type APIError struct {
	StatusCode int
}

func (e *APIError) Error() string {
	return fmt.Sprintf("db api: http %d", e.StatusCode)
}

// ContentHash is the SHA-256 hex digest that binds an approval token to the
// exact write: uppercase method, "\n", path, "\n", exact body bytes.
func ContentHash(method, path string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(strings.ToUpper(strings.TrimSpace(method))))
	h.Write([]byte("\n"))
	h.Write([]byte(strings.TrimSpace(path)))
	h.Write([]byte("\n"))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

type client struct {
	base     *url.URL
	apiKey   string
	timeout  time.Duration
	maxBytes int64
	retry    time.Duration
	http     *http.Client
}

func newClient(cfg Config) (*client, error) {
	if cfg.BaseURL == "" || cfg.APIKey == "" {
		if cfg.BaseURL == "" {
			return nil, ErrDisabled
		}
		return nil, ErrMissingConfig
	}
	if err := validateEndpointConfig(cfg); err != nil {
		return nil, err
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("%w: bad base url", ErrMissingConfig)
	}
	c := &client{
		base:     base,
		apiKey:   cfg.APIKey,
		timeout:  cfg.Timeout,
		maxBytes: cfg.MaxResponseBytes,
		retry:    cfg.RetryBase,
	}
	c.http = &http.Client{
		Timeout: cfg.Timeout,
		// Never follow redirects: the Authorization header must not leak to
		// another host.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c, nil
}

// buildURL joins the configured base URL with a caller-supplied path. Absolute
// URLs and scheme/host changes are rejected so the API key cannot be sent to a
// different host.
func (c *client) buildURL(path string, query url.Values) (*url.URL, error) {
	path = strings.TrimSpace(path)
	if path == "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, fmt.Errorf("%w: path must start with a single /", ErrInvalidRequest)
	}
	if strings.Contains(path, "://") || strings.ContainsAny(path, "?#\r\n\\") {
		return nil, fmt.Errorf("%w: path must not contain a scheme, query, fragment or control characters", ErrInvalidRequest)
	}
	u := *c.base
	u.Path = strings.TrimRight(c.base.Path, "/") + path
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	}
	return &u, nil
}

func withCallTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func readBounded(r io.Reader, max int64) ([]byte, error) {
	if max <= 0 {
		max = DefaultMaxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, ErrResponseTooLarge
	}
	return data, nil
}

// Reader is the read-only surface. It has no method that returns a Writer, and
// Writer does not implement Reader.
type Reader interface {
	Get(ctx context.Context, path string, query url.Values) (Response, error)
}

type reader struct {
	c            *client
	readAttempts int
}

// NewReader creates the read-only DB API client. It works in both modes.
func NewReader(cfg Config) (Reader, error) {
	cfg, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	return &reader{c: c, readAttempts: cfg.ReadAttempts}, nil
}

// Get performs a GET with bounded timeouts and bounded response size. Only
// reads are retried, and only on transport errors, 429 and 5xx.
func (r *reader) Get(ctx context.Context, path string, query url.Values) (Response, error) {
	if r == nil || r.c == nil {
		return Response{}, ErrMissingConfig
	}
	attempts := r.readAttempts
	if attempts <= 0 {
		attempts = 1
	}
	wait := r.c.retry
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
		u, err := r.c.buildURL(path, query)
		if err != nil {
			return Response{}, err
		}
		callCtx, cancel := withCallTimeout(ctx, r.c.timeout)
		req, err := http.NewRequestWithContext(callCtx, http.MethodGet, u.String(), nil)
		if err != nil {
			cancel()
			return Response{}, fmt.Errorf("%w: cannot build GET request", ErrInvalidRequest)
		}
		req.Header.Set("Authorization", "Bearer "+r.c.apiKey)
		req.Header.Set("Accept", "application/json")
		resp, err := r.c.http.Do(req)
		if err != nil {
			cancel()
			lastErr = fmt.Errorf("db api: read %s: %w", path, err)
			if attempt < attempts && sleepCtx(ctx, wait) {
				wait = nextWait(wait)
				continue
			}
			if ctx.Err() != nil {
				return Response{}, ctx.Err()
			}
			return Response{}, lastErr
		}
		body, readErr := readBounded(resp.Body, r.c.maxBytes)
		resp.Body.Close()
		cancel()
		if readErr != nil {
			if errors.Is(readErr, ErrResponseTooLarge) {
				return Response{}, readErr
			}
			lastErr = fmt.Errorf("db api: read %s: response read failed", path)
			if attempt < attempts && sleepCtx(ctx, wait) {
				wait = nextWait(wait)
				continue
			}
			return Response{}, lastErr
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return Response{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: body}, nil
		}
		apiErr := &APIError{StatusCode: resp.StatusCode}
		lastErr = apiErr
		if !retryableReadStatus(resp.StatusCode) || attempt == attempts {
			return Response{}, apiErr
		}
		retryWait := wait
		if ra := retryAfter(resp.Header.Get("Retry-After")); ra > 0 {
			retryWait = ra
		}
		if !sleepCtx(ctx, retryWait) {
			return Response{}, ctx.Err()
		}
		wait = nextWait(wait)
	}
	if lastErr == nil {
		lastErr = errors.New("db api: read failed")
	}
	return Response{}, lastErr
}

func retryableReadStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= 500
}

func nextWait(wait time.Duration) time.Duration {
	next := wait * 2
	if next > maxRetryWait {
		return maxRetryWait
	}
	return next
}

func retryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	var secs int
	if _, err := fmt.Sscanf(raw, "%d", &secs); err != nil || secs <= 0 {
		return 0
	}
	d := time.Duration(secs) * time.Second
	if d > maxRetryWait {
		d = maxRetryWait
	}
	return d
}
