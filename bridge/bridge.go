package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	eventMessageAdd = "ONIMBOTV2MESSAGEADD"

	initialBackoff = 5 * time.Second
	maxBackoff     = 60 * time.Second
	sendAttempts   = 3
)

// BotAPI is the Vibe bot surface the bridge needs (implemented by VibeClient
// and replaced by fakes in tests).
type BotAPI interface {
	Poll(ctx context.Context, botID, offset int64) (PollResult, error)
	SendMessage(ctx context.Context, botID int64, dialogID, text string) error
}

// ChatAPI is the chatbot surface the bridge needs.
type ChatAPI interface {
	Chat(ctx context.Context, userID, text string) (ChatReply, error)
}

// Bridge turns bot events into catalog lookups or chatbot calls and back into
// replies.
type Bridge struct {
	BotID   int64
	API     BotAPI
	Chat    ChatAPI
	Catalog CatalogAPI
	Learn   *Learner
	Seen    *deduper
	Log     *log.Logger
}

// Handle processes one event. Non-message events, system messages, the bot's
// own messages, duplicates and empty texts are ignored silently.
func (b *Bridge) Handle(ctx context.Context, ev Event) error {
	if ev.Type != eventMessageAdd {
		return nil
	}
	msg := ev.Data.Message
	if msg.IsSystem {
		b.logf("skip event %d: system message", ev.EventID)
		return nil
	}
	if ev.Data.Bot.ID > 0 && msg.AuthorID == ev.Data.Bot.ID {
		b.logf("skip event %d: own message", ev.EventID)
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		b.logf("skip event %d: empty text", ev.EventID)
		return nil
	}
	dialogID := strings.TrimSpace(ev.Data.Chat.DialogID)
	if dialogID == "" {
		b.logf("skip event %d: no chat.dialogId", ev.EventID)
		return nil
	}
	if b.Seen != nil && !b.Seen.markSeen(messageKey(ev)) {
		b.logf("skip event %d: already processed", ev.EventID)
		return nil
	}

	reply, source, terms, err := b.answer(ctx, userIDFor(ev), text)
	if err != nil {
		return err
	}
	if b.Learn != nil {
		b.Learn.RecordCandidates(userIDFor(ev), text, terms)
	}
	if strings.TrimSpace(reply) == "" {
		return nil
	}
	if err := b.send(ctx, dialogID, reply); err != nil {
		return fmt.Errorf("send message to %s: %w", dialogID, err)
	}
	b.Learn.Record(Turn{
		UserID:   userIDFor(ev),
		DialogID: dialogID,
		Text:     text,
		Reply:    reply,
		Source:   source,
		Terms:    termNames(terms),
	})
	b.logf("replied to dialog %s (user %s) via %s", dialogID, userIDFor(ev), source)
	return nil
}

// answer picks the cheapest correct source: the catalog for part questions,
// the learned history when the catalog knows the part name but has no rows, and
// the local chatbot for everything else (greetings, delivery, returns, ...).
func (b *Bridge) answer(ctx context.Context, userID, text string) (string, string, []CatalogTerm, error) {
	if b.Catalog != nil {
		res, err := b.Catalog.Lookup(ctx, text, 5)
		if err != nil {
			b.logf("catalog lookup failed: %v; falling back", err)
		} else {
			if out := renderCatalogAnswer(res); out != "" {
				return out, "catalog", res.Query.Terms, nil
			}
			// Only an unknown part name is worth a history lookup. Greetings
			// and order questions go to the chatbot unchanged.
			if res.Reason == "no_match" {
				if reply, ok := b.Learn.Recall(text); ok {
					return reply, "history", res.Query.Terms, nil
				}
			}
		}
	} else if reply, ok := b.Learn.Recall(text); ok {
		return reply, "history", nil, nil
	}

	reply, err := b.Chat.Chat(ctx, userID, text)
	if err != nil {
		return "", "", nil, fmt.Errorf("chat: %w", err)
	}
	if reply.RateLimited {
		b.logf("chatbot rate limited the turn for %s; showing its text anyway", userID)
	}
	return renderReply(reply), "chatbot", nil, nil
}

func termNames(terms []CatalogTerm) []string {
	if len(terms) == 0 {
		return nil
	}
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		out = append(out, t.Term+"→"+t.Canonical)
	}
	return out
}

// Run polls events one request at a time until ctx is cancelled. A single
// goroutine owns the offset, so polls never overlap.
func (b *Bridge) Run(ctx context.Context, interval time.Duration) error {
	var offset int64
	backoff := initialBackoff

	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		res, err := b.API.Poll(ctx, b.BotID, offset)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			wait, fatal := pollWait(err, backoff)
			if fatal {
				return err
			}
			backoff = nextBackoff(backoff)
			b.logf("poll failed: %v; retrying in %s", err, wait)
			if !sleepCtx(ctx, wait) {
				return nil
			}
			continue
		}
		backoff = initialBackoff

		if res.NextOffset > 0 {
			offset = res.NextOffset
		}
		for _, ev := range res.Events {
			if err := b.Handle(ctx, ev); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				b.logf("event %d (%s): %v", ev.EventID, ev.Type, err)
			}
		}

		wait := interval
		if res.NextPollAfter > 0 {
			wait = clampDuration(res.NextPollAfter, time.Second, time.Hour)
		}
		if res.HasMore {
			wait = 0
		}
		if wait > 0 && !sleepCtx(ctx, wait) {
			return nil
		}
	}
}

// pollWait maps a poll error to the pause before the next attempt. The second
// result reports a terminal error that stops the loop.
func pollWait(err error, backoff time.Duration) (time.Duration, bool) {
	var ae *APIError
	if errors.As(err, &ae) {
		if ae.Retryable() {
			if ae.RetryAfter > 0 {
				return ae.RetryAfter, false
			}
			// The API documents Retry-After for 429/409/503. When the header is
			// missing, fall back to the short documented retry of the code.
			if ae.StatusCode == http.StatusConflict {
				return time.Second, false
			}
			return backoff, false
		}
		return 0, true
	}
	// Transport failure (network, TLS, timeout): retry with growing backoff.
	return backoff, false
}

func nextBackoff(current time.Duration) time.Duration {
	next := current * 2
	if next > maxBackoff {
		return maxBackoff
	}
	if next < initialBackoff {
		return initialBackoff
	}
	return next
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// send delivers text with a small retry budget. Only transient API errors are
// repeated; a delivery retry may duplicate a message, which is preferable to
// silently dropping an answer.
func (b *Bridge) send(ctx context.Context, dialogID, text string) error {
	pause := time.Second
	var lastErr error

	for attempt := 1; attempt <= sendAttempts; attempt++ {
		err := b.API.SendMessage(ctx, b.BotID, dialogID, text)
		if err == nil {
			return nil
		}
		lastErr = err

		var ae *APIError
		if errors.As(err, &ae) && !ae.Retryable() {
			return err
		}
		if attempt == sendAttempts {
			break
		}
		wait := pause
		if errors.As(err, &ae) && ae.RetryAfter > 0 {
			wait = ae.RetryAfter
		}
		b.logf("send failed (attempt %d/%d): %v; retrying in %s", attempt, sendAttempts, err, wait)
		if !sleepCtx(ctx, wait) {
			return ctx.Err()
		}
		pause *= 2
	}
	return lastErr
}

// messageKey identifies a delivered message independently of the event ID: the
// same message re-delivered in a new event must still be recognised.
func messageKey(ev Event) string {
	if id := ev.Data.Message.ID; id > 0 {
		return "msg:" + ev.Data.Chat.DialogID + ":" + strconv.FormatInt(id, 10)
	}
	if ev.EventID > 0 {
		return "ev:" + strconv.FormatInt(ev.EventID, 10)
	}
	return ""
}

// userIDFor keeps chatbot sessions per Bitrix24 user, not per chat: the author
// is the person talking to the bot, the dialog is only where the reply goes.
func userIDFor(ev Event) string {
	if id := ev.Data.User.ID; id > 0 {
		return strconv.FormatInt(id, 10)
	}
	if id := ev.Data.Message.AuthorID; id > 0 {
		return strconv.FormatInt(id, 10)
	}
	return strings.TrimSpace(ev.Data.Chat.DialogID)
}

// renderReply appends options as a numbered list; the user answers with the
// number, which the chatbot resolves as an option index.
func renderReply(r ChatReply) string {
	text := strings.TrimSpace(r.Text)
	if len(r.Options) == 0 {
		return text
	}
	var b strings.Builder
	b.WriteString(text)
	if text != "" {
		b.WriteString("\n\n")
	}
	for i, opt := range r.Options {
		n := opt.Index
		if n <= 0 {
			n = i + 1
		}
		label := strings.TrimSpace(opt.Label)
		if label == "" {
			continue
		}
		fmt.Fprintf(&b, "%d. %s\n", n, label)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (b *Bridge) logf(format string, args ...any) {
	if b.Log != nil {
		b.Log.Printf(format, args...)
	}
}
