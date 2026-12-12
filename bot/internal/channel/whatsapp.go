package channel

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"chatbot.local/bot/internal/engine"
	"chatbot.local/bot/internal/logging"
)

// WhatsAppConfig configures the WhatsApp Cloud API adapter.
type WhatsAppConfig struct {
	AccessToken   string
	PhoneNumberID string
	AppSecret     string
	VerifyToken   string
	APIBase       string
	APIVersion    string
}

// WhatsApp verifies webhook signatures and answers only the final message of a
// batched delivery.
type WhatsApp struct {
	cfg    WhatsAppConfig
	bot    Chatter
	client *http.Client
	log    *logging.Logger
	base   string
}

// NewWhatsApp returns nil unless both the access token and phone number id are
// configured.
func NewWhatsApp(cfg WhatsAppConfig, bot Chatter, client *http.Client, log *logging.Logger) *WhatsApp {
	cfg.AccessToken = strings.TrimSpace(cfg.AccessToken)
	cfg.PhoneNumberID = strings.TrimSpace(cfg.PhoneNumberID)
	if cfg.AccessToken == "" || cfg.PhoneNumberID == "" {
		return nil
	}
	if cfg.APIBase == "" {
		cfg.APIBase = "https://graph.facebook.com"
	}
	if cfg.APIVersion == "" {
		cfg.APIVersion = "v20.0"
	}
	if log == nil {
		log = logging.Discard()
	}
	return &WhatsApp{
		cfg:    cfg,
		bot:    bot,
		client: defaultClient(client),
		log:    log,
		base:   strings.TrimRight(cfg.APIBase, "/") + "/" + cfg.APIVersion,
	}
}

// WhatsAppFromEnv builds the adapter from WHATSAPP_* variables.
func WhatsAppFromEnv(env map[string]string, bot Chatter, client *http.Client, log *logging.Logger) *WhatsApp {
	return NewWhatsApp(WhatsAppConfig{
		AccessToken:   lookup(env, "WHATSAPP_ACCESS_TOKEN"),
		PhoneNumberID: lookup(env, "WHATSAPP_PHONE_NUMBER_ID"),
		AppSecret:     lookup(env, "WHATSAPP_APP_SECRET"),
		VerifyToken:   lookup(env, "WHATSAPP_VERIFY_TOKEN"),
		APIBase:       lookup(env, "WHATSAPP_API_BASE"),
		APIVersion:    lookup(env, "WHATSAPP_API_VERSION"),
	}, bot, client, log)
}

func (w *WhatsApp) Name() string { return "whatsapp" }

func (w *WhatsApp) Webhook() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.verify(rw, r)
		case http.MethodPost:
			w.receive(rw, r)
		default:
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// verify answers Meta's subscription handshake.
func (w *WhatsApp) verify(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("hub.mode")
	token := q.Get("hub.verify_token")
	challenge := q.Get("hub.challenge")
	if mode != "subscribe" || w.cfg.VerifyToken == "" ||
		subtle.ConstantTimeCompare([]byte(token), []byte(w.cfg.VerifyToken)) != 1 {
		http.Error(rw, "forbidden", http.StatusForbidden)
		return
	}
	rw.Header().Set("Content-Type", "text/plain")
	_, _ = rw.Write([]byte(challenge))
}

// receive validates X-Hub-Signature-256 over the raw body. A missing app secret
// is a configuration error and is rejected rather than silently accepted.
func (w *WhatsApp) receive(rw http.ResponseWriter, r *http.Request) {
	if w.cfg.AppSecret == "" {
		w.log.Error("whatsapp app secret is not configured")
		http.Error(rw, "not configured", http.StatusInternalServerError)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		http.Error(rw, "bad request", http.StatusBadRequest)
		return
	}
	if !validWhatsAppSignature(body, r.Header.Get("X-Hub-Signature-256"), w.cfg.AppSecret) {
		http.Error(rw, "invalid signature", http.StatusForbidden)
		return
	}
	var payload waPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(rw, "bad request", http.StatusBadRequest)
		return
	}
	if err := w.handle(r.Context(), payload); err != nil {
		w.log.Error("whatsapp update failed", logging.Err(err))
	}
	rw.Header().Set("Content-Type", "text/plain")
	_, _ = rw.Write([]byte("EVENT_RECEIVED"))
}

// Run is a no-op: WhatsApp Cloud delivers events through the webhook.
func (w *WhatsApp) Run(context.Context) error { return nil }

func validWhatsAppSignature(body []byte, header, secret string) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) || secret == "" {
		return false
	}
	want, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(want, mac.Sum(nil))
}

type waPayload struct {
	Object string `json:"object"`
	Entry  []struct {
		Changes []struct {
			Value struct {
				MessagingProduct string `json:"messaging_product"`
				Metadata         struct {
					PhoneNumberID string `json:"phone_number_id"`
				} `json:"metadata"`
				Messages []waMessage `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type waMessage struct {
	From      string `json:"from"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Text      struct {
		Body string `json:"body"`
	} `json:"text"`
	Button *struct {
		Text string `json:"text"`
	} `json:"button"`
	Interactive *struct {
		ButtonReply *struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"button_reply"`
		ListReply *struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"list_reply"`
	} `json:"interactive"`
}

func (m waMessage) text() string {
	switch {
	case strings.TrimSpace(m.Text.Body) != "":
		return m.Text.Body
	case m.Interactive != nil && m.Interactive.ButtonReply != nil:
		return m.Interactive.ButtonReply.ID
	case m.Interactive != nil && m.Interactive.ListReply != nil:
		return m.Interactive.ListReply.ID
	case m.Button != nil:
		return m.Button.Text
	}
	return ""
}

func (w *WhatsApp) handle(ctx context.Context, payload waPayload) error {
	// Meta can batch several messages. The contract is to answer only the final
	// inbound message, so later entries overwrite earlier ones.
	var final *waMessage
	for i := range payload.Entry {
		for j := range payload.Entry[i].Changes {
			messages := payload.Entry[i].Changes[j].Value.Messages
			for k := range messages {
				if strings.TrimSpace(messages[k].text()) != "" {
					final = &messages[k]
				}
			}
		}
	}
	if final == nil {
		return nil
	}
	text := final.text()
	resp, err := w.bot.Chat(ctx, engine.Request{
		Channel: "whatsapp",
		UserID:  final.From,
		Text:    text,
	})
	if err != nil {
		return err
	}
	return w.send(ctx, final.From, resp)
}

func (w *WhatsApp) send(ctx context.Context, to string, resp engine.Response) error {
	payload := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                to,
		"type":              "text",
		"text": map[string]any{
			"body":        truncateRunes(RenderText(resp.Text, resp.Options), 4000),
			"preview_url": false,
		},
	}
	_, err := postJSON(ctx, w.client, w.base+"/"+w.cfg.PhoneNumberID+"/messages", payload, map[string]string{
		"Authorization": "Bearer " + w.cfg.AccessToken,
	})
	return err
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
