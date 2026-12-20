package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testKey = "vibe_api_test_key"

func newTestVibe(t *testing.T, h http.HandlerFunc) (*VibeClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewVibeClient(srv.URL, testKey)
	if err != nil {
		t.Fatalf("NewVibeClient: %v", err)
	}
	return c, srv
}

func TestRegisterBot(t *testing.T) {
	var (
		gotKey  string
		gotBody map[string]any
	)
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/bots" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		gotKey = r.Header.Get("X-Api-Key")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"success":true,"data":{"botId":42}}`)
	})

	id, reused, err := c.RegisterBot(context.Background(), BotRegistration{Code: "bridge", Name: "Bridge", Type: "bot"})
	if err != nil {
		t.Fatalf("RegisterBot: %v", err)
	}
	if id != 42 || reused {
		t.Fatalf("id=%d reused=%v, want 42/false", id, reused)
	}
	if gotKey != testKey {
		t.Fatalf("X-Api-Key = %q", gotKey)
	}
	if gotBody["eventMode"] != "fetch" {
		t.Fatalf("eventMode = %v, want fetch", gotBody["eventMode"])
	}
	if gotBody["code"] != "bridge" || gotBody["name"] != "Bridge" || gotBody["type"] != "bot" {
		t.Fatalf("unexpected registration body: %v", gotBody)
	}
	if _, ok := gotBody["isSupportOpenline"]; ok {
		t.Fatalf("regular bot must not send isSupportOpenline: %v", gotBody)
	}
}

func TestRegisterOpenlineBot(t *testing.T) {
	var gotBody map[string]any
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/bots" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"success":true,"data":{"botId":43}}`)
	})

	id, reused, err := c.RegisterBot(context.Background(), BotRegistration{Code: "bridge", Name: "Bridge", Type: "openline"})
	if err != nil {
		t.Fatalf("RegisterBot: %v", err)
	}
	if id != 43 || reused {
		t.Fatalf("id=%d reused=%v, want 43/false", id, reused)
	}
	if gotBody["type"] != "openline" || gotBody["isSupportOpenline"] != true || gotBody["eventMode"] != "fetch" {
		t.Fatalf("unexpected openline registration body: %v", gotBody)
	}
}

func TestRegisterBotAlreadyExists(t *testing.T) {
	var calls atomic.Int32
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"success":false,"error":{"code":"BOT_ALREADY_EXISTS","message":"exists"},"data":{"botId":77,"code":"bridge"}}`)
	})

	id, reused, err := c.RegisterBot(context.Background(), BotRegistration{Code: "bridge", Name: "Bridge", Type: "bot"})
	if err != nil {
		t.Fatalf("RegisterBot: %v", err)
	}
	if id != 77 || !reused {
		t.Fatalf("id=%d reused=%v, want 77/true", id, reused)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked.Add(1)
		if r.Header.Get("X-Api-Key") != "" {
			t.Error("api key was sent to the redirect target")
		}
	}))
	defer other.Close()

	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", other.URL+"/v1/bots")
		w.WriteHeader(http.StatusFound)
	})

	if _, _, err := c.RegisterBot(context.Background(), BotRegistration{Code: "bridge", Name: "Bridge", Type: "bot"}); err == nil {
		t.Fatal("expected an error instead of a followed redirect")
	}
	if leaked.Load() != 0 {
		t.Fatalf("redirect target was called %d times", leaked.Load())
	}
}

func TestPollParsesEventsAndOffset(t *testing.T) {
	var gotOffset string
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/bots/42/events" {
			t.Errorf("path = %s", r.URL.Path)
		}
		gotOffset = r.URL.Query().Get("offset")
		_, _ = io.WriteString(w, `{"success":true,"data":{
			"events":[{"eventId":35,"type":"ONIMBOTV2MESSAGEADD","date":"2026-04-13T10:05:00+00:00","data":{
				"bot":{"id":42},
				"message":{"id":1501,"authorId":1,"text":"Hi, bot!","isSystem":false},
				"chat":{"id":87,"dialogId":"chat87","type":"chat"},
				"user":{"id":1,"name":"John Smith"}
			}}],
			"nextOffset":36,"hasMore":false}}`)
	})

	res, err := c.Poll(context.Background(), 42, 36)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if gotOffset != "36" {
		t.Fatalf("offset query = %q, want 36", gotOffset)
	}
	if res.NextOffset != 36 || len(res.Events) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	ev := res.Events[0]
	if ev.Type != eventMessageAdd || ev.Data.Message.Text != "Hi, bot!" || ev.Data.Chat.DialogID != "chat87" || ev.Data.User.ID != 1 {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestPollAcceptsArrayUserAndPreservesRawData(t *testing.T) {
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":true,"data":{
			"events":[{"eventId":8,"type":"ONIMBOTV2MESSAGEADD","date":"2026-12-20T17:06:10+03:00","data":{
				"bot":{"id":560395,"code":"chatbot_bridge","type":"openline"},
				"message":{"id":20011935,"authorId":560397,"text":"Здравствуйте! можно фото","isSystem":false},
				"chat":{"id":1156455,"dialogId":"chat1156455","type":"chat"},
				"user":[{"id":560397,"name":"Центр продаж БУ запчастей"}]
			}}],
			"nextOffset":9,"hasMore":false}}`)
	})

	res, err := c.Poll(context.Background(), 560395, 0)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if res.NextOffset != 9 || len(res.Events) != 1 {
		t.Fatalf("unexpected result: %+v", res)
	}
	ev := res.Events[0]
	if ev.Data.User.ID != 560397 || ev.Data.User.Name != "Центр продаж БУ запчастей" {
		t.Fatalf("array user not decoded: %+v", ev.Data.User)
	}
	if ev.Type != eventMessageAdd || ev.Data.Message.Text != "Здравствуйте! можно фото" ||
		ev.Data.Chat.DialogID != "chat1156455" || len(ev.RawData) == 0 {
		t.Fatalf("unexpected event: %+v", ev)
	}
}

func TestPollToleratesArrayWrappersAndUnknownDataShape(t *testing.T) {
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"success":true,"data":{
			"events":[
				{"eventId":9,"type":"ONIMBOTV2MESSAGEADD","date":"2026-12-20T17:06:10+03:00","data":{
					"bot":[{"id":560395,"code":"chatbot_bridge","type":"openline"}],
					"message":[{"id":20011936,"authorId":9,"text":"Есть в наличии?","isSystem":false}],
					"chat":[{"id":1156455,"dialogId":"chat1156455","type":"chat"}],
					"user":[{"id":9,"name":"Иван"}]
				}},
				{"eventId":10,"type":"ONIMBOTV2JOINCHAT","date":"2026-12-20T17:06:11+03:00","data":{"users":[1,2],"chat":{"id":1156455}}},
				{"eventId":11,"type":"ONIMBOTV2SOMETHING","date":"2026-12-20T17:06:12+03:00","data":[{"id":1}]}
			],
			"nextOffset":12,"hasMore":false}}`)
	})

	res, err := c.Poll(context.Background(), 560395, 9)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if len(res.Events) != 3 || res.NextOffset != 12 {
		t.Fatalf("unexpected result: %+v", res)
	}
	ev := res.Events[0]
	if ev.Data.Bot.ID != 560395 || ev.Data.Message.ID != 20011936 ||
		ev.Data.Message.Text != "Есть в наличии?" || ev.Data.Chat.DialogID != "chat1156455" ||
		ev.Data.User.ID != 9 || ev.Data.User.Name != "Иван" {
		t.Fatalf("array-wrapped fields not decoded: %+v", ev.Data)
	}
	join := res.Events[1]
	if join.Type != "ONIMBOTV2JOINCHAT" || join.Data.Chat.ID != 1156455 || len(join.RawData) == 0 {
		t.Fatalf("non-message event not preserved: %+v", join)
	}
	odd := res.Events[2]
	if odd.Type != "ONIMBOTV2SOMETHING" || len(odd.RawData) == 0 || odd.Data.Message.ID != 0 {
		t.Fatalf("odd event not preserved: %+v", odd)
	}
}

func TestPollWithoutOffsetOnFirstRequest(t *testing.T) {
	var hadOffset bool
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		_, hadOffset = r.URL.Query()["offset"]
		_, _ = io.WriteString(w, `{"success":true,"data":{"events":[],"nextOffset":0,"hasMore":false}}`)
	})

	if _, err := c.Poll(context.Background(), 42, 0); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if hadOffset {
		t.Fatal("first poll must not send offset so the stored position is used")
	}
}

func TestSendMessageBody(t *testing.T) {
	var got map[string]any
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/bots/42/messages" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"id":1502,"uuidMap":[]}}`)
	})

	if err := c.SendMessage(context.Background(), 42, "chat87", "hello"); err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if got["dialogId"] != "chat87" {
		t.Fatalf("dialogId = %v", got["dialogId"])
	}
	fields, ok := got["fields"].(map[string]any)
	if !ok || fields["message"] != "hello" {
		t.Fatalf("fields = %v", got["fields"])
	}
}

func TestRetryAfterParsed(t *testing.T) {
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"success":false,"error":{"code":"RATE_LIMITED","message":"slow down"}}`)
	})

	_, err := c.Poll(context.Background(), 42, 10)
	if err == nil {
		t.Fatal("expected an error")
	}
	ae, ok := err.(*APIError)
	if !ok {
		t.Fatalf("error type = %T", err)
	}
	if ae.RetryAfter != 2*time.Second {
		t.Fatalf("RetryAfter = %s", ae.RetryAfter)
	}
	if !ae.Retryable() {
		t.Fatal("429 RATE_LIMITED must be retryable")
	}
}

func TestAPIPathGuard(t *testing.T) {
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must not reach the server")
	})
	if _, err := c.do(context.Background(), http.MethodGet, "//evil.example/v1/bots", nil, nil); err == nil {
		t.Fatal("expected path validation error")
	}
}

func TestPollWaitPolicy(t *testing.T) {
	busy := &APIError{StatusCode: http.StatusConflict, Code: "BOT_EVENTS_BUSY", RetryAfter: time.Second}
	if wait, fatal := pollWait(busy, initialBackoff); fatal || wait != time.Second {
		t.Fatalf("busy: wait=%s fatal=%v", wait, fatal)
	}

	internal := &APIError{StatusCode: http.StatusInternalServerError, Code: "INTERNAL_ERROR"}
	wait, fatal := pollWait(internal, 5*time.Second)
	if fatal || wait != 5*time.Second {
		t.Fatalf("internal: wait=%s fatal=%v", wait, fatal)
	}

	notFound := &APIError{StatusCode: http.StatusNotFound, Code: "BOT_NOT_FOUND"}
	if _, fatal := pollWait(notFound, initialBackoff); !fatal {
		t.Fatal("404 must stop the loop")
	}

	if got := nextBackoff(40 * time.Second); got != maxBackoff {
		t.Fatalf("nextBackoff(40s) = %s, want %s", got, maxBackoff)
	}
}

func TestParseAPIErrorKeepsBodyText(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusBadGateway, Header: http.Header{}}
	ae := parseAPIError(resp, []byte(strings.Repeat("x", 10)))
	if ae.Code != "" || ae.Message != strings.Repeat("x", 10) {
		t.Fatalf("unexpected error: %+v", ae)
	}
}
