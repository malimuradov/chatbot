package channel

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
)

// MaxConfig configures the Max (max.ru) bot adapter.
type MaxConfig struct {
	Token         string
	WebhookSecret string
	Mode          string // long_poll (default) or webhook
	APIBase       string
}

// Max is both a long-poll runner and an optional webhook handler.
type Max struct {
	cfg    MaxConfig
	bot    Chatter
	client *http.Client
	log    *logging.Logger
	base   string
}

// NewMax returns nil when no token is configured.
func NewMax(cfg MaxConfig, bot Chatter, client *http.Client, log *logging.Logger) *Max {
	cfg.Token = strings.TrimSpace(cfg.Token)
	if cfg.Token == "" {
		return nil
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "long_poll"
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://botapi.max.ru"
	}
	if log == nil {
		log = logging.Discard()
	}
	return &Max{
		cfg:    cfg,
		bot:    bot,
		client: defaultClient(client),
		log:    log,
		base:   strings.TrimRight(cfg.APIBase, "/"),
	}
}

// MaxFromEnv builds the adapter from MAX_* variables.
func MaxFromEnv(env map[string]string, bot Chatter, client *http.Client, log *logging.Logger) *Max {
	return NewMax(MaxConfig{
		Token:         lookup(env, "MAX_BOT_TOKEN"),
		WebhookSecret: lookup(env, "MAX_WEBHOOK_SECRET"),
		Mode:          lookup(env, "MAX_MODE"),
		APIBase:       lookup(env, "MAX_BASE_URL"),
	}, bot, client, log)
}

func (m *Max) Name() string { return "max" }

func (m *Max) endpoint(path string) string {
	return m.base + path + "?" + url.Values{"access_token": {m.cfg.Token}}.Encode()
}

func (m *Max) Webhook() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if m.cfg.WebhookSecret != "" {
			got := r.Header.Get("X-Max-Bot-Api-Secret")
			if subtle.ConstantTimeCompare([]byte(got), []byte(m.cfg.WebhookSecret)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var update maxUpdate
		if err := json.Unmarshal(body, &update); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if err := m.handle(r.Context(), update); err != nil {
			m.log.Error("max update failed", logging.Err(redactSecret(err, m.cfg.Token)))
		}
		w.WriteHeader(http.StatusOK)
	})
}

// Run long-polls /updates until ctx is cancelled.
func (m *Max) Run(ctx context.Context) error {
	if m.cfg.Mode != "long_poll" {
		return nil
	}
	marker := ""
	backoff := 500 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}
		updates, next, err := m.getUpdates(ctx, marker)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			m.log.Warn("max poll failed", logging.Err(redactSecret(err, m.cfg.Token)))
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
		if next != "" {
			marker = next
		}
		for _, update := range updates {
			if err := m.handle(ctx, update); err != nil {
				m.log.Error("max update failed", logging.Err(redactSecret(err, m.cfg.Token)))
			}
		}
	}
}

type maxUpdate struct {
	UpdateType string      `json:"update_type"`
	Timestamp  int64       `json:"timestamp"`
	Message    *maxMessage `json:"message"`
}

type maxMessage struct {
	Sender struct {
		UserID int64  `json:"user_id"`
		Name   string `json:"name"`
	} `json:"sender"`
	Recipient struct {
		ChatID   int64  `json:"chat_id"`
		ChatType string `json:"chat_type"`
	} `json:"recipient"`
	Body struct {
		Mid  string `json:"mid"`
		Seq  int64  `json:"seq"`
		Text string `json:"text"`
	} `json:"body"`
}

func (m *Max) getUpdates(ctx context.Context, marker string) ([]maxUpdate, string, error) {
	q := url.Values{"access_token": {m.cfg.Token}, "timeout": {"25"}}
	if marker != "" {
		q.Set("marker", marker)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.base+"/updates?"+q.Encode(), nil)
	if err != nil {
		return nil, "", fmt.Errorf("build updates request")
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("max updates: status %d", resp.StatusCode)
	}
	var out struct {
		Updates []maxUpdate `json:"updates"`
		Marker  *string     `json:"marker"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, "", err
	}
	next := ""
	if out.Marker != nil {
		next = *out.Marker
	}
	return out.Updates, next, nil
}

func (m *Max) handle(ctx context.Context, update maxUpdate) error {
	if update.UpdateType != "" && update.UpdateType != "message_created" {
		return nil
	}
	msg := update.Message
	if msg == nil || strings.TrimSpace(msg.Body.Text) == "" || msg.Recipient.ChatID == 0 {
		return nil
	}
	resp, err := m.bot.Chat(ctx, engine.Request{
		Channel: "max",
		UserID:  strconv.FormatInt(msg.Sender.UserID, 10),
		Text:    msg.Body.Text,
	})
	if err != nil {
		return err
	}
	return m.send(ctx, msg.Recipient.ChatID, resp)
}

func (m *Max) send(ctx context.Context, chatID int64, resp engine.Response) error {
	payload := map[string]any{"text": truncateRunes(RenderText(resp.Text, resp.Options), 4000)}
	_, err := postJSON(ctx, m.client, m.endpoint("/messages")+"&chat_id="+strconv.FormatInt(chatID, 10), payload, nil)
	return err
}
