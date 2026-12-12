package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"chatbot.local/bot/internal/answer"
	"chatbot.local/bot/internal/config"
	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
	"chatbot.local/bot/internal/metrics"
)

type fakeChat struct {
	mu      sync.Mutex
	reqs    []engine.Request
	reply   engine.Response
	err     error
	panicOn bool
}

func (f *fakeChat) Chat(_ context.Context, req engine.Request) (engine.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.panicOn {
		panic("boom")
	}
	if f.err != nil {
		return engine.Response{}, f.err
	}
	return f.reply, nil
}

func (f *fakeChat) last() engine.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1]
}

func newTestServer(t *testing.T, chat Chatter) *Server {
	t.Helper()
	cfg := config.Default()
	return New(cfg, chat, metrics.New(), logging.Discard())
}

func postChat(t *testing.T, h http.Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestChatJSON(t *testing.T) {
	fake := &fakeChat{reply: engine.Response{
		Text:      "Answer",
		Lang:      "en",
		Citations: []int{1},
		Sources:   []answer.Source{{Index: 1, DocTitle: "VPN guide", Section: "Windows"}},
	}}
	s := newTestServer(t, fake)
	rec := postChat(t, s.Handler(), `{"user_id":"u1","text":"hello","channel":"web"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var out chatResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Text != "Answer" || out.Lang != "en" || len(out.Sources) != 1 {
		t.Fatalf("response = %+v", out)
	}
	if got := fake.last(); got.UserID != "u1" || got.Channel != "web" || got.Text != "hello" {
		t.Fatalf("engine request = %+v", got)
	}
	if rec.Header().Get("X-Request-ID") == "" {
		t.Fatal("missing request id")
	}
}

func TestChatValidationAndErrors(t *testing.T) {
	s := newTestServer(t, &fakeChat{reply: engine.Response{Text: "ok"}})
	h := s.Handler()
	cases := []struct {
		name   string
		method string
		body   string
		status int
	}{
		{"method", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"bad json", http.MethodPost, `{`, http.StatusBadRequest},
		{"unknown field", http.MethodPost, `{"user_id":"u","text":"hi","bogus":1}`, http.StatusBadRequest},
		{"missing user", http.MethodPost, `{"text":"hi"}`, http.StatusBadRequest},
		{"missing text", http.MethodPost, `{"user_id":"u"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/chat", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	wrongType := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader("{}"))
	wrongType.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, wrongType)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("content type status = %d", rec.Code)
	}

	small := config.Default()
	small.Server.MaxBodyBytes = 16
	s2 := New(small, &fakeChat{}, metrics.New(), logging.Discard())
	rec = postChat(t, s2.Handler(), `{"user_id":"u","text":"this body is too long"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("oversize status = %d", rec.Code)
	}
}

func TestChatRateLimitedStatus(t *testing.T) {
	s := newTestServer(t, &fakeChat{reply: engine.Response{Text: "slow down", RateLimited: true}})
	rec := postChat(t, s.Handler(), `{"user_id":"u","text":"hi"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "slow down") {
		t.Fatalf("body = %s", body)
	}
}

func TestChatEngineErrorIsGeneric(t *testing.T) {
	s := newTestServer(t, &fakeChat{err: errors.New("secret upstream detail")})
	rec := postChat(t, s.Handler(), `{"user_id":"u","text":"hi"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret upstream detail") {
		t.Fatalf("error leaked: %s", rec.Body.String())
	}
}

func TestChatPanicRecovered(t *testing.T) {
	s := newTestServer(t, &fakeChat{panicOn: true})
	rec := postChat(t, s.Handler(), `{"user_id":"u","text":"hi"}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestChatSSE(t *testing.T) {
	fake := &fakeChat{reply: engine.Response{
		Text:         "streamed answer",
		Lang:         "en",
		Streamed:     true,
		StreamSuffix: "\n\nSources\n[1] Guide",
	}}
	s := newTestServer(t, &fakeChat{reply: fake.reply})
	// Emit deltas through the request callback, then return the reply.
	chatter := &streamingChat{reply: fake.reply}
	s.chat = chatter

	req := httptest.NewRequest(http.MethodPost, "/chat", strings.NewReader(`{"user_id":"u","text":"hi","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type = %q", ct)
	}
	body := rec.Body.String()
	if strings.Count(body, "event: delta") != 2 {
		t.Fatalf("deltas missing:\n%s", body)
	}
	if !strings.Contains(body, "event: done") || !strings.Contains(body, "Sources") {
		t.Fatalf("done event missing suffix:\n%s", body)
	}
	if !strings.Contains(body, `"stream_suffix":"\n\nSources\n[1] Guide"`) {
		t.Fatalf("suffix encoding:\n%s", body)
	}
}

type streamingChat struct {
	reply engine.Response
}

func (s *streamingChat) Chat(_ context.Context, req engine.Request) (engine.Response, error) {
	if req.OnDelta == nil {
		return engine.Response{}, errors.New("missing OnDelta")
	}
	_ = req.OnDelta("streamed ", "streamed ")
	_ = req.OnDelta("answer", "streamed answer")
	return s.reply, nil
}

func TestHealthMetricsAndWWW(t *testing.T) {
	s := newTestServer(t, &fakeChat{reply: engine.Response{Text: "ok"}})
	h := s.Handler()
	_ = postChat(t, h, `{"user_id":"u","text":"hi"}`)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"ok"`) {
		t.Fatalf("health = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "chat_requests_total") {
		t.Fatalf("metrics body = %s", rec.Body.String())
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics content type = %q", rec.Header().Get("Content-Type"))
	}
}

func TestMountWebhook(t *testing.T) {
	s := newTestServer(t, &fakeChat{})
	called := false
	s.Mount("telegram", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	s.Mount("", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/webhooks/telegram", nil))
	if !called || rec.Code != http.StatusNoContent {
		t.Fatalf("webhook called=%v status=%d", called, rec.Code)
	}
}
