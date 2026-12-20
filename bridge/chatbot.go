package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ChatOption is one choice returned by POST /chat.
type ChatOption struct {
	Index int    `json:"index"`
	ID    string `json:"id"`
	Label string `json:"label"`
}

// ChatReply is the parsed POST /chat answer. Only documented fields are read;
// unknown ones are ignored on decode.
type ChatReply struct {
	Text        string       `json:"text"`
	Lang        string       `json:"lang"`
	Options     []ChatOption `json:"options"`
	Handoff     bool         `json:"handoff"`
	RateLimited bool         `json:"rate_limited"`
}

// ChatClient calls the local chatbot runtime.
type ChatClient struct {
	base *url.URL
	http *http.Client
}

// NewChatClient builds a client for CHATBOT_URL with the default timeout.
func NewChatClient(baseURL string) (*ChatClient, error) {
	return NewChatClientWithTimeout(baseURL, 0)
}

// NewChatClientWithTimeout builds a client for CHATBOT_URL. The timeout must
// exceed the chatbot's LLM timeout (LLM_TIMEOUT_MS): otherwise the bridge
// aborts a still-running answer and holds the dialog. Non-positive values
// fall back to the default.
func NewChatClientWithTimeout(baseURL string, timeout time.Duration) (*ChatClient, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return nil, fmt.Errorf("parse chatbot url: %w", err)
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("chatbot url must be absolute http(s)")
	}
	if timeout <= 0 {
		timeout = defaultChatbotTimeout
	}
	return &ChatClient{
		base: u,
		http: &http.Client{Timeout: timeout},
	}, nil
}

// chatRequest lists exactly the fields POST /chat accepts. The handler rejects
// unknown fields, so the struct must stay in sync with the runtime contract.
type chatRequest struct {
	UserID  string `json:"user_id"`
	Text    string `json:"text"`
	Channel string `json:"channel"`
}

// Chat sends one user turn to /chat as channel="bitrix".
//
// A rate-limited answer is not an error: the runtime returns HTTP 429 together
// with a localized text that must still be shown to the user.
func (c *ChatClient) Chat(ctx context.Context, userID, text string) (ChatReply, error) {
	return c.ChatWithChannel(ctx, userID, "bitrix", text)
}

// ChatWithChannel sends one turn with an explicit channel. The bridge uses it
// through an optional interface so existing test doubles stay compatible.
func (c *ChatClient) ChatWithChannel(ctx context.Context, userID, channel, text string) (ChatReply, error) {
	channel = strings.ToLower(strings.TrimSpace(channel))
	if channel == "" {
		channel = "bitrix"
	}
	payload, err := json.Marshal(chatRequest{UserID: userID, Text: text, Channel: channel})
	if err != nil {
		return ChatReply{}, err
	}

	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/chat"
	u.RawPath = ""
	u.RawQuery = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(payload))
	if err != nil {
		return ChatReply{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return ChatReply{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIBody))
	if err != nil {
		return ChatReply{}, err
	}

	var reply ChatReply
	decodeErr := json.Unmarshal(body, &reply)
	rateLimitedStatus := resp.StatusCode == http.StatusTooManyRequests

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if rateLimitedStatus && decodeErr == nil && strings.TrimSpace(reply.Text) != "" {
			reply.RateLimited = true
			return reply, nil
		}
		return reply, fmt.Errorf("chatbot: http %d: %s", resp.StatusCode, truncateText(string(body), 200))
	}
	if decodeErr != nil {
		return ChatReply{}, fmt.Errorf("decode chat response: %w", decodeErr)
	}
	return reply, nil
}
