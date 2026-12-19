package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"chatbot/bridge/rules"
)

// testEmptyBotRules is a valid bot-rules set with no enabled rules; existing
// bridge tests that do not exercise bot rules still pass through the
// fail-closed check instead of hitting a nil (unloaded) set.
var testEmptyBotRules = func() *rules.BotSet {
	set, err := rules.ParseBot([]byte(`{"version":1,"globalRules":[],"chatRules":[]}`))
	if err != nil {
		panic(err)
	}
	return set
}()

type sentMessage struct {
	botID    int64
	dialogID string
	text     string
}

type pollStep struct {
	res PollResult
	err error
}

type fakeBotAPI struct {
	steps    []pollStep
	offsets  []int64
	sent     []sentMessage
	sendErrs []error
	onPoll   func(n int)
}

func (f *fakeBotAPI) Poll(ctx context.Context, botID, offset int64) (PollResult, error) {
	f.offsets = append(f.offsets, offset)
	if f.onPoll != nil {
		f.onPoll(len(f.offsets))
	}
	if i := len(f.offsets) - 1; i < len(f.steps) {
		return f.steps[i].res, f.steps[i].err
	}
	return PollResult{}, nil
}

func (f *fakeBotAPI) SendMessage(ctx context.Context, botID int64, dialogID, text string) error {
	if len(f.sendErrs) > 0 {
		err := f.sendErrs[0]
		f.sendErrs = f.sendErrs[1:]
		return err
	}
	f.sent = append(f.sent, sentMessage{botID: botID, dialogID: dialogID, text: text})
	return nil
}

type fakeChatAPI struct {
	replies []ChatReply
	errs    []error
	users   []string
	texts   []string
}

func (f *fakeChatAPI) Chat(ctx context.Context, userID, text string) (ChatReply, error) {
	f.users = append(f.users, userID)
	f.texts = append(f.texts, text)
	i := len(f.users) - 1
	if i < len(f.errs) && f.errs[i] != nil {
		return ChatReply{}, f.errs[i]
	}
	if i < len(f.replies) {
		return f.replies[i], nil
	}
	return ChatReply{Text: "ok"}, nil
}

func newTestBridge(bot *fakeBotAPI, chat *fakeChatAPI) *Bridge {
	return &Bridge{
		BotID:    42,
		API:      bot,
		Chat:     chat,
		BotRules: testEmptyBotRules,
		Seen:     newDeduper(time.Hour, 100),
	}
}

func newTestEvent(eventID, botID, authorID, messageID int64, dialogID, text string, system bool) Event {
	ev := Event{EventID: eventID, Type: eventMessageAdd}
	ev.Data.Bot.ID = botID
	ev.Data.Message.ID = messageID
	ev.Data.Message.AuthorID = authorID
	ev.Data.Message.Text = text
	ev.Data.Message.IsSystem = system
	ev.Data.Chat.DialogID = dialogID
	ev.Data.User.ID = authorID
	return ev
}

func TestHandleNewMessage(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Here is the answer"}}}
	b := newTestBridge(bot, chat)

	if err := b.Handle(context.Background(), newTestEvent(35, 42, 1, 1501, "chat87", "  Hi, bot!  ", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}

	if len(chat.users) != 1 || chat.users[0] != "1" {
		t.Fatalf("chat user ids = %v, want [1]", chat.users)
	}
	if chat.texts[0] != "Hi, bot!" {
		t.Fatalf("chat text = %q", chat.texts[0])
	}
	if len(bot.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(bot.sent))
	}
	got := bot.sent[0]
	if got.botID != 42 || got.dialogID != "chat87" || got.text != "Here is the answer" {
		t.Fatalf("unexpected message: %+v", got)
	}
}

func TestHandleDuplicateEvent(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "first"}, {Text: "second"}}}
	b := newTestBridge(bot, chat)

	ctx := context.Background()
	ev := newTestEvent(35, 42, 1, 1501, "chat87", "Hi", false)
	if err := b.Handle(ctx, ev); err != nil {
		t.Fatalf("first Handle: %v", err)
	}
	if err := b.Handle(ctx, ev); err != nil {
		t.Fatalf("replayed Handle: %v", err)
	}
	// The same message re-delivered under a new event ID is still a duplicate.
	replay := ev
	replay.EventID = 36
	if err := b.Handle(ctx, replay); err != nil {
		t.Fatalf("renumbered Handle: %v", err)
	}

	if len(chat.users) != 1 {
		t.Fatalf("chat called %d times, want 1", len(chat.users))
	}
	if len(bot.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(bot.sent))
	}
}

func TestHandleRendersOptionsAsNumberedList(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{
		Text: "Which device?",
		Options: []ChatOption{
			{Index: 1, ID: "win", Label: "Windows"},
			{Index: 2, ID: "other", Label: "Other"},
		},
	}}}
	b := newTestBridge(bot, chat)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "vpn", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	want := "Which device?\n\n1. Windows\n2. Other"
	if bot.sent[0].text != want {
		t.Fatalf("text = %q, want %q", bot.sent[0].text, want)
	}
}

func TestHandleRateLimitedStillSendsText(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{
		Text:        "Too many messages. Please wait a moment.",
		RateLimited: true,
	}}}
	b := newTestBridge(bot, chat)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 900, "chat1", "hi", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(bot.sent) != 1 || bot.sent[0].text == "" {
		t.Fatalf("rate-limited text was lost: %+v", bot.sent)
	}
}

func TestHandleIgnoresSystemOwnAndEmpty(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	b := newTestBridge(bot, chat)
	ctx := context.Background()

	events := []Event{
		newTestEvent(1, 42, 1, 10, "chat1", "system", true),
		newTestEvent(2, 42, 42, 11, "chat1", "own reply", false),
		newTestEvent(3, 42, 1, 12, "chat1", "   ", false),
		newTestEvent(4, 42, 1, 13, "", "no dialog", false),
		{EventID: 5, Type: "ONIMBOTV2JOINCHAT"},
	}
	for _, ev := range events {
		if err := b.Handle(ctx, ev); err != nil {
			t.Fatalf("Handle(%d): %v", ev.EventID, err)
		}
	}
	if len(chat.users) != 0 || len(bot.sent) != 0 {
		t.Fatalf("unexpected calls: chat=%v sent=%v", chat.users, bot.sent)
	}
}

func TestHandleChatFailureSendsNothing(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{errs: []error{errors.New("chatbot down")}}
	b := newTestBridge(bot, chat)

	err := b.Handle(context.Background(), newTestEvent(1, 42, 1, 10, "chat1", "hi", false))
	if err == nil {
		t.Fatal("expected an error")
	}
	if len(bot.sent) != 0 {
		t.Fatalf("sent %d messages after a chat failure", len(bot.sent))
	}
}

func TestRunAdvancesOffsetAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bot := &fakeBotAPI{
		steps: []pollStep{
			{res: PollResult{Events: []Event{newTestEvent(35, 42, 1, 1501, "chat87", "hi", false)}, NextOffset: 36}},
			{res: PollResult{NextOffset: 36}},
		},
	}
	bot.onPoll = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "answer"}}}
	b := newTestBridge(bot, chat)

	if err := b.Run(ctx, time.Millisecond); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(bot.offsets) != 2 {
		t.Fatalf("polls = %v", bot.offsets)
	}
	if bot.offsets[0] != 0 || bot.offsets[1] != 36 {
		t.Fatalf("offsets = %v, want [0 36]", bot.offsets)
	}
	if len(bot.sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(bot.sent))
	}
}

func TestRunRetriesAfterRetryAfter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bot := &fakeBotAPI{
		steps: []pollStep{
			{err: &APIError{StatusCode: 429, Code: "RATE_LIMITED", RetryAfter: time.Millisecond}},
			{res: PollResult{}},
		},
	}
	bot.onPoll = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	b := newTestBridge(bot, &fakeChatAPI{})

	if err := b.Run(ctx, time.Millisecond); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(bot.offsets) != 2 {
		t.Fatalf("polls = %d, want 2 (a 429 must be retried)", len(bot.offsets))
	}
}

func TestRunStopsOnFatalError(t *testing.T) {
	bot := &fakeBotAPI{steps: []pollStep{{err: &APIError{StatusCode: 404, Code: "BOT_NOT_FOUND"}}}}
	b := newTestBridge(bot, &fakeChatAPI{})

	if err := b.Run(context.Background(), time.Millisecond); err == nil {
		t.Fatal("expected a fatal error")
	}
	if len(bot.offsets) != 1 {
		t.Fatalf("polls = %d, want 1", len(bot.offsets))
	}
}

func TestRenderReplyWithoutOptions(t *testing.T) {
	if got := renderReply(ChatReply{Text: "  plain  "}); got != "plain" {
		t.Fatalf("renderReply = %q", got)
	}
	if got := renderReply(ChatReply{}); got != "" {
		t.Fatalf("renderReply empty = %q", got)
	}
}

func TestDeduperExpiresEntries(t *testing.T) {
	now := time.Unix(0, 0)
	d := newDeduper(time.Minute, 10)
	d.now = func() time.Time { return now }

	if !d.markSeen("k") {
		t.Fatal("first mark must be new")
	}
	if d.markSeen("k") {
		t.Fatal("second mark must be a duplicate")
	}
	now = now.Add(2 * time.Minute)
	if !d.markSeen("k") {
		t.Fatal("entry must expire after the TTL")
	}
}
