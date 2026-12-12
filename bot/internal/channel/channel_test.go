package channel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
)

type fakeChatter struct {
	mu     sync.Mutex
	reqs   []engine.Request
	reply  engine.Response
	err    error
	onChat func(req engine.Request)
}

func (f *fakeChatter) Chat(_ context.Context, req engine.Request) (engine.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	if f.onChat != nil {
		f.onChat(req)
	}
	if f.err != nil {
		return engine.Response{}, f.err
	}
	return f.reply, nil
}

func (f *fakeChatter) last() engine.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		return engine.Request{}
	}
	return f.reqs[len(f.reqs)-1]
}

func (f *fakeChatter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return data
}

func TestRenderTextNumbersOptions(t *testing.T) {
	got := RenderText("Which path?", []engine.Option{
		{Index: 1, ID: "a", Label: "Path A"},
		{Index: 2, ID: "b", Label: "Path B"},
	})
	want := "Which path?\n\n1. Path A\n2. Path B"
	if got != want {
		t.Fatalf("RenderText = %q, want %q", got, want)
	}
	if RenderText("plain", nil) != "plain" {
		t.Fatal("no-option render changed text")
	}
}

func TestTelegramWebhookSendsReplyAndInlineKeyboard(t *testing.T) {
	var sent map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &sent); err != nil {
			t.Errorf("decode sendMessage: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()

	bot := &fakeChatter{reply: engine.Response{
		Text: "Which path?",
		Lang: "ru",
		Options: []engine.Option{
			{Index: 1, ID: "a", Label: "Путь A"},
			{Index: 2, ID: "b", Label: "Путь B"},
		},
	}}
	tg := NewTelegram(TelegramConfig{
		Token:         "TEST_TOKEN",
		WebhookSecret: "s3cret",
		APIBase:       api.URL,
	}, bot, api.Client(), logging.Discard())
	if tg == nil {
		t.Fatal("telegram disabled")
	}

	req := httptest.NewRequest(http.MethodPost, "/webhooks/telegram", strings.NewReader(string(fixture(t, "telegram_update.json"))))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "s3cret")
	rec := httptest.NewRecorder()
	tg.Webhook().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if bot.count() != 1 {
		t.Fatalf("chat calls = %d", bot.count())
	}
	got := bot.last()
	if got.Channel != "telegram" || got.UserID != "777001" || got.Lang != "ru" || !strings.Contains(got.Text, "789") {
		t.Fatalf("request = %+v", got)
	}
	if sent == nil {
		t.Fatal("sendMessage not called")
	}
	if !strings.Contains(sent["text"].(string), "1. Путь A") {
		t.Fatalf("text = %v", sent["text"])
	}
	markup, ok := sent["reply_markup"].(map[string]any)
	if !ok {
		t.Fatalf("reply_markup = %v", sent["reply_markup"])
	}
	rows := markup["inline_keyboard"].([]any)
	if len(rows) != 2 {
		t.Fatalf("keyboard rows = %d", len(rows))
	}
	first := rows[0].([]any)[0].(map[string]any)
	if first["callback_data"] != "a" || first["text"] != "Путь A" {
		t.Fatalf("first button = %+v", first)
	}
}

func TestTelegramWebhookRejectsBadSecret(t *testing.T) {
	bot := &fakeChatter{}
	tg := NewTelegram(TelegramConfig{Token: "T", WebhookSecret: "right"}, bot, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/telegram", strings.NewReader(string(fixture(t, "telegram_update.json"))))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "wrong")
	rec := httptest.NewRecorder()
	tg.Webhook().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
	if bot.count() != 0 {
		t.Fatal("chat called despite bad secret")
	}
}

func TestTelegramCallbackUsesOptionID(t *testing.T) {
	var answered bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") {
			answered = true
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()
	bot := &fakeChatter{reply: engine.Response{Text: "Done."}}
	tg := NewTelegram(TelegramConfig{Token: "T", APIBase: api.URL}, bot, api.Client(), nil)
	update := `{"update_id":2,"callback_query":{"id":"cb1","from":{"id":5},"data":"a","message":{"message_id":3,"chat":{"id":5}}}}`
	rec := httptest.NewRecorder()
	tg.Webhook().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(update)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := bot.last(); got.Text != "a" || got.UserID != "5" {
		t.Fatalf("request = %+v", got)
	}
	if !answered {
		t.Fatal("answerCallbackQuery not called")
	}
}

func TestTelegramDisabledAndMode(t *testing.T) {
	if NewTelegram(TelegramConfig{}, &fakeChatter{}, nil, nil) != nil {
		t.Fatal("telegram enabled without token")
	}
	tg := NewTelegram(TelegramConfig{Token: "T", Mode: "webhook"}, &fakeChatter{}, nil, nil)
	if err := tg.Run(context.Background()); err != nil {
		t.Fatalf("webhook mode Run = %v", err)
	}
}

func TestChannelErrorsRedactTokens(t *testing.T) {
	var buf bytes.Buffer
	log := logging.New(&buf, logging.Info)
	bot := &fakeChatter{reply: engine.Response{Text: "ok"}}
	// Nothing listens on port 1, so the send fails and the error contains the
	// request URL (which holds the token).
	tg := NewTelegram(TelegramConfig{Token: "LEAKME", APIBase: "http://127.0.0.1:1"}, bot, &http.Client{}, log)
	rec := httptest.NewRecorder()
	tg.Webhook().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(fixture(t, "telegram_update.json")))))
	if strings.Contains(buf.String(), "LEAKME") {
		t.Fatalf("token leaked into logs: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "telegram update failed") {
		t.Fatalf("expected failure log, got %q", buf.String())
	}
}

func waSignature(body, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestWhatsAppVerifyHandshake(t *testing.T) {
	wa := NewWhatsApp(WhatsAppConfig{
		AccessToken: "tok", PhoneNumberID: "123", VerifyToken: "verify", AppSecret: "secret",
	}, &fakeChatter{}, nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/webhooks/whatsapp?hub.mode=subscribe&hub.verify_token=verify&hub.challenge=abc123", nil)
	rec := httptest.NewRecorder()
	wa.Webhook().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "abc123" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	bad := httptest.NewRequest(http.MethodGet, "/webhooks/whatsapp?hub.mode=subscribe&hub.verify_token=no&hub.challenge=abc", nil)
	rec = httptest.NewRecorder()
	wa.Webhook().ServeHTTP(rec, bad)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bad token status = %d", rec.Code)
	}
}

func TestWhatsAppFinalMessageAndSignature(t *testing.T) {
	body := string(fixture(t, "whatsapp_message.json"))
	var sent map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v20.0/123/messages" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sent)
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.OUT"}]}`))
	}))
	defer api.Close()

	bot := &fakeChatter{reply: engine.Response{Text: "Grounded.", Lang: "en"}}
	wa := NewWhatsApp(WhatsAppConfig{
		AccessToken: "tok", PhoneNumberID: "123", AppSecret: "secret", VerifyToken: "verify", APIBase: api.URL,
	}, bot, api.Client(), nil)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/whatsapp", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", waSignature(body, "secret"))
	rec := httptest.NewRecorder()
	wa.Webhook().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "EVENT_RECEIVED" {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
	if bot.count() != 1 {
		t.Fatalf("chat calls = %d", bot.count())
	}
	if got := bot.last(); got.Channel != "whatsapp" || got.UserID != "491701234567" || got.Text != "final message only" {
		t.Fatalf("request = %+v", got)
	}
	if sent == nil {
		t.Fatal("send not called")
	}
	if sent["to"] != "491701234567" || sent["type"] != "text" {
		t.Fatalf("payload = %+v", sent)
	}
	text := sent["text"].(map[string]any)
	if text["body"] != "Grounded." {
		t.Fatalf("body = %v", text["body"])
	}
}

func TestWhatsAppRejectsBadSignatureAndMissingSecret(t *testing.T) {
	body := string(fixture(t, "whatsapp_message.json"))
	bot := &fakeChatter{}
	wa := NewWhatsApp(WhatsAppConfig{AccessToken: "tok", PhoneNumberID: "123", AppSecret: "secret"}, bot, nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/whatsapp", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", waSignature(body, "wrong"))
	rec := httptest.NewRecorder()
	wa.Webhook().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || bot.count() != 0 {
		t.Fatalf("status=%d calls=%d", rec.Code, bot.count())
	}

	noSecret := NewWhatsApp(WhatsAppConfig{AccessToken: "tok", PhoneNumberID: "123"}, bot, nil, nil)
	rec = httptest.NewRecorder()
	noSecret.Webhook().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("missing secret status = %d", rec.Code)
	}
}

func TestMaxGetUpdatesAndReply(t *testing.T) {
	var sent map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/updates":
			if r.URL.Query().Get("access_token") != "mtok" {
				t.Errorf("token = %q", r.URL.Query().Get("access_token"))
			}
			_, _ = w.Write([]byte(`{"updates":[` + string(fixture(t, "max_update.json")) + `],"marker":"next"}`))
		case "/messages":
			if r.URL.Query().Get("chat_id") != "4242" {
				t.Errorf("chat_id = %q", r.URL.Query().Get("chat_id"))
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &sent)
			_, _ = w.Write([]byte(`{"message":{"body":{"mid":"out"}}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer api.Close()

	bot := &fakeChatter{reply: engine.Response{Text: "Ответ", Lang: "ru"}}
	mx := NewMax(MaxConfig{Token: "mtok", APIBase: api.URL}, bot, api.Client(), nil)
	updates, marker, err := mx.getUpdates(context.Background(), "")
	if err != nil {
		t.Fatalf("getUpdates: %v", err)
	}
	if marker != "next" || len(updates) != 1 {
		t.Fatalf("marker=%q updates=%d", marker, len(updates))
	}
	if err := mx.handle(context.Background(), updates[0]); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if got := bot.last(); got.Channel != "max" || got.UserID != "9001" || !strings.Contains(got.Text, "789") {
		t.Fatalf("request = %+v", got)
	}
	if sent == nil || sent["text"] != "Ответ" {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestMaxWebhookAndDisabled(t *testing.T) {
	if NewMax(MaxConfig{}, &fakeChatter{}, nil, nil) != nil {
		t.Fatal("max enabled without token")
	}
	bot := &fakeChatter{reply: engine.Response{Text: "ok"}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer api.Close()
	mx := NewMax(MaxConfig{Token: "t", Mode: "webhook", WebhookSecret: "s", APIBase: api.URL}, bot, api.Client(), nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(fixture(t, "max_update.json"))))
	req.Header.Set("X-Max-Bot-Api-Secret", "s")
	mx.Webhook().ServeHTTP(rec, req)
	// Sending fails because there is no real API endpoint, but the update must
	// still be processed and acknowledged.
	if rec.Code != http.StatusOK || bot.count() != 1 {
		t.Fatalf("status=%d calls=%d", rec.Code, bot.count())
	}
}
