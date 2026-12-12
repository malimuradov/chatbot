package channel

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
)

// TelegramConfig configures the Telegram adapter. Token and WebhookSecret come
// from the environment, never from the bundle.
type TelegramConfig struct {
	Token         string
	WebhookSecret string
	Mode          string // long_poll (default) or webhook
	APIBase       string
}

// Telegram is both a webhook handler and a long-poll runner.
type Telegram struct {
	cfg    TelegramConfig
	bot    Chatter
	client *http.Client
	log    *logging.Logger
	base   string
}

// NewTelegram returns nil when no token is configured.
func NewTelegram(cfg TelegramConfig, bot Chatter, client *http.Client, log *logging.Logger) *Telegram {
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.Token == "" {
		return nil
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "long_poll"
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://api.telegram.org"
	}
	if log == nil {
		log = logging.Discard()
	}
	return &Telegram{
		cfg:    cfg,
		bot:    bot,
		client: defaultClient(client),
		log:    log,
		base:   strings.TrimRight(cfg.APIBase, "/"),
	}
}

// TelegramFromEnv builds the channel from TELEGRAM_* variables.
func TelegramFromEnv(env map[string]string, bot Chatter, client *http.Client, log *logging.Logger) *Telegram {
	return NewTelegram(TelegramConfig{
		Token:         lookup(env, "TELEGRAM_BOT_TOKEN"),
		WebhookSecret: lookup(env, "TELEGRAM_WEBHOOK_SECRET"),
		Mode:          lookup(env, "TELEGRAM_MODE"),
		APIBase:       lookup(env, "TELEGRAM_API_BASE"),
	}, bot, client, log)
}

func (t *Telegram) Name() string { return "telegram" }

func (t *Telegram) url(method string) string {
	return t.base + "/bot" + t.cfg.Token + "/" + method
}

// Webhook serves Telegram updates. It always answers 200 so Telegram does not
// replay a message after a transient downstream failure.
func (t *Telegram) Webhook() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if t.cfg.WebhookSecret != "" {
			got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(t.cfg.WebhookSecret)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var update tgUpdate
		if err := json.Unmarshal(body, &update); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := t.handle(r.Context(), update); err != nil {
			t.log.Error("telegram update failed", logging.Err(redactSecret(err, t.cfg.Token)))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
}

// Run long-polls getUpdates until ctx is cancelled. In webhook mode it returns
// immediately.
func (t *Telegram) Run(ctx context.Context) error {
	if t.cfg.Mode != "long_poll" {
		return nil
	}
	var offset int64
	backoff := 500 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		updates, err := t.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			t.log.Warn("telegram poll failed", logging.Err(redactSecret(err, t.cfg.Token)))
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff < 10*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 500 * time.Millisecond
		for _, update := range updates {
			if update.UpdateID >= offset {
				offset = update.UpdateID + 1
			}
			if err := t.handle(ctx, update); err != nil {
				t.log.Error("telegram update failed", logging.Err(redactSecret(err, t.cfg.Token)))
			}
		}
	}
}

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	MessageID int    `json:"message_id"`
	From      tgUser `json:"from"`
	Chat      tgChat `json:"chat"`
	Text      string `json:"text"`
}

type tgUser struct {
	ID           int64  `json:"id"`
	LanguageCode string `json:"language_code"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    tgUser     `json:"from"`
	Data    string     `json:"data"`
	Message *tgMessage `json:"message"`
}

func (t *Telegram) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         25,
		"allowed_updates": []string{"message", "callback_query"},
	}
	body, err := postJSON(ctx, t.client, t.url("getUpdates"), payload, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		OK          bool       `json:"ok"`
		Description string     `json:"description"`
		Result      []tgUpdate `json:"result"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	if !out.OK {
		return nil, fmt.Errorf("telegram getUpdates: %s", truncate(out.Description, 200))
	}
	return out.Result, nil
}

func (t *Telegram) handle(ctx context.Context, update tgUpdate) error {
	userID, chatID, text, lang, callbackID := "", int64(0), "", "", ""
	switch {
	case update.CallbackQuery != nil:
		q := update.CallbackQuery
		userID = strconv.FormatInt(q.From.ID, 10)
		text = q.Data
		lang = shortLang(q.From.LanguageCode)
		callbackID = q.ID
		if q.Message != nil {
			chatID = q.Message.Chat.ID
		}
	case update.Message != nil:
		m := update.Message
		userID = strconv.FormatInt(m.From.ID, 10)
		chatID = m.Chat.ID
		text = m.Text
		lang = shortLang(m.From.LanguageCode)
	}
	if strings.TrimSpace(text) == "" || chatID == 0 {
		return nil
	}
	resp, err := t.bot.Chat(ctx, engine.Request{
		Channel: "telegram",
		UserID:  userID,
		Text:    text,
		Lang:    lang,
	})
	if callbackID != "" {
		_, _ = postJSON(ctx, t.client, t.url("answerCallbackQuery"), map[string]any{
			"callback_query_id": callbackID,
		}, nil)
	}
	if err != nil {
		return err
	}
	return t.send(ctx, chatID, resp)
}

func (t *Telegram) send(ctx context.Context, chatID int64, resp engine.Response) error {
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     RenderText(resp.Text, resp.Options),
		"disable_web_page_preview": true,
	}
	if len(resp.Options) > 0 {
		rows := make([][]map[string]string, 0, len(resp.Options))
		for _, opt := range resp.Options {
			rows = append(rows, []map[string]string{{"text": opt.Label, "callback_data": opt.ID}})
		}
		payload["reply_markup"] = map[string]any{"inline_keyboard": rows}
	}
	_, err := postJSON(ctx, t.client, t.url("sendMessage"), payload, nil)
	return err
}

func shortLang(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if strings.HasPrefix(code, "ru") {
		return "ru"
	}
	if strings.HasPrefix(code, "en") {
		return "en"
	}
	return ""
}
