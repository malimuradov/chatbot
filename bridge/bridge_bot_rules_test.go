package main

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"chatbot/bridge/internal/dbapi"
	"chatbot/bridge/rules"
)

func mustBotRules(t *testing.T, body string) *rules.BotSet {
	t.Helper()
	set, err := rules.ParseBot([]byte(body))
	if err != nil {
		t.Fatalf("ParseBot: %v", err)
	}
	return set
}

type fakeAdmin struct {
	alerts []AdminAlert
}

func (f *fakeAdmin) Notify(ctx context.Context, alert AdminAlert) error {
	f.alerts = append(f.alerts, alert)
	return nil
}

type fakeReviewGate struct {
	decision ReviewDecision
	err      error
	requests []ReviewRequest
}

func (f *fakeReviewGate) Confirm(ctx context.Context, req ReviewRequest) (ReviewDecision, error) {
	f.requests = append(f.requests, req)
	return f.decision, f.err
}

const hardRuleBody = `{
  "version": 1,
  "globalRules": [
    {"id":"r-forbidden","enabled":true,"severity":"hard","type":"forbidden_phrases",
     "phrases":["запрещено"],"explanation":"Нельзя использовать запрещённую фразу"}
  ]
}`

func TestHardViolationRegeneratesOnceThenBlocksAndAlertsAdmin(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{
		{Text: "Это запрещено делать."},
		{Text: "Всё ещё запрещено по-другому."},
	}}
	b := newTestBridge(bot, chat)
	b.BotRules = mustBotRules(t, hardRuleBody)
	admin := &fakeAdmin{}
	b.Admin = admin

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat-1", "вопрос", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(bot.sent) != 0 {
		t.Fatalf("blocked draft was sent: %+v", bot.sent)
	}
	if len(chat.texts) != 2 {
		t.Fatalf("chat calls = %d, want exactly one regeneration attempt (2 total)", len(chat.texts))
	}
	regenPrompt := chat.texts[1]
	for _, want := range []string{"r-forbidden", "Нельзя использовать запрещённую фразу", "вопрос", "запрещено"} {
		if !strings.Contains(regenPrompt, want) {
			t.Errorf("regeneration prompt missing %q: %q", want, regenPrompt)
		}
	}
	if len(admin.alerts) != 1 {
		t.Fatalf("admin alerts = %d, want 1", len(admin.alerts))
	}
	alert := admin.alerts[0]
	if alert.Kind != "hard_blocked" {
		t.Errorf("alert kind = %q", alert.Kind)
	}
	if len(alert.Violations) != 1 || alert.Violations[0].RuleID != "r-forbidden" || alert.Violations[0].Severity != rules.BotSeverityHard {
		t.Fatalf("alert violations = %+v", alert.Violations)
	}
	if alert.Question != "вопрос" {
		t.Errorf("alert question = %q, want клиентский вопрос", alert.Question)
	}
	if alert.Draft != "Всё ещё запрещено по-другому." {
		t.Errorf("alert draft = %q, want rejected regenerated draft", alert.Draft)
	}
}

func TestHardViolationRegenerationPassesSendsFixedDraft(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{
		{Text: "Это запрещено."},
		{Text: "Чистый исправленный ответ."},
	}}
	b := newTestBridge(bot, chat)
	b.BotRules = mustBotRules(t, hardRuleBody)
	admin := &fakeAdmin{}
	b.Admin = admin

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 901, "chat-1", "вопрос", false)); err != nil {
		t.Fatal(err)
	}
	if len(bot.sent) != 1 || bot.sent[0].text != "Чистый исправленный ответ." {
		t.Fatalf("sent = %+v", bot.sent)
	}
	if len(chat.texts) != 2 {
		t.Fatalf("chat calls = %d, want 2", len(chat.texts))
	}
	if len(admin.alerts) != 0 {
		t.Fatalf("unexpected admin alerts: %+v", admin.alerts)
	}
}

const reviewRuleBody = `{
  "version": 1,
  "globalRules": [
    {"id":"r-escalate","enabled":true,"severity":"review","type":"escalate_keywords",
     "keywords":["оператор"],"explanation":"Ответ с оператором требует подтверждения"}
  ]
}`

func TestReviewViolationNeverAutoSendsWithoutAdminConfirmation(t *testing.T) {
	draft := "Сейчас позову оператора."

	t.Run("no gate fails closed", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: draft}}}
		b := newTestBridge(bot, chat)
		b.BotRules = mustBotRules(t, reviewRuleBody)
		admin := &fakeAdmin{}
		b.Admin = admin
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 910, "chat-1", "вопрос", false)); err != nil {
			t.Fatal(err)
		}
		if len(bot.sent) != 0 {
			t.Fatalf("review draft auto-sent without gate: %+v", bot.sent)
		}
		if len(admin.alerts) != 1 || admin.alerts[0].Kind != "review_required" ||
			len(admin.alerts[0].Violations) != 1 || admin.alerts[0].Violations[0].RuleID != "r-escalate" {
			t.Fatalf("admin alerts = %+v", admin.alerts)
		}
	})

	t.Run("admin denies", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: draft}}}
		b := newTestBridge(bot, chat)
		b.BotRules = mustBotRules(t, reviewRuleBody)
		b.Admin = &fakeAdmin{}
		gate := &fakeReviewGate{decision: ReviewDecision{Approved: false}}
		b.ReviewGate = gate
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 911, "chat-1", "вопрос", false)); err != nil {
			t.Fatal(err)
		}
		if len(bot.sent) != 0 {
			t.Fatalf("denied review draft was sent: %+v", bot.sent)
		}
		if len(gate.requests) != 1 || gate.requests[0].Draft != draft || len(gate.requests[0].Violations) != 1 {
			t.Fatalf("review requests = %+v", gate.requests)
		}
	})

	t.Run("admin approves", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: draft}}}
		b := newTestBridge(bot, chat)
		b.BotRules = mustBotRules(t, reviewRuleBody)
		b.Admin = &fakeAdmin{}
		gate := &fakeReviewGate{decision: ReviewDecision{Approved: true, Approver: "admin"}}
		b.ReviewGate = gate
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 912, "chat-1", "вопрос", false)); err != nil {
			t.Fatal(err)
		}
		if len(bot.sent) != 1 || bot.sent[0].text != draft {
			t.Fatalf("approved draft not sent: %+v", bot.sent)
		}
		if len(gate.requests) != 1 {
			t.Fatalf("review gate calls = %d", len(gate.requests))
		}
	})
}

func TestBotRulesFailClosedOnMissingSetAndCheckError(t *testing.T) {
	t.Run("nil rules set blocks", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "обычный ответ"}}}
		b := newTestBridge(bot, chat)
		b.BotRules = nil
		admin := &fakeAdmin{}
		b.Admin = admin
		err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 920, "chat-1", "привет", false))
		if err == nil {
			t.Fatal("missing bot rules must fail closed with an error")
		}
		if len(bot.sent) != 0 {
			t.Fatalf("draft sent without loaded bot rules: %+v", bot.sent)
		}
		if len(admin.alerts) != 1 || admin.alerts[0].Kind != "rule_error" {
			t.Fatalf("admin alerts = %+v", admin.alerts)
		}
	})

	t.Run("check error blocks", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "плохой \xff\xfe utf8"}}}
		b := newTestBridge(bot, chat)
		b.BotRules = mustBotRules(t, hardRuleBody)
		admin := &fakeAdmin{}
		b.Admin = admin
		if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 921, "chat-1", "привет", false)); err == nil {
			t.Fatal("bot rules check error must block")
		}
		if len(bot.sent) != 0 {
			t.Fatalf("draft sent after check error: %+v", bot.sent)
		}
		if len(admin.alerts) != 1 || admin.alerts[0].Kind != "rule_error" {
			t.Fatalf("admin alerts = %+v", admin.alerts)
		}
	})

	t.Run("rule load failure blocks", func(t *testing.T) {
		if _, err := rules.LoadBot(filepath.Join(t.TempDir(), "missing.json")); err == nil {
			t.Fatal("missing bot rules file must fail to load")
		}
		bad := filepath.Join(t.TempDir(), "bot_rules.json")
		if err := os.WriteFile(bad, []byte(`{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"loud","type":"max_length","maxLength":1,"explanation":"e"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := rules.LoadBot(bad); err == nil {
			t.Fatal("invalid bot rules file must fail to load")
		}
	})
}

func TestPerChatBotRuleMatchesProfileLabel(t *testing.T) {
	body := `{
	  "version": 1,
	  "chatRules": [
	    {"id":"vip-only","match":{"labels":["vip"]},"rules":[
	      {"id":"r-vip","enabled":true,"severity":"hard","type":"forbidden_phrases",
	       "phrases":["запрещено"],"explanation":"VIP-правило"}
	    ]}
	  ]
	}`
	profileSet := mustRules(t, `{"version":1,"profiles":[
		{"id":"default","priority":0},
		{"id":"vip","priority":10,"match":{"dialogIds":["chat-vip"],"channel":"bitrix"}}
	]}`)

	// VIP chat: the rule applies, so the violating draft is regenerated and
	// then blocked when the second draft still violates.
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "запрещено"}, {Text: "запрещено снова"}}}
	b := newTestBridge(bot, chat)
	b.Rules = profileSet
	b.BotRules = mustBotRules(t, body)
	b.Admin = &fakeAdmin{}
	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 930, "chat-vip", "вопрос", false)); err != nil {
		t.Fatal(err)
	}
	if len(chat.texts) != 2 || len(bot.sent) != 0 {
		t.Fatalf("VIP chat: chat=%d sent=%d, want 2/0", len(chat.texts), len(bot.sent))
	}

	// Non-VIP chat: label does not match, draft is sent unchanged.
	bot2 := &fakeBotAPI{}
	chat2 := &fakeChatAPI{replies: []ChatReply{{Text: "запрещено, но не vip"}}}
	b2 := newTestBridge(bot2, chat2)
	b2.Rules = profileSet
	b2.BotRules = mustBotRules(t, body)
	if err := b2.Handle(context.Background(), newTestEvent(2, 42, 7, 931, "chat-other", "вопрос", false)); err != nil {
		t.Fatal(err)
	}
	if len(chat2.texts) != 1 || len(bot2.sent) != 1 {
		t.Fatalf("non-VIP chat: chat=%d sent=%d, want 1/1", len(chat2.texts), len(bot2.sent))
	}
}

type testDBReader struct{}

func (testDBReader) Get(ctx context.Context, path string, query url.Values) (dbapi.Response, error) {
	return dbapi.Response{StatusCode: 200}, nil
}

// autoReplyWithReader is the shape of the auto-reply path: it receives only
// dbapi.Reader. A *dbapi.Writer does not implement dbapi.Reader, so it cannot
// be passed here at compile time.
func autoReplyWithReader(reader dbapi.Reader) dbapi.Reader { return reader }

func TestAutoReplyPathHasNoAccessToWriter(t *testing.T) {
	rt := reflect.TypeOf(Bridge{})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if strings.Contains(f.Type.String(), "Writer") {
			t.Fatalf("Bridge field %s exposes Writer: %s", f.Name, f.Type)
		}
	}
	dbField, ok := rt.FieldByName("DB")
	if !ok {
		t.Fatal("Bridge.DB field is missing")
	}
	readerType := reflect.TypeOf((*dbapi.Reader)(nil)).Elem()
	if dbField.Type != readerType {
		t.Fatalf("Bridge.DB type = %s, want dbapi.Reader", dbField.Type)
	}
	if reflect.TypeOf(&dbapi.Writer{}).Implements(readerType) {
		t.Fatal("*dbapi.Writer unexpectedly implements dbapi.Reader")
	}
	if got := autoReplyWithReader(testDBReader{}); got == nil {
		t.Fatal("reader was not accepted")
	}
}

func TestLoadConfigBotRulesAndDBDefaults(t *testing.T) {
	t.Setenv("VIBE_API_KEY", "k")
	t.Setenv("ADMIN_TOKEN", "test-admin-token-123456")
	t.Setenv("ADMIN_LISTEN_ADDR", "")
	t.Setenv("REPLY_DELAY_S", "")
	t.Setenv("SEND_GAP_S", "")
	t.Setenv("DIALOG_DATA_DIR", "")
	t.Setenv("BOT_RULES_PATH", "")
	t.Setenv("ADMIN_DIALOG_ID", "")
	t.Setenv("DB_MODE", "")
	t.Setenv("DB_API_URL", "")
	t.Setenv("DB_API_KEY", "")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BotRulesPath != "rules/bot_rules.json" {
		t.Fatalf("BotRulesPath = %q", cfg.BotRulesPath)
	}
	if cfg.DB.Mode != dbapi.ModeReadOnly || cfg.DB.Enabled() {
		t.Fatalf("DB defaults = %+v", cfg.DB)
	}
	t.Setenv("DB_API_URL", "http://127.0.0.1:19999")
	t.Setenv("DB_API_KEY", "db-secret-key")
	t.Setenv("DB_MODE", "read_write")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DB.Mode != dbapi.ModeReadWrite || !cfg.DB.Enabled() || cfg.DB.APIKey != "db-secret-key" {
		t.Fatalf("DB config = %+v", cfg.DB)
	}
	t.Setenv("DB_MODE", "sometimes")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("invalid DB_MODE accepted")
	}
}

func TestAdminAlertTextListsViolations(t *testing.T) {
	alert := AdminAlert{
		Kind: "hard_blocked", DialogID: "chat-1", Source: "chatbot",
		Question: "Есть ли фара на BMW X4?",
		Draft:    "Эта деталь запрещено ставить.",
		Err:      "после перегенерации остались нарушения",
		Violations: []rules.Violation{{
			RuleID: "r1", Severity: rules.BotSeverityHard, Type: rules.BotCheckForbiddenPhrases,
			Explanation: "Нельзя", Detail: "найдена фраза",
		}},
	}
	text := formatAdminAlert(alert)
	for _, want := range []string{
		"заблокирован", "chat-1", "[hard]", "r1", "Нельзя", "найдена фраза",
		"Причина: после перегенерации остались нарушения",
		"Вопрос клиента:\nЕсть ли фара на BMW X4?",
		"Черновик бота (не отправлен клиенту):\nЭта деталь запрещено ставить.",
		"Нарушения правил (1):",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("admin text missing %q: %q", want, text)
		}
	}
}

func TestLogAdminNotifierSendsFailedCheckAlertToGroupChat(t *testing.T) {
	bot := &fakeBotAPI{}
	notifier := &LogAdminNotifier{API: bot, BotID: 42, DialogID: "chat9001"}
	alert := AdminAlert{
		Kind: "hard_blocked", DialogID: "chat-client", Channel: "bitrix",
		UserID: "7", Source: "chatbot", Question: "Есть ли фара?",
		Draft: "Это запрещено отправлять.",
		Violations: []rules.Violation{{
			RuleID: "r-forbidden", Severity: rules.BotSeverityHard,
			Type: rules.BotCheckForbiddenPhrases, Explanation: "Нельзя использовать запрещённую фразу",
			Detail: "найдена фраза «запрещено»",
		}},
	}
	if err := notifier.Notify(context.Background(), alert); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(bot.sent) != 1 {
		t.Fatalf("sent = %+v, want one group message", bot.sent)
	}
	msg := bot.sent[0]
	if msg.dialogID != "chat9001" || msg.botID != 42 {
		t.Fatalf("alert destination = %+v, want bot 42 dialog chat9001", msg)
	}
	for _, want := range []string{
		"Черновик заблокирован", "Диалог: chat-client", "Пользователь: 7",
		"Вопрос клиента:\nЕсть ли фара?",
		"Черновик бота (не отправлен клиенту):\nЭто запрещено отправлять.",
		"[hard] r-forbidden", "Нельзя использовать запрещённую фразу", "найдена фраза «запрещено»",
	} {
		if !strings.Contains(msg.text, want) {
			t.Errorf("group alert missing %q:\n%s", want, msg.text)
		}
	}
}
