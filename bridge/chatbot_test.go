package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestChat(t *testing.T, h http.HandlerFunc) *ChatClient {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewChatClient(srv.URL)
	if err != nil {
		t.Fatalf("NewChatClient: %v", err)
	}
	return c
}

func TestChatRequestUsesDocumentedFieldsOnly(t *testing.T) {
	var got map[string]any
	c := newTestChat(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/chat" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q", ct)
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_, _ = io.WriteString(w, `{"text":"answer","handoff":false,"lang":"en"}`)
	})

	reply, err := c.Chat(context.Background(), "1", "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if reply.Text != "answer" {
		t.Fatalf("text = %q", reply.Text)
	}
	if len(got) != 3 {
		t.Fatalf("unexpected field set: %v", got)
	}
	if got["user_id"] != "1" || got["text"] != "hello" || got["channel"] != "bitrix" {
		t.Fatalf("unexpected body: %v", got)
	}
}

func TestChatRateLimitedStillReturnsText(t *testing.T) {
	c := newTestChat(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"text":"Too many messages. Please wait a moment.","rate_limited":true,"handoff":false}`)
	})

	reply, err := c.Chat(context.Background(), "1", "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !reply.RateLimited {
		t.Fatal("rate_limited flag lost")
	}
	if reply.Text == "" {
		t.Fatal("rate-limited text must be kept")
	}
}

func TestChatServerError(t *testing.T) {
	c := newTestChat(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"chat failed"}`)
	})
	if _, err := c.Chat(context.Background(), "1", "hello"); err == nil {
		t.Fatal("expected an error")
	}
}

func TestChatOptionsDecoded(t *testing.T) {
	c := newTestChat(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"text":"Which?","handoff":false,"options":[{"index":1,"id":"win","label":"Windows"},{"index":2,"id":"other","label":"Other"}]}`)
	})
	reply, err := c.Chat(context.Background(), "1", "hello")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(reply.Options) != 2 || reply.Options[0].Index != 1 || reply.Options[1].Label != "Other" {
		t.Fatalf("options = %+v", reply.Options)
	}
}
