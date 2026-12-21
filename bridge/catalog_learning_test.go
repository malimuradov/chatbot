package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeCatalog struct {
	result CatalogResult
	err    error
	asked  []string
}

func (f *fakeCatalog) Lookup(ctx context.Context, text string, limit int) (CatalogResult, error) {
	f.asked = append(f.asked, text)
	return f.result, f.err
}

func sampleCatalogResult() CatalogResult {
	return CatalogResult{
		Found: true,
		Exact: true,
		Query: CatalogQuery{Text: "фара на бмв х1", Brand: "BMW", Model: "X1", Parts: []string{"фара"}},
		Items: []CatalogItem{{
			ID:         "116649",
			Name:       "Фара",
			Brand:      "BMW",
			Model:      "X1",
			Year:       "2019-2022",
			Side:       "left",
			Position:   "front",
			Price:      68900,
			PriceLabel: "68 900 ₽",
			Stock:      CatalogWarehouses{Moscow: CatalogStock{Free: 1}},
			Free:       1,
			Available:  true,
		}},
		Total: 1,
	}
}

func newTestLearner(t *testing.T) *Learner {
	t.Helper()
	l, err := NewLearner(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewLearner: %v", err)
	}
	return l
}

func TestHandleUsesCatalogInsteadOfChat(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	cat := &fakeCatalog{result: sampleCatalogResult()}
	b := newTestBridge(bot, chat)
	b.Catalog = cat
	b.Learn = newTestLearner(t)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "есть фара на бмв х1?", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(chat.users) != 0 {
		t.Fatalf("chatbot was called for a catalog answer: %v", chat.texts)
	}
	if len(bot.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(bot.sent))
	}
	out := bot.sent[0].text
	for _, want := range []string{"есть в наличии", "Фара", "68 900 ₽", "Москва: 1 шт.", "116649"} {
		if !strings.Contains(out, want) {
			t.Errorf("answer %q does not contain %q", out, want)
		}
	}
}

func TestHandleFallsBackToChatWhenCatalogHasNoPart(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Здравствуйте! Чем помочь?"}}}
	cat := &fakeCatalog{result: CatalogResult{Found: false, Reason: "no_part"}}
	b := newTestBridge(bot, chat)
	b.Catalog = cat
	b.Learn = newTestLearner(t)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "привет", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(chat.users) != 1 {
		t.Fatalf("chatbot calls = %v, want 1", chat.users)
	}
	if len(bot.sent) != 1 || bot.sent[0].text != "Здравствуйте! Чем помочь?" {
		t.Fatalf("sent = %+v", bot.sent)
	}
}

func TestHandleUsesHistoryBeforeChat(t *testing.T) {
	dir := t.TempDir()
	learner, err := NewLearner(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	learner.Record(Turn{
		Text:   "как оформить возврат",
		Reply:  "Возврат оформляется по номеру заказа.",
		Source: "history",
	})

	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	cat := &fakeCatalog{result: CatalogResult{Found: false, Reason: "no_match"}}
	b := newTestBridge(bot, chat)
	b.Catalog = cat
	b.Learn = learner

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "как оформить возврат?", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(chat.users) != 0 {
		t.Fatalf("chatbot should not be asked a learned question: %v", chat.texts)
	}
	if len(bot.sent) != 1 || !strings.Contains(bot.sent[0].text, "номеру заказа") {
		t.Fatalf("sent = %+v", bot.sent)
	}
}

func TestTypedNilCatalogFallsBackWithoutPanic(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Здравствуйте! Чем помочь?"}}}
	b := newTestBridge(bot, chat)
	var catalog *CatalogClient
	// A typed nil assigned to the interface used to pass b.Catalog != nil and
	// panic when Lookup dereferenced the missing client (CATALOG_URL=off).
	b.Catalog = catalog
	b.Learn = newTestLearner(t)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "привет", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(chat.users) != 1 {
		t.Fatalf("chatbot calls = %v, want 1", chat.users)
	}
	if len(bot.sent) != 1 || bot.sent[0].text != "Здравствуйте! Чем помочь?" {
		t.Fatalf("sent = %+v", bot.sent)
	}
}

func TestLearnerWritesTurnAndCandidates(t *testing.T) {
	dir := t.TempDir()
	l, err := NewLearner(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	l.Record(Turn{Text: "фара", Reply: "есть", Source: "catalog"})
	l.RecordCandidates("7", "коврики в салон", []CatalogTerm{
		{Term: "коврики", Canonical: "Коврик багажника", Known: false},
		{Term: "фара", Canonical: "Фара", Known: true},
	})

	turns, err := os.ReadFile(filepath.Join(dir, turnsFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(turns), `"source":"catalog"`) {
		t.Fatalf("turn log = %s", turns)
	}
	cands, err := os.ReadFile(filepath.Join(dir, candidatesFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(cands), "\n") != 1 {
		t.Fatalf("known terms must not be recorded: %s", cands)
	}
	if !strings.Contains(string(cands), "Коврик багажника") {
		t.Fatalf("candidate = %s", cands)
	}
}

func TestLearnerRecallNeedsCloseQuestion(t *testing.T) {
	l := newTestLearner(t)
	l.Record(Turn{Text: "как оформить возврат", Reply: "по номеру заказа", Source: "history"})
	if _, ok := l.Recall("как оформить возврат?"); !ok {
		t.Fatal("expected a close question to be recalled")
	}
	if _, ok := l.Recall("где мой заказ"); ok {
		t.Fatal("unrelated question must not be recalled")
	}
}

func TestImportHistorySupportsPairsAndTurns(t *testing.T) {
	l := newTestLearner(t)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	const body = `{"question":"есть ли доставка","answer":"Да, по Москве 1 день","dialog_id":"1"}
{"role":"user","text":"можно вернуть деталь","dialog_id":"2"}
{"role":"assistant","text":"Да, в течение 14 дней","dialog_id":"2"}
{"text":"без ответа","dialog_id":"3"}
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := ImportHistory(l, path)
	if err != nil {
		t.Fatalf("ImportHistory: %v", err)
	}
	if n != 2 {
		t.Fatalf("imported %d pairs, want 2", n)
	}
	if _, ok := l.Recall("есть ли доставка?"); !ok {
		t.Fatal("pair import was not indexed")
	}
	if _, ok := l.Recall("можно вернуть деталь?"); !ok {
		t.Fatal("turn import was not indexed")
	}
}

func TestRenderCatalogAnswerUnavailableAndInexact(t *testing.T) {
	res := CatalogResult{
		Found: true,
		Exact: false,
		Query: CatalogQuery{Year: 2019},
		Items: []CatalogItem{{
			ID:         "1",
			Name:       "Накладка передней панели",
			PriceLabel: "цена по запросу",
			Stock:      CatalogWarehouses{Moscow: CatalogStock{Expected: 2}},
			Expected:   2,
		}},
		Total:   1,
		Relaxed: []string{"year"},
	}
	out := renderCatalogAnswer(res)
	for _, want := range []string{"Точной позиции", "по 2019 году", "под заказ 2 шт."} {
		if !strings.Contains(out, want) {
			t.Errorf("answer %q does not contain %q", out, want)
		}
	}
}

func TestCatalogAnswerEmptyWhenNotFound(t *testing.T) {
	if out := renderCatalogAnswer(CatalogResult{Found: false}); out != "" {
		t.Fatalf("out = %q, want empty so the chatbot answers", out)
	}
	if out := renderCatalogAnswer(CatalogResult{Found: false, Near: []string{"Фара", "Фонарь"}}); !strings.Contains(out, "Фонарь") {
		t.Fatalf("near names were not offered: %q", out)
	}
}

func TestLearnerRecordIgnoresEmptyReply(t *testing.T) {
	l := newTestLearner(t)
	l.Record(Turn{Text: "x"})
	turns, err := os.ReadFile(filepath.Join(l.dir, turnsFile))
	if err == nil && len(turns) != 0 {
		t.Fatalf("empty reply was logged: %s", turns)
	}
}

func TestLearnerRecallIgnoresSingleWord(t *testing.T) {
	l := newTestLearner(t)
	l.Record(Turn{Text: "доставка", Reply: "курьером", Source: "history"})
	if _, ok := l.Recall("доставка"); ok {
		t.Fatal("a single-word question is too ambiguous to recall")
	}
}

func TestTurnTimeDefaults(t *testing.T) {
	l := newTestLearner(t)
	l.Record(Turn{Text: "вопрос", Reply: "ответ", Source: "chatbot"})
	turns, err := os.ReadFile(filepath.Join(l.dir, turnsFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(turns), `"time":"0001-01-01`) {
		t.Fatalf("turn time was not stamped: %s", turns)
	}
	if !strings.Contains(string(turns), time.Now().UTC().Format("2006-01-02")) {
		t.Fatalf("turn time is not today: %s", turns)
	}
}
