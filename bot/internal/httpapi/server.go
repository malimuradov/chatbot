// Package httpapi serves the JSON chat API, health and metrics endpoints, and
// mounts channel webhooks. It contains transport concerns only: the engine owns
// conversation behavior and the bundle owns localized strings.
package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"chatbot.local/bot/internal/config"
	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
	"chatbot.local/bot/internal/metrics"
)

// Chatter is the engine surface used by the HTTP layer.
type Chatter interface {
	Chat(ctx context.Context, req engine.Request) (engine.Response, error)
}

// UIStrings is implemented by the engine so transport-level messages can be
// localized from the bundle.
type UIStrings interface {
	UIString(lang, key string) string
}

// Server owns the route table.
type Server struct {
	cfg     *config.Config
	chat    Chatter
	metrics *metrics.Metrics
	log     *logging.Logger
	mux     *http.ServeMux
	started time.Time
}

// New builds a server. nil metrics and logger are replaced with no-ops.
func New(cfg *config.Config, chat Chatter, m *metrics.Metrics, log *logging.Logger) *Server {
	if cfg == nil {
		cfg = config.Default()
	}
	if m == nil {
		m = metrics.New()
	}
	if log == nil {
		log = logging.Discard()
	}
	s := &Server{
		cfg:     cfg,
		chat:    chat,
		metrics: m,
		log:     log,
		mux:     http.NewServeMux(),
		started: time.Now(),
	}
	s.mux.HandleFunc("/chat", s.handleChat)
	s.mux.HandleFunc("/healthz", s.handleHealth)
	s.mux.HandleFunc("/metrics", s.handleMetrics)
	return s
}

// Mount attaches a channel webhook at /webhooks/<name>. A nil handler is
// ignored, so channels can stay disabled without extra wiring.
func (s *Server) Mount(name string, handler http.Handler) {
	if handler == nil || strings.TrimSpace(name) == "" {
		return
	}
	s.mux.Handle("/webhooks/"+name, handler)
}

// Handler returns the middleware-wrapped route table.
func (s *Server) Handler() http.Handler {
	return s.recoverer(s.logRequests(s.mux))
}

type chatRequest struct {
	UserID  string `json:"user_id"`
	Text    string `json:"text"`
	Lang    string `json:"lang"`
	Channel string `json:"channel"`
	Stream  bool   `json:"stream"`
}

// chatResponse flattens engine.Response and exposes the stream suffix that the
// engine keeps out of JSON when deltas were already delivered.
type chatResponse struct {
	engine.Response
	StreamSuffix string `json:"stream_suffix,omitempty"`
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(strings.ToLower(ct), "application/json") {
		writeError(w, http.StatusUnsupportedMediaType, "expected application/json")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(s.cfg.Server.MaxBodyBytes))
	var in chatRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.TrimSpace(in.UserID) == "" {
		writeError(w, http.StatusBadRequest, "user_id is required")
		return
	}
	if strings.TrimSpace(in.Text) == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}
	if in.Channel == "" {
		in.Channel = "http"
	}
	ch := channelName(in.Channel)
	started := time.Now()
	req := engine.Request{
		Channel: ch,
		UserID:  in.UserID,
		Text:    in.Text,
		Lang:    in.Lang,
		Stream:  in.Stream,
	}

	if in.Stream || acceptsSSE(r) {
		s.serveStream(w, r, req, ch, started)
		return
	}

	resp, err := s.chat.Chat(r.Context(), req)
	duration := time.Since(started).Seconds()
	s.observe(ch, resp, duration)
	if err != nil {
		s.metrics.Inc("chat_errors_total", metrics.Labels{"channel": ch})
		s.log.Error("chat failed", logging.Err(err), logging.String("channel", ch))
		writeError(w, http.StatusInternalServerError, "chat failed")
		return
	}
	writeJSON(w, statusFor(resp), chatResponse{Response: resp})
}

// serveStream emits server-sent events. Model deltas are delivered as they
// arrive; the final event carries the complete response and any suffix that
// follows the deltas (the Sources block).
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, req engine.Request, ch string, started time.Time) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var streamErr error
	req.OnDelta = func(delta, full string) error {
		if err := writeSSE(w, "delta", map[string]string{"text": delta, "full": full}); err != nil {
			streamErr = err
			return err
		}
		flusher.Flush()
		return nil
	}
	resp, err := s.chat.Chat(r.Context(), req)
	duration := time.Since(started).Seconds()
	s.observe(ch, resp, duration)
	if err != nil {
		s.metrics.Inc("chat_errors_total", metrics.Labels{"channel": ch})
		s.log.Error("chat stream failed", logging.Err(err), logging.String("channel", ch))
		_ = writeSSE(w, "error", map[string]string{"error": "chat failed"})
		flusher.Flush()
		return
	}
	_ = writeSSE(w, "done", chatResponse{Response: resp, StreamSuffix: resp.StreamSuffix})
	flusher.Flush()
	if streamErr != nil {
		s.log.Debug("stream write aborted", logging.String("channel", ch))
	}
}

func acceptsSSE(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream")
}

func statusFor(resp engine.Response) int {
	if resp.RateLimited {
		return http.StatusTooManyRequests
	}
	return http.StatusOK
}

func (s *Server) observe(ch string, resp engine.Response, seconds float64) {
	s.metrics.Inc("chat_requests_total", metrics.Labels{"channel": ch})
	s.metrics.Observe("chat_duration_seconds", metrics.Labels{"channel": ch}, seconds)
	if resp.Cached {
		s.metrics.Inc("cache_hits_total", metrics.Labels{"channel": ch})
	}
	if resp.Handoff {
		s.metrics.Inc("handoffs_total", metrics.Labels{"channel": ch})
	}
	if resp.Degraded {
		s.metrics.Inc("degraded_total", metrics.Labels{"channel": ch})
	}
	if resp.RateLimited {
		s.metrics.Inc("rate_limited_total", metrics.Labels{"channel": ch})
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"uptime_s": int64(time.Since(s.started).Seconds()),
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = s.metrics.WritePrometheus(w)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeSSE(w io.Writer, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}

func channelName(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "http"
	}
	var b strings.Builder
	for _, r := range v {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "http"
	}
	return b.String()
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		if r.URL.Path == "/metrics" {
			return
		}
		s.log.Info("http request",
			logging.String("method", r.Method),
			logging.String("path", r.URL.Path),
			logging.Int("status", sw.status),
			logging.Float("duration_ms", float64(time.Since(started).Microseconds())/1000),
			logging.String("request_id", r.Header.Get("X-Request-ID")),
		)
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.metrics.Inc("panics_total", nil)
				s.log.Error("panic serving request", logging.String("path", r.URL.Path))
				http.Error(w, "internal error", http.StatusInternalServerError)
			}
		}()
		if r.Header.Get("X-Request-ID") == "" {
			r.Header.Set("X-Request-ID", newRequestID())
		}
		w.Header().Set("X-Request-ID", r.Header.Get("X-Request-ID"))
		next.ServeHTTP(w, r)
	})
}

// statusWriter records the status and request id and forwards Flush so SSE
// keeps working through the middleware.
type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(status int) {
	if !w.wrote {
		w.status = status
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func newRequestID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "req-unknown"
	}
	return hex.EncodeToString(buf[:])
}
