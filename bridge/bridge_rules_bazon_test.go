package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"chatbot/bazon"
	"chatbot/bridge/rules"
)

const bridgeTestToken = "bridge-secret-token-abcdef123456"

type bazonHit struct {
	Path   string
	Auth   string
	Body   map[string]any
	Method string
	Query  string
}

type bazonMock struct {
	srv     *httptest.Server
	mu      sync.Mutex
	hits    []bazonHit
	handler func(w http.ResponseWriter, body map[string]any)
}

func newBazonMock(t *testing.T, h func(w http.ResponseWriter, body map[string]any)) *bazonMock {
	t.Helper()
	m := &bazonMock{handler: h}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		m.hits = append(m.hits, bazonHit{
			Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body,
			Method: r.Method, Query: r.URL.RawQuery,
		})
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		m.handler(w, body)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *bazonMock) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.hits)
}

func (m *bazonMock) last() bazonHit {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.hits) == 0 {
		return bazonHit{}
	}
	return m.hits[len(m.hits)-1]
}

func newBridgeBazonClient(t *testing.T, srv *httptest.Server, cfg bazon.Config, logger bazon.Logger) *bazon.Client {
	t.Helper()
	if cfg.Token == "" {
		cfg.Token = bridgeTestToken
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = 3 * time.Second
	}
	c, err := bazon.NewClientForTest(cfg, srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c.SetLogger(logger)
	return c
}

func mustRules(t *testing.T, body string) *rules.Set {
	t.Helper()
	set, err := rules.Parse([]byte(body))
	if err != nil {
		t.Fatalf("rules.Parse: %v", err)
	}
	return set
}

func TestBundledRulesFileLoads(t *testing.T) {
	set, err := rules.Load("rules/rules.json")
	if err != nil {
		t.Fatalf("Load rules/rules.json: %v", err)
	}
	if set.Len() < 1 {
		t.Fatal("no profiles loaded")
	}
	if _, err := rules.Load("rules/does-not-exist.json"); err == nil {
		t.Fatal("missing rules file must fail")
	}
}

func TestRulesPreambleAddedOnlyToChatText(t *testing.T) {
	set := mustRules(t, `{"version":1,"profiles":[{"id":"default","instructions":"СИСТЕМНАЯ ПРЕАМБУЛА","requiredDisclaimer":"Дисклеймер.","maxAnswerChars":500}]}`)
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Ответ."}}}
	b := newTestBridge(bot, chat)
	b.Rules = set

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 101, "chat-x", "есть ли фара?", false)); err != nil {
		t.Fatal(err)
	}
	if len(chat.texts) != 1 {
		t.Fatalf("chat calls = %d", len(chat.texts))
	}
	if !strings.HasPrefix(chat.texts[0], "СИСТЕМНАЯ ПРЕАМБУЛА\n\nесть ли фара?") {
		t.Fatalf("chat text = %q", chat.texts[0])
	}
	if len(bot.sent) != 1 || bot.sent[0].text != "Ответ.\n\nДисклеймер." {
		t.Fatalf("sent = %+v", bot.sent)
	}
}

func TestRulesPostReplyRefusalDisclaimerTrimAndOptions(t *testing.T) {
	set := mustRules(t, `{"version":1,"refusal":"Безопасный отказ.","profiles":[
		{"id":"default","instructions":"INST","denyTopics":["политик"],"forbiddenPhrases":["запрещено"],"requiredDisclaimer":"Дисклеймер.","maxAnswerChars":32}
	]}`)

	t.Run("deny topic in question", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Ответ про политику.", Options: []ChatOption{{Index: 1, Label: "Вариант"}}}}}
		b := newTestBridge(bot, chat)
		b.Rules = set
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 201, "chat-x", "расскажи про политику", false)); err != nil {
			t.Fatal(err)
		}
		if bot.sent[0].text != "Безопасный отказ." {
			t.Fatalf("reply = %q", bot.sent[0].text)
		}
	})

	t.Run("forbidden phrase in reply drops options", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Это запрещено говорить.", Options: []ChatOption{{Index: 1, Label: "Вариант"}}}}}
		b := newTestBridge(bot, chat)
		b.Rules = set
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 202, "chat-x", "привет", false)); err != nil {
			t.Fatal(err)
		}
		if bot.sent[0].text != "Безопасный отказ." {
			t.Fatalf("reply = %q", bot.sent[0].text)
		}
	})

	t.Run("disclaimer and options preserved", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Коротко.", Options: []ChatOption{{Index: 1, Label: "Windows"}, {Index: 2, Label: "Linux"}}}}}
		b := newTestBridge(bot, chat)
		b.Rules = set
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 203, "chat-x", "привет", false)); err != nil {
			t.Fatal(err)
		}
		want := "Коротко.\n\nДисклеймер.\n\n1. Windows\n2. Linux"
		if bot.sent[0].text != want {
			t.Fatalf("reply = %q, want %q", bot.sent[0].text, want)
		}
	})

	t.Run("trim at sentence before options", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Первое предложение. Второе очень длинное предложение, которое не влезает.", Options: []ChatOption{{Index: 1, Label: "Выбор"}}}}}
		b := newTestBridge(bot, chat)
		b.Rules = mustRules(t, `{"version":1,"profiles":[{"id":"default","maxAnswerChars":30}]}`)
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 204, "chat-x", "привет", false)); err != nil {
			t.Fatal(err)
		}
		got := bot.sent[0].text
		if !strings.HasPrefix(got, "Первое предложение.") || strings.Contains(got, "Второе") {
			t.Fatalf("text not trimmed at sentence: %q", got)
		}
		if !strings.HasSuffix(got, "\n\n1. Выбор") {
			t.Fatalf("options lost after trim: %q", got)
		}
	})
}

const writeRulesBody = `{"version":1,"profiles":[
	{"id":"default","instructions":"INST","maxAnswerChars":700,"dbWriteAllowed":false,"allowPII":false},
	{"id":"writes","priority":10,"match":{"dialogIds":["chat-1"],"channel":"bitrix"},"dbWriteAllowed":true,"allowPII":true}
]}`

func TestBazonReadFlowBuildsContextAndSkipsCatalogAndChatbotHistory(t *testing.T) {
	m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
		_, _ = io.WriteString(w, `{"users":[{"id":1,"name":"Фара","phone":"+7 999 123-45-67","email":"secret@example.com","password":"pw"}]}`)
	})
	var logs bytes.Buffer
	c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly}, log.New(&logs, "", 0))
	svc := bazon.NewService(c, log.New(&logs, "", 0))
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "По данным Bazon: Фара, id 1."}}}
	b := newTestBridge(bot, chat)
	b.Bazon = svc
	b.Catalog = failingCatalog{t: t}
	b.Learn = mustLearner(t)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 301, "chat-1", "покажи список пользователей", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 1 || !strings.HasSuffix(m.last().Path, "/getUsers") || m.last().Method != http.MethodGet {
		t.Fatalf("bazon calls = %d last=%+v", m.count(), m.last())
	}
	if m.last().Query != "" {
		t.Fatalf("getUsers must be called without query params, got %q", m.last().Query)
	}
	if len(chat.texts) != 1 {
		t.Fatalf("chat calls = %d, want 1", len(chat.texts))
	}
	sentToChat := chat.texts[0]
	if !strings.Contains(sentToChat, "Данные из Bazon") || !strings.Contains(sentToChat, "Фара") {
		t.Fatalf("context missing from chat text: %q", sentToChat)
	}
	for _, leaked := range []string{"123-45-67", "secret@example.com", "pw"} {
		if strings.Contains(sentToChat, leaked) {
			t.Fatalf("chat text leaked %q: %q", leaked, sentToChat)
		}
	}
	if len(bot.sent) != 1 || !strings.Contains(bot.sent[0].text, "Фара") || strings.Contains(bot.sent[0].text, "[скрыто]") {
		t.Fatalf("sent = %+v", bot.sent)
	}
	if strings.Contains(bot.sent[0].text, "123-45-67") || strings.Contains(bot.sent[0].text, "secret@example.com") {
		t.Fatalf("reply leaked PII: %q", bot.sent[0].text)
	}
	allLogs := logs.String()
	for _, secret := range []string{bridgeTestToken, "123-45-67", "secret@example.com"} {
		if strings.Contains(allLogs, secret) {
			t.Errorf("logs leaked %q: %q", secret, allLogs)
		}
	}
	if !strings.Contains(allLogs, "method=getUsers") {
		t.Errorf("bazon call was not logged with allowed fields: %q", allLogs)
	}
}

// failingCatalog fails the test if the catalog is consulted for a Bazon data
// question.
type failingCatalog struct{ t *testing.T }

func (f failingCatalog) Lookup(ctx context.Context, text string, limit int) (CatalogResult, error) {
	f.t.Errorf("catalog was called for a Bazon data question")
	return CatalogResult{}, errors.New("unexpected catalog call")
}

func mustLearner(t *testing.T) *Learner {
	t.Helper()
	l, err := NewLearner(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestBazonBridgeReadonlyBlocksWrites(t *testing.T) {
	m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	var logs bytes.Buffer
	c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: true}, log.New(&logs, "", 0))
	svc := bazon.NewService(c, log.New(&logs, "", 0))
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	b := newTestBridge(bot, chat)
	b.Rules = mustRules(t, writeRulesBody)
	b.Bazon = svc

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 401, "chat-1", "создай приход 5", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 0 {
		t.Fatalf("readonly write reached Bazon: %d", m.count())
	}
	if len(chat.texts) != 0 {
		t.Fatalf("write denial went to chatbot: %v", chat.texts)
	}
	if len(bot.sent) != 1 || !strings.Contains(bot.sent[0].text, "только чтения") {
		t.Fatalf("sent = %+v", bot.sent)
	}
}

func TestBazonBridgeWriteBlockedByProfileAndHowToQuestion(t *testing.T) {
	m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	// readwrite + allowlisted, but the custom default rules deny dbWrite for
	// dialog chat-2.
	cfg := bazon.Config{Mode: bazon.ModeReadWrite, WriteChats: map[string]struct{}{"chat-2": {}}}
	c := newBridgeBazonClient(t, m.srv, cfg, nil)
	svc := bazon.NewService(c, nil)
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Чтобы создать приход, откройте раздел Приходы."}}}
	b := newTestBridge(bot, chat)
	b.Rules = mustRules(t, `{"version":1,"profiles":[{"id":"default","instructions":"INST","maxAnswerChars":500}]}`)
	b.Bazon = svc

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 501, "chat-2", "создай приход 5", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 0 || len(chat.texts) != 0 {
		t.Fatalf("profile-denied write reached network/chat: hits=%d chat=%d", m.count(), len(chat.texts))
	}
	if !strings.Contains(bot.sent[0].text, "dbWriteAllowed") {
		t.Fatalf("reply = %q", bot.sent[0].text)
	}

	// A how-to question is not an explicit write request and goes to chat.
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 502, "chat-2", "как создать приход?", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 0 || len(chat.texts) != 1 {
		t.Fatalf("how-to question mishandled: hits=%d chat=%d", m.count(), len(chat.texts))
	}
	if !strings.Contains(bot.sent[len(bot.sent)-1].text, "раздел Приходы") {
		t.Fatalf("chatbot answer missing: %+v", bot.sent)
	}
}

func TestBazonBridgeSetProductsDryRunThenConfirm(t *testing.T) {
	m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
		if dry, _ := body["dry_run"].(bool); dry {
			_, _ = io.WriteString(w, `{"matched_count":7,"updated_count":0}`)
			return
		}
		_, _ = io.WriteString(w, `{"matched_count":7,"updated_count":2}`)
	})
	cfg := bazon.Config{Mode: bazon.ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}
	c := newBridgeBazonClient(t, m.srv, cfg, nil)
	svc := bazon.NewService(c, nil)
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	b := newTestBridge(bot, chat)
	b.Rules = mustRules(t, writeRulesBody)
	b.Bazon = svc

	msg := `загрузи товары: {"ids":[1,2],"fields":[{"field":"name","action":"set","value":"Фара"}]}`
	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 601, "chat-1", msg, false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 1 || m.last().Body["dry_run"] != true || !strings.HasSuffix(m.last().Path, "/setProducts") || m.last().Method != http.MethodPost {
		t.Fatalf("dryrun call: hits=%d last=%+v", m.count(), m.last())
	}
	reply := bot.sent[0].text
	if !strings.Contains(reply, "matched_count=7") {
		t.Fatalf("dryrun reply = %q", reply)
	}
	code := regexp.MustCompile(`подтверждаю (\d{6})`).FindStringSubmatch(reply)
	if len(code) != 2 {
		t.Fatalf("no confirmation code in %q", reply)
	}
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 602, "chat-1", "подтверждаю "+code[1], false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 2 || m.last().Body["dry_run"] != false {
		t.Fatalf("real call: hits=%d last=%+v", m.count(), m.last())
	}
	if !strings.Contains(bot.sent[1].text, "Выполнено: setProducts") {
		t.Fatalf("confirm reply = %q", bot.sent[1].text)
	}
	if len(chat.texts) != 0 {
		t.Fatalf("write flow called chatbot: %v", chat.texts)
	}
}

func TestBazonBridgeCriticalNeedsCodeAndCriticalSwitch(t *testing.T) {
	m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
		_, _ = io.WriteString(w, `{"document":{"id":5,"number":"С-1","state":"paid","sum":1000}}`)
	})
	// Critical switch off: denied before any pending code.
	cfg := bazon.Config{Mode: bazon.ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}, CriticalEnabled: false}
	c := newBridgeBazonClient(t, m.srv, cfg, nil)
	svc := bazon.NewService(c, nil)
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	b := newTestBridge(bot, chat)
	b.Rules = mustRules(t, writeRulesBody)
	b.Bazon = svc
	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 701, "chat-1", "оплати продажу 5 на сумму 1000", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 0 || !strings.Contains(bot.sent[0].text, "BAZON_CRITICAL_ENABLED") {
		t.Fatalf("critical-disabled: hits=%d reply=%q", m.count(), bot.sent[0].text)
	}

	// Critical switch on: prompt first (no call), then confirm.
	cfg.CriticalEnabled = true
	c = newBridgeBazonClient(t, m.srv, cfg, nil)
	b.Bazon = bazon.NewService(c, nil)
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 702, "chat-1", "оплати продажу 5 на сумму 1000", false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 0 {
		t.Fatalf("critical executed before confirmation: %d", m.count())
	}
	reply := bot.sent[len(bot.sent)-1].text
	for _, want := range []string{"salePay", "document_id=5", "1000", "подтверждаю "} {
		if !strings.Contains(reply, want) {
			t.Fatalf("critical prompt %q missing %q", reply, want)
		}
	}
	code := regexp.MustCompile(`подтверждаю (\d{6})`).FindStringSubmatch(reply)
	if len(code) != 2 {
		t.Fatalf("no code in %q", reply)
	}
	if err := b.Handle(context.Background(), newTestEvent(3, 42, 7, 703, "chat-1", "подтверждаю "+code[1], false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 1 || !strings.HasSuffix(m.last().Path, "/salePay") || m.last().Method != http.MethodPost ||
		m.last().Body["document_id"] != float64(5) || m.last().Body["sum"] != float64(1000) {
		t.Fatalf("confirmed critical call missing: hits=%d last=%+v", m.count(), m.last())
	}
	if !strings.Contains(bot.sent[len(bot.sent)-1].text, "Выполнено: salePay") {
		t.Fatalf("confirm reply = %q", bot.sent[len(bot.sent)-1].text)
	}
	// Reusing the one-time code makes no further call.
	if err := b.Handle(context.Background(), newTestEvent(4, 42, 7, 704, "chat-1", "подтверждаю "+code[1], false)); err != nil {
		t.Fatal(err)
	}
	if m.count() != 1 {
		t.Fatalf("code reused: hits=%d", m.count())
	}
}

func TestBazonClientOfflineCases(t *testing.T) {
	t.Run("unknown method rejected", func(t *testing.T) {
		m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) { _, _ = io.WriteString(w, `{}`) })
		c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
		if _, err := c.Call(context.Background(), bazon.Session{DialogID: "d"}, "notARealMethod", nil); !errors.Is(err, bazon.ErrUnknownMethod) {
			t.Fatalf("err = %v", err)
		}
		if m.count() != 0 {
			t.Fatal("unknown method reached network")
		}
	})

	t.Run("write gates", func(t *testing.T) {
		m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) { _, _ = io.WriteString(w, `{}`) })
		sess := bazon.Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true}
		c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadWrite}, nil)
		if _, err := c.Call(context.Background(), sess, "incomeCreate", map[string]any{}); !errors.Is(err, bazon.ErrChatNotAllowed) {
			t.Fatalf("no allowlist err = %v", err)
		}
		c = newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}, nil)
		sess.DBWriteAllowed = false
		if _, err := c.Call(context.Background(), sess, "incomeCreate", map[string]any{}); !errors.Is(err, bazon.ErrProfileWriteDenied) {
			t.Fatalf("no profile err = %v", err)
		}
		sess.DBWriteAllowed = true
		sess.UserText = "как создать приход?"
		if _, err := c.Call(context.Background(), sess, "incomeCreate", map[string]any{}); !errors.Is(err, bazon.ErrNoExplicitRequest) {
			t.Fatalf("no explicit request err = %v", err)
		}
		if m.count() != 0 {
			t.Fatal("blocked writes reached network")
		}
	})

	t.Run("batch with POST rejected", func(t *testing.T) {
		m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) { _, _ = io.WriteString(w, `{}`) })
		c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
		_, err := c.Call(context.Background(), bazon.Session{DialogID: "d"}, "batch", map[string]any{
			"request": []any{map[string]any{"method": "getProducts", "httpMethod": "POST"}},
		})
		if !errors.Is(err, bazon.ErrInvalidBatch) {
			t.Fatalf("err = %v", err)
		}
		if m.count() != 0 {
			t.Fatal("invalid batch reached network")
		}
		if _, err := c.Call(context.Background(), bazon.Session{DialogID: "d"}, "batch", map[string]any{
			"request": []any{map[string]any{"method": "getProducts", "params": map[string]any{"limit": 3}}},
		}); err != nil {
			t.Fatalf("valid batch failed: %v", err)
		}
		last := m.last()
		if last.Method != http.MethodPost || !strings.HasSuffix(last.Path, "/batch") {
			t.Fatalf("batch hit = %+v", last)
		}
		if reqs, ok := last.Body["request"].([]any); !ok || len(reqs) != 1 {
			t.Fatalf("batch body = %v", last.Body)
		}
	})

	t.Run("HTTP 401 409 413 422 handled", func(t *testing.T) {
		for _, status := range []int{401, 409, 413, 422} {
			status := status
			m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"message":"failure for ivan@example.com"}`)
			})
			var logs bytes.Buffer
			c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly}, log.New(&logs, "", 0))
			// Use a write for 409 so the client does not retry; all statuses
			// map to a typed APIError with a safe Russian message.
			cfg := bazon.Config{Mode: bazon.ModeReadWrite, WriteChats: map[string]struct{}{"chat-1": {}}}
			if status == 401 || status == 413 || status == 422 {
				_, err := c.Read(context.Background(), bazon.Session{DialogID: "d", AllowPII: true}, "getProducts", nil)
				var ae *bazon.APIError
				if !errors.As(err, &ae) || ae.StatusCode != status {
					t.Fatalf("status %d: err = %v", status, err)
				}
				if !strings.Contains(ae.PublicMessage(), "ivan@example.com") && strings.Contains(ae.PublicMessage(), "ivan") {
					t.Fatalf("status %d leaked raw PII: %q", status, ae.PublicMessage())
				}
				if strings.Contains(ae.PublicMessage(), "ivan@example.com") || strings.Contains(ae.PublicMessage(), bridgeTestToken) {
					t.Fatalf("status %d leaked PII/token: %q", status, ae.PublicMessage())
				}
			} else {
				c2 := newBridgeBazonClient(t, m.srv, cfg, nil)
				_, err := c2.Call(context.Background(), bazon.Session{DialogID: "chat-1", UserText: "создай приход 5", DBWriteAllowed: true}, "incomeCreate", map[string]any{})
				var ae *bazon.APIError
				if !errors.As(err, &ae) || ae.StatusCode != 409 {
					t.Fatalf("status 409: err = %v", err)
				}
				if !strings.Contains(err.Error(), "409") {
					t.Fatalf("409 message = %q", err.Error())
				}
			}
			if strings.Contains(logs.String(), bridgeTestToken) || strings.Contains(logs.String(), "ivan@example.com") {
				t.Fatalf("status %d logs leaked secrets: %q", status, logs.String())
			}
		}
	})

	t.Run("token and PII never logged", func(t *testing.T) {
		var logs bytes.Buffer
		m := newBazonMock(t, func(w http.ResponseWriter, body map[string]any) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"rejected token `+bridgeTestToken+` phone +7 999 123-45-67"}`)
		})
		c := newBridgeBazonClient(t, m.srv, bazon.Config{Mode: bazon.ModeReadOnly}, log.New(&logs, "", 0))
		_, err := c.Read(context.Background(), bazon.Session{DialogID: "d"}, "getProducts", nil)
		if err == nil {
			t.Fatal("expected 401 error")
		}
		out := logs.String()
		for _, want := range []string{"method=getProducts", "level=read", "status=401", "duration_ms="} {
			if !strings.Contains(out, want) {
				t.Errorf("log missing %q: %q", want, out)
			}
		}
		for _, secret := range []string{bridgeTestToken, "123-45-67", "Bearer", "Authorization"} {
			if strings.Contains(out, secret) {
				t.Errorf("log leaked %q: %q", secret, out)
			}
		}
	})
}

func TestLoadConfigRulesAndBazonDefaults(t *testing.T) {
	t.Setenv("VIBE_API_KEY", "k")
	t.Setenv("ADMIN_TOKEN", "test-admin-token-123456")
	t.Setenv("ADMIN_LISTEN_ADDR", "")
	t.Setenv("RULES_PATH", "")
	t.Setenv("BAZON_TOKEN", "")
	t.Setenv("BAZON_BASE_URL", "")
	t.Setenv("BAZON_MODE", "")
	t.Setenv("BAZON_WRITE_CHATS", "")
	t.Setenv("BAZON_CRITICAL_ENABLED", "")
	t.Setenv("BAZON_CONTEXT_RECORDS", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RulesPath != "rules/rules.json" {
		t.Fatalf("RulesPath = %q", cfg.RulesPath)
	}
	if cfg.Bazon.Enabled() || cfg.Bazon.Mode != bazon.ModeReadOnly || cfg.Bazon.CriticalEnabled {
		t.Fatalf("bazon defaults = %+v", cfg.Bazon)
	}

	t.Setenv("BAZON_TOKEN", "secret-token")
	t.Setenv("BAZON_BASE_URL", "")
	if _, err := LoadConfig(); err == nil || !strings.Contains(err.Error(), "BAZON_BASE_URL") {
		t.Fatalf("enabled Bazon without BAZON_BASE_URL err = %v, want clear BAZON_BASE_URL error", err)
	}
	t.Setenv("BAZON_BASE_URL", bazon.DefaultBaseURL)
	t.Setenv("BAZON_MODE", "readwrite")
	t.Setenv("BAZON_WRITE_CHATS", "chat-1, chat-2")
	t.Setenv("BAZON_CRITICAL_ENABLED", "true")
	t.Setenv("BAZON_CONTEXT_RECORDS", "8")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Bazon.Enabled() || cfg.Bazon.BaseURL != bazon.DefaultBaseURL || cfg.Bazon.Mode != bazon.ModeReadWrite || !cfg.Bazon.CriticalEnabled ||
		cfg.Bazon.MaxContextRecords != 8 || len(cfg.Bazon.WriteChats) != 2 {
		t.Fatalf("bazon config = %+v", cfg.Bazon)
	}

	t.Setenv("BAZON_MODE", "sometimes")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid BAZON_MODE accepted")
	}

	t.Setenv("BAZON_MODE", "readonly")
	t.Setenv("VIBE_BOT_TYPE", "openline")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BotType != "openline" {
		t.Fatalf("BotType = %q, want openline", cfg.BotType)
	}
	t.Setenv("VIBE_BOT_TYPE", "unknown")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid VIBE_BOT_TYPE accepted")
	}
}
