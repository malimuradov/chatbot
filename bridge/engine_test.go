package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"chatbot/bridge/internal/dbapi"
	"chatbot/bridge/rules"
)

type engineClock struct {
	mu sync.Mutex
	t  time.Time
}

func newEngineClock() *engineClock {
	return &engineClock{t: time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)}
}

func (c *engineClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *engineClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type engineBot struct {
	mu      sync.Mutex
	sent    []sentMessage
	sendErr error
}

func (b *engineBot) Poll(ctx context.Context, botID, offset int64) (PollResult, error) {
	return PollResult{}, nil
}

func (b *engineBot) SendMessage(ctx context.Context, botID int64, dialogID, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sendErr != nil {
		return b.sendErr
	}
	b.sent = append(b.sent, sentMessage{botID: botID, dialogID: dialogID, text: text})
	return nil
}

func (b *engineBot) Sent() []sentMessage {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]sentMessage(nil), b.sent...)
}

type engineChat struct {
	mu    sync.Mutex
	users []string
	texts []string
	fn    func(ctx context.Context, userID, text string) (ChatReply, error)
}

func (c *engineChat) Chat(ctx context.Context, userID, text string) (ChatReply, error) {
	if err := ctx.Err(); err != nil {
		return ChatReply{}, err
	}
	c.mu.Lock()
	c.users = append(c.users, userID)
	c.texts = append(c.texts, text)
	fn := c.fn
	c.mu.Unlock()
	if fn != nil {
		return fn(ctx, userID, text)
	}
	return ChatReply{Text: "Ответ: " + text}, nil
}

func (c *engineChat) Texts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.texts...)
}

type engineHarness struct {
	t      *testing.T
	dir    string
	clock  *engineClock
	bot    *engineBot
	chat   *engineChat
	bridge *Bridge
	engine *Engine
	hub    *Hub
}

type harnessOpts struct {
	delay      time.Duration
	gap        time.Duration
	maxParts   int
	photoBatch int
	botRules   *rules.BotSet
	chatFn     func(ctx context.Context, userID, text string) (ChatReply, error)
	dbCtx      DBContextProvider
	eventDbg   bool
}

func newEngineHarness(t *testing.T, opts harnessOpts) *engineHarness {
	t.Helper()
	if opts.delay == 0 {
		opts.delay = 15 * time.Second
	}
	if opts.gap == 0 {
		opts.gap = 2 * time.Second
	}
	if opts.maxParts == 0 {
		opts.maxParts = 5
	}
	dir := t.TempDir()
	clock := newEngineClock()
	bot := &engineBot{}
	chat := &engineChat{fn: opts.chatFn}
	logger := log.New(io.Discard, "", 0)
	bridge := &Bridge{BotID: 42, API: bot, Chat: chat, BotRules: testEmptyBotRules, Seen: newDeduper(time.Hour, 100), Log: logger}
	if opts.botRules != nil {
		bridge.BotRules = opts.botRules
	}
	h := NewHub(NewMasker("super-secret-token-value"), logger, 100)
	e, err := NewEngine(EngineConfig{
		DefaultDelay: opts.delay, SendGap: opts.gap, MaxParts: opts.maxParts,
		PhotoBatchSize: opts.photoBatch,
		DataDir:        dir, TickInterval: 5 * time.Millisecond, EventDebug: opts.eventDbg,
	}, EngineDeps{Bridge: bridge, DBContext: opts.dbCtx, Hub: h, Clock: clock, Log: logger, Masker: h.Masker})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	bridge.Engine = e
	t.Cleanup(func() { e.Close() })
	return &engineHarness{t: t, dir: dir, clock: clock, bot: bot, chat: chat, bridge: bridge, engine: e, hub: h}
}

func (h *engineHarness) event(id, msgID int64, dialogID, text string) Event {
	return newTestEvent(id, 42, 1, msgID, dialogID, text, false)
}

func (h *engineHarness) handle(ev Event) {
	h.t.Helper()
	if err := h.engine.HandleEvent(context.Background(), ev); err != nil {
		h.t.Fatalf("HandleEvent: %v", err)
	}
}

func (h *engineHarness) tick() {
	h.engine.Tick(context.Background())
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (h *engineHarness) dialog(dialogID string) (DialogView, bool) {
	return h.engine.DialogSnapshot(dialogID)
}

func (h *engineHarness) waitDraft(dialogID string, gen int64, parts int) DialogView {
	h.t.Helper()
	var got DialogView
	waitFor(h.t, fmt.Sprintf("draft gen=%d parts=%d", gen, parts), func() bool {
		d, ok := h.dialog(dialogID)
		if !ok || d.Draft == nil {
			return false
		}
		if d.Generation < gen || len(d.Draft.Parts) != parts {
			return false
		}
		if d.State != StateReady && d.State != StateHeld {
			return false
		}
		got = d
		return true
	})
	return got
}

func TestSplitCombinedQuestions(t *testing.T) {
	msgs := []PendingMessage{
		{ID: "1", Text: "Здравствуйте"},
		{ID: "2", Text: "Нужна помощь с заказом"},
	}
	units := splitCombinedQuestions(msgs)
	if len(units) != 1 {
		t.Fatalf("two plain messages: %d units, want 1: %+v", len(units), units)
	}
	if len(units[0].Covers) != 2 || units[0].Covers[0] != "1" || units[0].Covers[1] != "2" {
		t.Fatalf("covers = %v, want both messages", units[0].Covers)
	}

	units = splitCombinedQuestions([]PendingMessage{{ID: "m", Text: "Цена? Наличие?\nДоставка?"}})
	if len(units) != 3 {
		t.Fatalf("three questions: %d units, want 3", len(units))
	}
	for i, want := range []string{"Цена?", "Наличие?", "Доставка?"} {
		if units[i].Text != want {
			t.Fatalf("unit %d = %q, want %q", i, units[i].Text, want)
		}
		if len(units[i].Covers) != 1 || units[i].Covers[0] != "m" {
			t.Fatalf("unit %d covers = %v", i, units[i].Covers)
		}
	}

	units = splitCombinedQuestions([]PendingMessage{
		{ID: "a", Text: "Есть ли?"},
		{ID: "b", Text: "Сколько стоит?"},
	})
	if len(units) != 2 || units[0].Covers[0] != "a" || units[1].Covers[0] != "b" {
		t.Fatalf("two messages with question marks: %+v", units)
	}

	// Runs of question/exclamation marks are part of the same question and
	// never produce punctuation-only "?" parts.
	units = splitCombinedQuestions([]PendingMessage{{ID: "m", Text: "На поло 5 ( 2018 ) подойдёт???"}})
	if len(units) != 1 || units[0].Text != "На поло 5 ( 2018 ) подойдёт???" {
		t.Fatalf("question-mark run: %+v, want one unit", units)
	}
	units = splitCombinedQuestions([]PendingMessage{{ID: "m", Text: "Что?? Правда?!"}})
	if len(units) != 2 || units[0].Text != "Что??" || units[1].Text != "Правда?!" {
		t.Fatalf("multiple punctuation: %+v, want two units", units)
	}
	units = splitCombinedQuestions([]PendingMessage{{ID: "m", Text: "??\n- ?"}})
	if len(units) != 0 {
		t.Fatalf("punctuation-only batch: %+v, want no units", units)
	}
}

// Scenario 1: two messages 10s apart with a 15s timer produce one reply sent
// once.
func TestDelayedTwoMessagesTenSecondsApartOneReply(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 101, "chat1", "Здравствуйте"))
	h.waitDraft("chat1", 1, 1)

	h.clock.Advance(10 * time.Second)
	h.handle(h.event(2, 102, "chat1", "Нужна помощь с заказом"))
	d := h.waitDraft("chat1", 2, 1)
	if d.State != StateReady {
		t.Fatalf("state = %s, want ready", d.State)
	}
	// Old deadline (t0+15s) has not sent anything after the reset to t0+25s.
	h.clock.Advance(5 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 0 {
		t.Fatalf("sent %d at old deadline, want 0", got)
	}
	h.clock.Advance(10 * time.Second) // t0 + 25s
	h.tick()

	sent := h.bot.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent %d messages, want 1: %+v", len(sent), sent)
	}
	if sent[0].dialogID != "chat1" {
		t.Fatalf("dialog = %q", sent[0].dialogID)
	}
	texts := h.chat.Texts()
	if len(texts) != 2 {
		// First generation was replaced by the reset; second generation asked
		// the combined batch once.
		t.Fatalf("chat calls = %d, want 2 (one discarded, one combined): %v", len(texts), texts)
	}
	if !strings.Contains(texts[1], "Здравствуйте") || !strings.Contains(texts[1], "Нужна помощь с заказом") {
		t.Fatalf("combined batch text = %q, want both messages", texts[1])
	}
	ctx := h.engine.history.AnsweredContext("chat1", 20)
	clientsAnswered := 0
	for _, e := range ctx {
		if e.Role == historyRoleClient && e.Status == historyStatusAnswered {
			clientsAnswered++
		}
	}
	if clientsAnswered != 2 {
		t.Fatalf("answered client messages = %d, want 2", clientsAnswered)
	}
}

// Scenario 2: three questions produce three separate messages with a 2s gap.
func TestThreeQuestionsThreeMessagesTwoSecondGap(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 201, "chat1", "Вопрос 1? Вопрос 2? Вопрос 3?"))
	d := h.waitDraft("chat1", 1, 3)
	for _, p := range d.Draft.Parts {
		if p.Index < 1 || p.Index > 3 {
			t.Fatalf("bad part index %d", p.Index)
		}
	}
	h.clock.Advance(15 * time.Second)
	h.tick() // part 1
	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("after first tick sent=%d, want 1", got)
	}
	h.clock.Advance(1 * time.Second)
	h.tick() // gap not elapsed
	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("sent during gap: %d, want 1", got)
	}
	h.clock.Advance(1 * time.Second)
	h.tick() // part 2
	if got := len(h.bot.Sent()); got != 2 {
		t.Fatalf("after second tick sent=%d, want 2", got)
	}
	h.clock.Advance(1 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 2 {
		t.Fatalf("sent during second gap: %d, want 2", got)
	}
	h.clock.Advance(1 * time.Second)
	h.tick() // part 3
	sent := h.bot.Sent()
	if len(sent) != 3 {
		t.Fatalf("sent=%d, want 3: %+v", len(sent), sent)
	}
	for i, want := range []string{"Ответ: Вопрос 1?", "Ответ: Вопрос 2?", "Ответ: Вопрос 3?"} {
		if sent[i].text != want {
			t.Fatalf("sent[%d] = %q, want %q", i, sent[i].text, want)
		}
	}
	d, _ = h.dialog("chat1")
	if d.State != StateIdle {
		t.Fatalf("state = %s, want idle after all parts", d.State)
	}
}

// Scenario 3: hold before timer expiry sends nothing (and resume re-enables).
func TestHoldBeforeExpirySendsNothing(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 301, "chat1", "Привет"))
	h.waitDraft("chat1", 1, 1)
	if err := h.engine.Hold("chat1"); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(30 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 0 {
		t.Fatalf("sent %d while held, want 0", got)
	}
	d, _ := h.dialog("chat1")
	if d.State != StateHeld || !d.Held {
		t.Fatalf("state=%s held=%v, want held", d.State, d.Held)
	}
	if err := h.engine.Resume("chat1"); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("after resume sent=%d, want 1", got)
	}
}

// Scenario 4a: edit disables auto-send and send now sends the edited text.
func TestEditDisablesAutoSendAndSendNowSendsEditedText(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 401, "chat1", "Вопрос?"))
	d := h.waitDraft("chat1", 1, 1)
	partID := d.Draft.Parts[0].ID
	if err := h.engine.EditPart(context.Background(), "chat1", partID, "Исправленный ответ"); err != nil {
		t.Fatal(err)
	}
	d, _ = h.dialog("chat1")
	if d.State != StateHeld || !d.Edited || !d.Held {
		t.Fatalf("after edit: state=%s held=%v edited=%v", d.State, d.Held, d.Edited)
	}
	if d.Draft.Parts[0].DisplayText != "Исправленный ответ" {
		t.Fatalf("edited text = %q", d.Draft.Parts[0].DisplayText)
	}
	h.clock.Advance(30 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 0 {
		t.Fatalf("edited draft auto-sent %d messages, want 0", got)
	}
	if err := h.engine.SendNow("chat1"); err != nil {
		t.Fatal(err)
	}
	sent := h.bot.Sent()
	if len(sent) != 1 || sent[0].text != "Исправленный ответ" {
		t.Fatalf("sent after SendNow = %+v, want edited text once", sent)
	}
	// History uses role admin for an admin-edited part.
	hist := h.engine.history.List("chat1")
	foundAdmin := false
	for _, e := range hist {
		if e.Role == historyRoleAdmin && e.Text == "Исправленный ответ" && e.Status == historyStatusAnswered {
			foundAdmin = true
		}
	}
	if !foundAdmin {
		t.Fatalf("admin-edited reply not recorded as admin in history: %+v", hist)
	}
}

// Scenario 4b: regenerate discards the old draft (optional admin hint reaches
// the chatbot).
func TestRegenerateDiscardsOldDraft(t *testing.T) {
	var calls int
	var mu sync.Mutex
	h := newEngineHarness(t, harnessOpts{chatFn: func(_ context.Context, _, text string) (ChatReply, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			return ChatReply{Text: "Старый ответ"}, nil
		}
		return ChatReply{Text: "Новый ответ"}, nil
	}})
	h.handle(h.event(1, 402, "chat1", "Вопрос?"))
	old := h.waitDraft("chat1", 1, 1)
	oldID := old.Draft.ID
	if err := h.engine.Regenerate("chat1", "ответь короче"); err != nil {
		t.Fatal(err)
	}
	fresh := h.waitDraft("chat1", 2, 1)
	if fresh.Draft.ID == oldID {
		t.Fatalf("draft id did not change after regenerate: %s", fresh.Draft.ID)
	}
	if fresh.Draft.Parts[0].DisplayText != "Новый ответ" {
		t.Fatalf("new draft text = %q, want Новый ответ", fresh.Draft.Parts[0].DisplayText)
	}
	texts := h.chat.Texts()
	if len(texts) < 2 || !strings.Contains(texts[len(texts)-1], "ответь короче") {
		t.Fatalf("regeneration prompt did not carry admin hint: %v", texts)
	}
	h.clock.Advance(20 * time.Second)
	h.tick()
	sent := h.bot.Sent()
	if len(sent) != 1 || sent[0].text != "Новый ответ" {
		t.Fatalf("sent = %+v, want only new draft once", sent)
	}
}

// Scenario 5: a new message while ready resets the timer.
func TestNewMessageInReadyResetsTimer(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 501, "chat1", "Первое"))
	first := h.waitDraft("chat1", 1, 1)
	if first.Draft == nil {
		t.Fatal("no first draft")
	}
	h.clock.Advance(10 * time.Second)
	h.handle(h.event(2, 502, "chat1", "Второе"))
	second := h.waitDraft("chat1", 2, 1)
	if !second.Deadline.After(first.Deadline) {
		t.Fatalf("deadline not reset: first=%s second=%s", first.Deadline, second.Deadline)
	}
	h.clock.Advance(5 * time.Second) // exactly old deadline
	h.tick()
	if got := len(h.bot.Sent()); got != 0 {
		t.Fatalf("sent at old deadline: %d", got)
	}
	h.clock.Advance(10 * time.Second) // new deadline
	h.tick()
	sent := h.bot.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent=%d, want 1", len(sent))
	}
	if !strings.Contains(sent[0].text, "Первое") || !strings.Contains(sent[0].text, "Второе") {
		t.Fatalf("final reply %q does not cover both messages", sent[0].text)
	}
}

// Scenario 6: restart mid-send creates no duplicates.
func TestRestartMidSendNoDuplicates(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 601, "chat1", "Один? Два? Три?"))
	h.waitDraft("chat1", 1, 3)
	h.clock.Advance(15 * time.Second)
	h.tick() // part 1 sent
	h.clock.Advance(2 * time.Second)
	h.tick() // part 2 sent
	if got := len(h.bot.Sent()); got != 2 {
		t.Fatalf("before restart sent=%d, want 2", got)
	}
	before := h.bot.Sent()

	// Simulate a fresh process on the same data directory; engine1 is closed
	// without sending part 3.
	h.engine.Close()
	h.clock.Advance(2 * time.Second) // part 3's gap has elapsed
	clock := h.clock
	bot := h.bot
	logger := log.New(io.Discard, "", 0)
	bridge2 := &Bridge{BotID: 42, API: bot, Chat: h.chat, BotRules: testEmptyBotRules, Seen: newDeduper(time.Hour, 100), Log: logger}
	hub2 := NewHub(NewMasker(), logger, 20)
	e2, err := NewEngine(EngineConfig{DefaultDelay: 15 * time.Second, SendGap: 2 * time.Second, MaxParts: 5, DataDir: h.dir}, EngineDeps{Bridge: bridge2, Hub: hub2, Clock: clock, Log: logger, Masker: hub2.Masker})
	if err != nil {
		t.Fatalf("restart NewEngine: %v", err)
	}
	defer e2.Close()
	bridge2.Engine = e2
	loaded, ok := e2.DialogSnapshot("chat1")
	if !ok {
		t.Fatal("session not reloaded")
	}
	if loaded.State != StateSending {
		t.Fatalf("reloaded state=%s, want sending", loaded.State)
	}
	sentParts := 0
	for _, p := range loaded.Draft.Parts {
		if p.Status == PartSent {
			sentParts++
		}
	}
	if sentParts != 2 {
		t.Fatalf("reloaded sent parts=%d, want 2", sentParts)
	}
	e2.Tick(context.Background())
	all := bot.Sent()
	if len(all) != 3 {
		t.Fatalf("after restart total sent=%d, want 3: %+v", len(all), all)
	}
	if all[0].text != before[0].text || all[1].text != before[1].text {
		t.Fatal("already sent parts changed after restart")
	}
	wantThird := "Ответ: Три?"
	if all[2].text != wantThird {
		t.Fatalf("third sent=%q, want %q", all[2].text, wantThird)
	}
}

// Scenario 6b: hold during sending then resume sends only the unsent parts
// and never repeats a part already delivered.
func TestResumeAfterHoldDuringSendingDoesNotRepeatSentParts(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 611, "chat1", "А? Б? В?"))
	h.waitDraft("chat1", 1, 3)
	h.clock.Advance(15 * time.Second)
	h.tick() // part 1 sent
	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("sent=%d, want 1", got)
	}
	if err := h.engine.Hold("chat1"); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.Resume("chat1"); err != nil {
		t.Fatal(err)
	}
	d, _ := h.dialog("chat1")
	if d.State != StateReady {
		t.Fatalf("state after resume=%s, want ready", d.State)
	}
	h.tick() // part 2 sent
	h.clock.Advance(2 * time.Second)
	h.tick() // part 3 sent
	sent := h.bot.Sent()
	if len(sent) != 3 || sent[0].text != "Ответ: А?" || sent[1].text != "Ответ: Б?" || sent[2].text != "Ответ: В?" {
		t.Fatalf("sent after resume = %+v, want each part once", sent)
	}
}

// Scenario 7: a hard-rule violation blocks auto-send and is visible in the
// panel state.
func TestHardRuleViolationBlocksAutoSend(t *testing.T) {
	rulesBody := `{"version":1,"globalRules":[
		{"id":"r-hard","enabled":true,"severity":"hard","type":"forbidden_phrases","phrases":["нельзя"],"explanation":"Запрещённая фраза"}
	]}`
	br := mustBotRules(t, rulesBody)
	h := newEngineHarness(t, harnessOpts{
		botRules: br,
		chatFn: func(_ context.Context, _, _ string) (ChatReply, error) {
			return ChatReply{Text: "Нельзя так отвечать"}, nil
		},
	})
	h.handle(h.event(1, 701, "chat1", "Можно?"))
	var d DialogView
	waitFor(t, "held blocked draft", func() bool {
		var ok bool
		d, ok = h.dialog("chat1")
		return ok && d.Draft != nil && d.State == StateHeld && d.AutoSendBlocked
	})
	if d.BlockReason != BlockRules {
		t.Fatalf("block reason=%q, want %q", d.BlockReason, BlockRules)
	}
	if len(d.Draft.Violations) == 0 || d.Draft.Violations[0].Severity == "" {
		t.Fatalf("violations not shown: %+v", d.Draft.Violations)
	}
	// One initial + one automatic regeneration attempt happened, but nothing
	// was sent.
	waitFor(t, "two chat calls (initial + regeneration)", func() bool { return len(h.chat.Texts()) == 2 })
	h.clock.Advance(60 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 0 {
		t.Fatalf("hard-blocked draft sent %d messages, want 0", got)
	}
	// Client message remains unanswered in durable history.
	hist := h.engine.history.List("chat1")
	if len(hist) == 0 || hist[0].Status != historyStatusUnanswered {
		t.Fatalf("unanswered history after block = %+v", hist)
	}
}

// Scenario 8: panel without token returns 401; startup on non-loopback fails.
func TestAdminPanelAuthCSRFAndLoopbackOnly(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	token := "panel-test-token-0123456789"
	if err := ValidateAdminAddr("0.0.0.0:18096"); err == nil {
		t.Fatal("wildcard address accepted")
	}
	if err := ValidateAdminAddr("192.168.1.3:18096"); err == nil {
		t.Fatal("LAN address accepted")
	}
	if err := ValidateAdminAddr("localhost:18096"); err == nil {
		t.Fatal("localhost hostname accepted; only literal 127.0.0.1 is allowed")
	}
	if _, err := NewAdminPanel(h.engine, token, "0.0.0.0:18096", dbapi.Config{}); err == nil {
		t.Fatal("NewAdminPanel accepted non-loopback address")
	}
	p, err := NewAdminPanel(h.engine, token, "127.0.0.1:18096", dbapi.Config{})
	if err != nil {
		t.Fatal(err)
	}
	// A non-loopback listener attempt must fail before opening a socket.
	pBad := &AdminPanel{Addr: "0.0.0.0:18096"}
	if _, err := pBad.Listen(); err == nil {
		t.Fatal("Listen accepted non-loopback address")
	}
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	for _, path := range []string{"/", "/api/state", "/events"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s without token = %d, want 401", path, resp.StatusCode)
		}
	}

	// Wrong token login is rejected.
	resp, err := client.PostForm(srv.URL+"/login", url.Values{"token": {"wrong-token"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong login = %d, want 401", resp.StatusCode)
	}

	// Correct token login sets an HttpOnly SameSite=Strict session cookie.
	resp, err = client.PostForm(srv.URL+"/login", url.Values{"token": {token}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("login = %d, want 303", resp.StatusCode)
	}
	var cookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "bridge_admin" {
			cookie = c
		}
	}
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie = %+v", cookie)
	}

	// Authenticated panel HTML contains a per-session CSRF token.
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/", nil)
	req.AddCookie(cookie)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / with session = %d, want 200", resp.StatusCode)
	}
	m := regexp.MustCompile(`name="csrf-token" content="([a-f0-9]+)"`).FindSubmatch(body)
	if len(m) != 2 {
		t.Fatal("csrf meta token not found in authenticated page")
	}
	csrf := string(m[1])

	// Cookie POST without CSRF header is rejected.
	post := func(path, csrfHeader string, body string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		if csrfHeader != "" {
			req.Header.Set("X-CSRF-Token", csrfHeader)
		}
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := post("/api/settings/manual", "", `{"manual_only":true}`)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without CSRF = %d, want 403", r.StatusCode)
	}
	// Wrong Origin is rejected even with the correct CSRF token.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/api/settings/manual", strings.NewReader(`{"manual_only":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Origin", "http://evil.example")
	req.AddCookie(cookie)
	r, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", r.StatusCode)
	}
	// Correct CSRF token works.
	r = post("/api/settings/manual", csrf, `{"manual_only":true}`)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST with CSRF = %d, want 200", r.StatusCode)
	}
	if !h.engine.ManualOnly() {
		t.Fatal("manual mode was not enabled by panel action")
	}
	// Bearer API access works without a cookie/CSRF token.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/api/state", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Bearer GET /api/state = %d, want 200", resp.StatusCode)
	}
}

// Scenario 9: bot replies only to unanswered messages; answered history is
// neither re-asked nor re-sent.
func TestBotRepliesOnlyToUnansweredMessages(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{})
	// Pre-existing answered exchange in durable history.
	if _, _, err := h.engine.history.AddClient("chat1", HistoryEntry{ID: "old-1", Text: "Старый вопрос", Time: h.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := h.engine.history.AddReply("chat1", HistoryEntry{ID: "old-bot", Role: historyRoleBot, Text: "Старый ответ", DraftID: "draft-old"}, []string{"old-1"}); err != nil {
		t.Fatal(err)
	}
	h.handle(h.event(1, 901, "chat1", "Новый вопрос?"))
	d := h.waitDraft("chat1", 1, 1)
	if len(d.Pending) != 1 || d.Pending[0]["text"] != "Новый вопрос?" {
		t.Fatalf("pending = %+v, want only new unanswered message", d.Pending)
	}
	texts := h.chat.Texts()
	if len(texts) != 1 || !strings.Contains(texts[0], "Новый вопрос?") || strings.Contains(texts[0], "Старый") {
		t.Fatalf("chat prompts = %v, want only new question", texts)
	}
	h.clock.Advance(15 * time.Second)
	h.tick()
	sent := h.bot.Sent()
	if len(sent) != 1 || sent[0].text != "Ответ: Новый вопрос?" {
		t.Fatalf("sent = %+v, want one reply to new message", sent)
	}
	// Duplicate event for the already answered message must not enqueue it.
	h.handle(h.event(2, 901, "chat1", "Новый вопрос?"))
	h.clock.Advance(30 * time.Second)
	h.tick()
	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("duplicate/answered event caused extra sends: %d", got)
	}
	hist := h.engine.history.List("chat1")
	answeredClients := 0
	for _, e := range hist {
		if e.Role == historyRoleClient && e.Status == historyStatusAnswered {
			answeredClients++
		}
	}
	if answeredClients != 2 {
		t.Fatalf("answered clients = %d, want 2: %+v", answeredClients, hist)
	}
}

func TestManualOnlyAndMaxPartsAndStaleAfterHold(t *testing.T) {
	t.Run("manual only disables auto-send", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{})
		if err := h.engine.SetManualOnly(true); err != nil {
			t.Fatal(err)
		}
		h.handle(h.event(1, 1001, "chat1", "Вопрос?"))
		h.waitDraft("chat1", 1, 1)
		h.clock.Advance(60 * time.Second)
		h.tick()
		if got := len(h.bot.Sent()); got != 0 {
			t.Fatalf("manual-only auto-sent %d", got)
		}
		if err := h.engine.SetManualOnly(false); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(time.Second)
		h.tick()
		if got := len(h.bot.Sent()); got != 1 {
			t.Fatalf("after leaving manual-only sent=%d, want 1", got)
		}
	})

	t.Run("too many parts blocks auto-send and alerts admin", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{maxParts: 5})
		h.handle(h.event(1, 1002, "chat1", "1? 2? 3? 4? 5? 6?"))
		var d DialogView
		waitFor(t, "too-many-parts held draft", func() bool {
			var ok bool
			d, ok = h.dialog("chat1")
			return ok && d.Draft != nil && d.State == StateHeld && d.BlockReason == BlockTooManyParts
		})
		if len(d.Draft.Parts) != 6 {
			t.Fatalf("parts=%d, want 6", len(d.Draft.Parts))
		}
		h.clock.Advance(30 * time.Second)
		h.tick()
		if got := len(h.bot.Sent()); got != 0 {
			t.Fatalf("blocked draft auto-sent %d messages", got)
		}
	})

	t.Run("new message in held keeps draft, marks stale and never auto-sends", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{})
		h.handle(h.event(1, 1003, "chat1", "Первый вопрос?"))
		d := h.waitDraft("chat1", 1, 1)
		oldDraft := d.Draft.ID
		if err := h.engine.EditPart(context.Background(), "chat1", d.Draft.Parts[0].ID, "Исправлено"); err != nil {
			t.Fatal(err)
		}
		h.clock.Advance(5 * time.Second)
		h.handle(h.event(2, 1004, "chat1", "Второй вопрос?"))
		d, _ = h.dialog("chat1")
		if d.State != StateHeld || !d.Stale || d.Draft == nil || d.Draft.ID != oldDraft {
			t.Fatalf("held+stale state: state=%s stale=%v draft=%v", d.State, d.Stale, d.Draft)
		}
		if d.Draft.Parts[0].DisplayText != "Исправлено" {
			t.Fatalf("draft text changed on stale message: %q", d.Draft.Parts[0].DisplayText)
		}
		h.clock.Advance(60 * time.Second)
		h.tick()
		if got := len(h.bot.Sent()); got != 0 {
			t.Fatalf("stale held draft auto-sent %d", got)
		}
		// Resume with stale messages regenerates a fresh draft; it must not
		// auto-send the stale old draft.
		if err := h.engine.Resume("chat1"); err != nil {
			t.Fatal(err)
		}
		fresh := h.waitDraft("chat1", 2, 2)
		if fresh.Draft.ID == oldDraft || fresh.Stale {
			t.Fatalf("fresh draft after stale resume: id=%s stale=%v", fresh.Draft.ID, fresh.Stale)
		}
		// Deadline is based on the last message's timer; let it elapse.
		h.clock.Advance(60 * time.Second)
		h.tick()
		for _, s := range h.bot.Sent() {
			if s.text == "Исправлено" {
				t.Fatal("stale old draft text was auto-sent")
			}
		}
	})

	t.Run("hold during sending cancels unsent parts", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{})
		h.handle(h.event(1, 1005, "chat1", "А? Б? В?"))
		h.waitDraft("chat1", 1, 3)
		h.clock.Advance(15 * time.Second)
		h.tick() // part 1 sent
		if got := len(h.bot.Sent()); got != 1 {
			t.Fatalf("sent=%d, want 1", got)
		}
		if err := h.engine.Hold("chat1"); err != nil {
			t.Fatal(err)
		}
		d, _ := h.dialog("chat1")
		if d.State != StateHeld {
			t.Fatalf("state=%s, want held", d.State)
		}
		cancelled := 0
		for _, p := range d.Draft.Parts {
			if p.Status == PartCancelled {
				cancelled++
			}
		}
		if cancelled != 2 {
			t.Fatalf("cancelled parts=%d, want 2: %+v", cancelled, d.Draft.Parts)
		}
		h.clock.Advance(30 * time.Second)
		h.tick()
		if got := len(h.bot.Sent()); got != 1 {
			t.Fatalf("sent after hold during sending=%d, want 1", got)
		}
	})
}

func TestMaskerAndStreamHideSecretsAndPII(t *testing.T) {
	m := NewMasker("vibe_api_supersecretvalue", "super-secret-token-value")
	in := "key=vibe_api_supersecretvalue token=super-secret-token-value; phone +7 (999) 123-45-67, email ivan.petrov@example.ru"
	out := m.Mask(in)
	for _, bad := range []string{"vibe_api_supersecretvalue", "super-secret-token-value", "999) 123-45-67", "ivan.petrov@example.ru"} {
		if strings.Contains(out, bad) {
			t.Fatalf("masked output still contains %q: %s", bad, out)
		}
	}
	if !strings.Contains(out, "***") {
		t.Fatalf("masked output has no mask marker: %s", out)
	}
	if !strings.Contains(out, "***67") {
		t.Fatalf("phone last digits marker missing: %s", out)
	}
	// The admin stream masks event text and data recursively.
	h := newEngineHarness(t, harnessOpts{})
	h.handle(h.event(1, 1101, "chat1", "Позвоните +7 999 123-45-67 или напишите ivan@example.ru"))
	waitFor(t, "incoming stream event", func() bool {
		for _, ev := range h.hub.Recent() {
			if ev.Step == "incoming" {
				if strings.Contains(ev.Message, "123-45-67") || strings.Contains(ev.Message, "ivan@example.ru") {
					return false
				}
				return strings.Contains(ev.Message, "***")
			}
		}
		return false
	})
}

func TestDBContextUsesReaderAndShortensMaskedResult(t *testing.T) {
	var gotPath, gotAuth string
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotQuery = r.URL.Query()
		_, _ = io.WriteString(w, `{"item":"Нужна деталь","phone":"+7 999 123-45-67","email":"client@example.ru","long":"`+strings.Repeat("x", 500)+`"}`)
	}))
	defer srv.Close()
	reader, err := dbapi.NewReader(dbapi.Config{BaseURL: srv.URL, APIKey: "db-secret", Mode: dbapi.ModeReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	masker := NewMasker("db-secret")
	provider := newDBAPIContext(reader, "/context", masker)
	if provider == nil {
		t.Fatal("provider is nil")
	}
	view := provider.Query(context.Background(), DBContextRequest{DialogID: "chat1", UserID: "7", Text: "нужна деталь"})
	if gotPath != "/context" || gotAuth != "Bearer db-secret" {
		t.Fatalf("request path=%q auth=%q", gotPath, gotAuth)
	}
	if gotQuery.Get("dialog_id") != "chat1" || gotQuery.Get("user_id") != "7" {
		t.Fatalf("query = %v", gotQuery)
	}
	if view.StatusCode != 200 || view.Error != "" {
		t.Fatalf("view = %+v", view)
	}
	if strings.Contains(view.Result, "123-45-67") || strings.Contains(view.Result, "client@example.ru") {
		t.Fatalf("DB result not masked: %q", view.Result)
	}
	if len([]rune(view.Result)) > 310 {
		t.Fatalf("DB result not shortened: %d runes", len([]rune(view.Result)))
	}
	if strings.Contains(view.Query, "нужна") && strings.Contains(view.Query, "деталь") {
		// text is masked by default masking? ordinary Cyrillic text is not PII;
		// the query is allowed to show it. This branch only documents intent.
	}
}

func TestConfirmedWriteGateBindsExactContent(t *testing.T) {
	req := dbapi.ApprovalRequest{Method: "POST", Path: "/items", Body: []byte(`{"a":1}`), ContentHash: dbapi.ContentHash("POST", "/items", []byte(`{"a":1}`))}
	gate := confirmedWriteGate{req: req, approver: "tester"}
	if _, err := gate.Approve(context.Background(), req); err != nil {
		t.Fatalf("exact content denied: %v", err)
	}
	other := req
	other.ContentHash = dbapi.ContentHash("POST", "/items", []byte(`{"a":2}`))
	if _, err := gate.Approve(context.Background(), other); err == nil {
		t.Fatal("different content was approved")
	}
}

func TestPanelDBWritePreviewAndConfirm(t *testing.T) {
	var mu sync.Mutex
	var gotMethod, gotPath, gotBody string
	dbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotMethod, gotPath, gotBody = r.Method, r.URL.Path, string(raw)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer dbSrv.Close()
	h := newEngineHarness(t, harnessOpts{})
	dbCfg := dbapi.Config{BaseURL: dbSrv.URL, APIKey: "db-secret-write-key", Mode: dbapi.ModeReadWrite, AuditPath: t.TempDir() + "/audit.jsonl"}
	token := "panel-db-token-0123456789"
	p, err := NewAdminPanel(h.engine, token, "127.0.0.1:18096", dbCfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	client := &http.Client{}
	do := func(method, path, body string) (*http.Response, []byte) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw
	}
	resp, raw := do("POST", "/api/db/write-requests", `{"method":"POST","path":"/items","body":"{\"a\":1}","content_type":"application/json"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create write = %d %s", resp.StatusCode, raw)
	}
	var pw pendingWrite
	if err := json.Unmarshal(raw, &pw); err != nil {
		t.Fatal(err)
	}
	if pw.ContentHash != dbapi.ContentHash("POST", "/items", []byte(`{"a":1}`)) || pw.Body != `{"a":1}` {
		t.Fatalf("preview = %+v", pw)
	}
	// Nothing is sent before explicit confirmation.
	mu.Lock()
	if gotMethod != "" {
		t.Fatalf("DB write happened before confirmation: %s %s", gotMethod, gotPath)
	}
	mu.Unlock()
	resp, raw = do("POST", "/api/db/write-requests/"+pw.ID+"/confirm", `{"confirm":true}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("confirm write = %d %s", resp.StatusCode, raw)
	}
	mu.Lock()
	if gotMethod != "POST" || gotPath != "/items" || gotBody != `{"a":1}` {
		t.Fatalf("writer sent %s %s %q", gotMethod, gotPath, gotBody)
	}
	mu.Unlock()
	// Second confirmation must not repeat the write.
	resp, _ = do("POST", "/api/db/write-requests/"+pw.ID+"/confirm", `{"confirm":true}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("second confirm = %d, want 409", resp.StatusCode)
	}
	// Audit log exists and contains no API key or body.
	f, err := os.Open(dbCfg.AuditPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.Contains(line, "db-secret-write-key") || strings.Contains(line, `{"a":1}`) {
			t.Fatalf("audit leaked secret/body: %s", line)
		}
	}
}

var _ = errors.Is
