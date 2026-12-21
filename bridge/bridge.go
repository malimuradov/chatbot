package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatbot/bazon"
	"chatbot/bridge/internal/dbapi"
	"chatbot/bridge/rules"
)

const channelBitrix = "bitrix"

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

// FileBotAPI is the optional media upload surface (POST /v1/bots/:id/files).
// It is optional so existing BotAPI test doubles keep working; without it
// product photos are skipped with a log line while the text reply still goes
// through.
type FileBotAPI interface {
	SendFile(ctx context.Context, botID int64, dialogID, name string, content []byte, caption string) error
}

// ChannelChatAPI is the optional chatbot surface that passes the channel to
// POST /chat (bitrix, avito, ...). Fakes without it receive the plain Chat call.
type ChannelChatAPI interface {
	ChatWithChannel(ctx context.Context, userID, channel, text string) (ChatReply, error)
}

// ChatAPI is the chatbot surface the bridge needs.
type ChatAPI interface {
	Chat(ctx context.Context, userID, text string) (ChatReply, error)
}

// Answer is one complete answer from any source. Photos are product image
// URLs from real Bazon payloads; they are uploaded as images, never sent as
// links.
type Answer struct {
	Text   string
	Source string
	Terms  []CatalogTerm
	Photos []string
	// NeedsAdmin marks a draft that must be handed to an administrator instead
	// of auto-sent (for example, a Bazon photo request for an unidentified card).
	NeedsAdmin  bool
	AdminReason string
}

// Bridge turns bot events into catalog lookups or chatbot calls and back into
// replies.
//
// The auto-reply path only ever receives a dbapi.Reader; no *dbapi.Writer is
// stored here, so the bridge code cannot perform an ungated write.
type Bridge struct {
	BotID      int64
	API        BotAPI
	Chat       ChatAPI
	Catalog    CatalogAPI
	Learn      *Learner
	Rules      *rules.Set
	BotRules   *rules.BotSet
	DB         dbapi.Reader
	Bazon      *bazon.Service
	Admin      AdminNotifier
	ReviewGate ReviewGate
	Seen       *deduper
	Log        *log.Logger

	// StandardReplies are deterministic used-parts FAQ answers checked after
	// Bazon/catalog/history and before the neural chatbot.
	StandardReplies *StandardReplySet
	// AvitoDialogs lists dialog IDs or prefix patterns ("avito-*") that belong
	// to the Avito channel. Other dialogs are treated as bitrix.
	AvitoDialogs []string
	// Photos downloads and validates product photos before upload.
	Photos *PhotoFetcher
	// PhotoJournal durably records uploaded photos per dialog so restarts and
	// repeated photo requests never resend the same image.
	PhotoJournal *PhotoJournal
	// Configurable deterministic photo-request word lists (comma-separated env
	// PHOTO_REQUEST_WORDS / PHOTO_ALL_WORDS / PHOTO_MORE_WORDS).
	PhotoRequestWords []string
	PhotoAllWords     []string
	PhotoMoreWords    []string

	// Engine enables the delayed/aggregated reply pipeline (Run + HandleEvent).
	// When nil, Handle keeps the original immediate behavior for tests and
	// legacy callers.
	Engine      *Engine
	DebugEvents bool

	// AdminTestMode redirects every outbound reply and photo to AdminDialogID
	// and forwards a copy of every incoming client message there as well.
	// Clients receive nothing in this mode. ADMIN_DIALOG_ID must be set.
	AdminDialogID string
	AdminTestMode bool

	// adminNotes holds the latest incoming questions and event context per
	// client dialog so test mode can send one combined admin message with the
	// question, the bot answer and the listing/context visible in the event.
	adminMu    sync.Mutex
	adminNotes map[string]*adminDialogNote
}

// adminTestTarget returns the admin dialog when test mode is enabled. It is
// fail-closed: test mode without ADMIN_DIALOG_ID never falls back to a client.
func (b *Bridge) adminTestTarget() (string, error) {
	if b == nil || !b.AdminTestMode {
		return "", nil
	}
	target := strings.TrimSpace(b.AdminDialogID)
	if target == "" {
		return "", errors.New("admin test mode: ADMIN_DIALOG_ID is not configured")
	}
	return target, nil
}

// adminIncomingNote is one client message remembered for the combined
// test-mode notification.
type adminIncomingNote struct {
	UserID string
	Text   string
	Time   time.Time
}

// adminDialogNote is the per-dialog test-mode state: unanswered incoming
// messages and the latest listing/event context.
type adminDialogNote struct {
	UserID   string
	Incoming []adminIncomingNote
	Context  map[string]any
}

// adminSendMeta carries per-reply information into the combined admin message.
type adminSendMeta struct {
	UserID   string
	Source   string
	Question string
	Context  map[string]any
}

var adminContextKeys = []string{
	"chat_name", "chat_type", "chat_description", "autoload_id",
	"chat_entity_type", "chat_entity_id", "chat_entity_link",
	"chat_entity_data1", "chat_entity_data2", "chat_entity_data3",
	"channel", "language", "user_name", "user_first_name", "user_last_name",
	"dialog_id", "chat_id", "user_id",
}

func copyAdminContext(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(adminContextKeys))
	for _, k := range adminContextKeys {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// rememberAdminIncoming records a client message and its extracted event
// context in test mode. The admin message is sent later, combined with the
// bot answer, so clients never receive anything and admins get one message
// instead of separate incoming/answer copies.
func (b *Bridge) rememberAdminIncoming(dialogID, userID, text string, ctx map[string]any) {
	if b == nil || !b.AdminTestMode {
		return
	}
	target, err := b.adminTestTarget()
	if err != nil || target == "" {
		return
	}
	dialogID = strings.TrimSpace(dialogID)
	if dialogID == "" || dialogID == target {
		return
	}
	b.adminMu.Lock()
	if b.adminNotes == nil {
		b.adminNotes = make(map[string]*adminDialogNote)
	}
	st := b.adminNotes[dialogID]
	if st == nil {
		st = &adminDialogNote{}
		b.adminNotes[dialogID] = st
	}
	st.Incoming = append(st.Incoming, adminIncomingNote{
		UserID: strings.TrimSpace(userID),
		Text:   strings.TrimSpace(text),
		Time:   time.Now(),
	})
	if len(st.Incoming) > 20 {
		st.Incoming = st.Incoming[len(st.Incoming)-20:]
	}
	if u := strings.TrimSpace(userID); u != "" {
		st.UserID = u
	}
	if len(ctx) > 0 {
		st.Context = copyAdminContext(ctx)
	}
	b.adminMu.Unlock()
	b.logf("admin test mode: incoming noted for dialog %s (combined notification sent with reply)", dialogID)
}

// consumeAdminIncoming returns and clears the unanswered incoming texts while
// keeping the latest context available for follow-up answer parts.
func (b *Bridge) consumeAdminIncoming(dialogID string) (question, userID string, ctx map[string]any) {
	if b == nil {
		return "", "", nil
	}
	b.adminMu.Lock()
	defer b.adminMu.Unlock()
	st := b.adminNotes[strings.TrimSpace(dialogID)]
	if st == nil {
		return "", "", nil
	}
	texts := make([]string, 0, len(st.Incoming))
	for _, n := range st.Incoming {
		if n.Text != "" {
			texts = append(texts, n.Text)
		}
	}
	question = strings.Join(texts, "\n")
	userID = st.UserID
	ctx = copyAdminContext(st.Context)
	st.Incoming = nil
	return question, userID, ctx
}

func adminCtxString(ctx map[string]any, key string) string {
	if ctx == nil {
		return ""
	}
	if s, ok := ctx[key].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// formatAdminCombined builds the single test-mode admin message: client
// question, bot answer and the listing/context visible in the event.
func (b *Bridge) formatAdminCombined(dialogID, answer string, meta adminSendMeta) string {
	storedQuestion, storedUser, storedCtx := b.consumeAdminIncoming(dialogID)
	question := strings.TrimSpace(meta.Question)
	if question == "" {
		question = storedQuestion
	}
	userID := strings.TrimSpace(meta.UserID)
	if userID == "" {
		userID = storedUser
	}
	ctx := meta.Context
	if len(ctx) == 0 {
		ctx = storedCtx
	}
	if question == "" {
		question = "(вопрос не сохранён)"
	}
	channel := firstNonEmpty(adminCtxString(ctx, "channel"), b.dialogChannel(dialogID))
	userName := firstNonEmpty(
		adminCtxString(ctx, "user_name"),
		strings.TrimSpace(adminCtxString(ctx, "user_first_name")+" "+adminCtxString(ctx, "user_last_name")),
	)

	var out strings.Builder
	out.WriteString("[ТЕСТОВЫЙ РЕЖИМ] Клиенту не отправлено")
	fmt.Fprintf(&out, "\nДиалог: %s", dialogID)
	if userID != "" {
		if userName != "" && userName != userID {
			fmt.Fprintf(&out, "\nПользователь: %s (id %s)", userName, userID)
		} else {
			fmt.Fprintf(&out, "\nПользователь: %s", userID)
		}
	} else if userName != "" {
		fmt.Fprintf(&out, "\nПользователь: %s", userName)
	}
	if channel != "" {
		fmt.Fprintf(&out, "\nКанал: %s", channel)
	}
	if v := adminCtxString(ctx, "chat_name"); v != "" {
		fmt.Fprintf(&out, "\nЧат/объявление: %s", v)
	}
	if v := adminCtxString(ctx, "chat_type"); v != "" {
		fmt.Fprintf(&out, "\nТип чата: %s", v)
	}
	if v := adminCtxString(ctx, "chat_description"); v != "" {
		fmt.Fprintf(&out, "\nОписание чата: %s", v)
	}
	if v := adminCtxString(ctx, "autoload_id"); v != "" {
		fmt.Fprintf(&out, "\nID товара из Автозагрузки: %s", v)
	}
	entityType := adminCtxString(ctx, "chat_entity_type")
	entityID := adminCtxString(ctx, "chat_entity_id")
	entityLink := adminCtxString(ctx, "chat_entity_link")
	if entityType != "" || entityID != "" {
		parts := make([]string, 0, 2)
		if entityType != "" {
			parts = append(parts, "type="+entityType)
		}
		if entityID != "" {
			parts = append(parts, "id="+entityID)
		}
		fmt.Fprintf(&out, "\nСущность чата: %s", strings.Join(parts, " "))
	}
	if entityLink != "" {
		fmt.Fprintf(&out, "\nСсылка сущности: %s", entityLink)
	}
	data := make([]string, 0, 3)
	for _, k := range []string{"chat_entity_data1", "chat_entity_data2", "chat_entity_data3"} {
		if v := adminCtxString(ctx, k); v != "" {
			data = append(data, v)
		}
	}
	if len(data) > 0 {
		fmt.Fprintf(&out, "\nДанные объявления: %s", strings.Join(data, " | "))
	}
	if v := adminCtxString(ctx, "language"); v != "" {
		fmt.Fprintf(&out, "\nЯзык: %s", v)
	}
	if src := strings.TrimSpace(meta.Source); src != "" {
		fmt.Fprintf(&out, "\nИсточник ответа: %s", src)
	}
	out.WriteString("\n\nВопрос клиента:\n")
	out.WriteString(question)
	out.WriteString("\n\nОтвет бота:\n")
	out.WriteString(strings.TrimSpace(answer))
	return out.String()
}

// dialogChannel maps a dialog to its channel. Channel is a local routing
// decision from configuration; no event payload field is guessed.
func (b *Bridge) dialogChannel(dialogID string) string {
	dialogID = strings.TrimSpace(dialogID)
	for _, pattern := range b.AvitoDialogs {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		if pattern == "*" || pattern == dialogID {
			return channelAvito
		}
		if strings.HasSuffix(pattern, "*") && strings.HasPrefix(dialogID, strings.TrimSuffix(pattern, "*")) {
			return channelAvito
		}
	}
	return channelBitrix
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
	channel := b.dialogChannel(dialogID)
	eventCtx := extractRequestContextFor(ev, nil, channel)
	if b.AdminTestMode {
		b.rememberAdminIncoming(dialogID, userIDFor(ev), text, eventCtx)
	}
	autoloadID, _ := eventCtx["autoload_id"].(string)

	profile := b.Rules.For(dialogID, channel)
	ans, err := b.answerWithHintAutoload(ctx, b.DB, userIDFor(ev), dialogID, channel, profile, text, "", autoloadID)
	if err != nil {
		return err
	}
	reply := ans.Text
	originalReply := reply
	source := ans.Source
	terms := ans.Terms
	if ans.NeedsAdmin {
		b.alertAdmin(ctx, AdminAlert{
			Kind: "needs_admin", DialogID: dialogID, Channel: channel,
			UserID: userIDFor(ev), Source: source, Question: text,
			Draft: reply, Err: ans.AdminReason,
		})
		return nil
	}
	if strings.TrimSpace(reply) == "" {
		return nil
	}
	// Every draft is checked in code before it can be sent. A hard violation
	// gets one regeneration attempt; if it still fails, or a review rule is not
	// confirmed, the draft is blocked here.
	reply, allowed, err := b.enforceDraft(ctx, draftForRules{
		userID: userIDFor(ev), dialogID: dialogID, channel: channel,
		question: text, draft: reply, source: source, profile: profile,
	})
	if err != nil {
		return err
	}
	if !allowed {
		return nil
	}
	if b.Learn != nil {
		b.Learn.RecordCandidates(userIDFor(ev), text, terms)
	}
	if err := b.sendWithMeta(ctx, dialogID, reply, adminSendMeta{
		UserID: userIDFor(ev), Source: source, Question: text,
	}); err != nil {
		return fmt.Errorf("send message to %s: %w", dialogID, err)
	}
	// Photos describe the original drafted answer. If hard bot rules forced a
	// regeneration, the shipped text is different and the old photos must not
	// be attached. (A blocked draft returned above; channel-policy refusals
	// already drop ans.Photos in channelAnswer.)
	if len(ans.Photos) > 0 && strings.TrimSpace(reply) == strings.TrimSpace(originalReply) {
		b.sendPhotos(ctx, dialogID, ans.Photos)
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

// answer picks the cheapest correct source: Bazon for parts/donor/write flows,
// the catalog for part questions, learned history when the catalog knows the
// part name but has no rows, deterministic standard replies for typical FAQ,
// and the local chatbot for everything else.
func (b *Bridge) answer(ctx context.Context, userID, text string) (string, string, []CatalogTerm, error) {
	ans, err := b.answerWith(ctx, b.DB, userID, userID, channelBitrix, b.Rules.For(userID, channelBitrix), text)
	return ans.Text, ans.Source, ans.Terms, err
}

// answerWith applies the effective rule profile at both deterministic points:
// the profile instructions (and any Bazon data context) are added to the text
// sent to /chat, and the produced answer is reviewed before it is returned.
// The auto-reply path receives only the read-only dbapi.Reader surface.
func (b *Bridge) answerWith(ctx context.Context, reader dbapi.Reader, userID, dialogID, channel string, profile rules.Profile, text string) (Answer, error) {
	return b.answerWithHint(ctx, reader, userID, dialogID, channel, profile, text, "")
}

// channelAnswer applies the channel policy (Avito link rules) to one direct
// answer and drops photos when the reply is replaced by the policy refusal.
func (b *Bridge) channelAnswer(dialogID, channel, source, reply string, terms []CatalogTerm, photos []string) Answer {
	if safe, blocked := enforceChannelPolicy(channel, reply); blocked {
		b.logf("channel policy blocked a non-Avito link in %s answer for dialog %s", source, dialogID)
		return Answer{Text: safe, Source: source, Terms: terms}
	}
	return Answer{Text: reply, Source: source, Terms: terms, Photos: append([]string(nil), photos...)}
}

// answerWithHint is answerWith plus an optional administrator regeneration
// hint. The hint is appended only to the chatbot prompt; catalog/Bazon paths
// keep using the original question.
func (b *Bridge) answerWithHint(ctx context.Context, reader dbapi.Reader, userID, dialogID, channel string, profile rules.Profile, text, hint string) (Answer, error) {
	return b.answerWithHintAutoload(ctx, reader, userID, dialogID, channel, profile, text, hint, "")
}

// answerWithHintAutoload is answerWithHint plus the autoload ID extracted from
// the real chat description (empty when absent).
func (b *Bridge) answerWithHintAutoload(ctx context.Context, reader dbapi.Reader, userID, dialogID, channel string, profile rules.Profile, text, hint, autoloadID string) (Answer, error) {
	_ = reader // DB reads, when configured, are read-only by construction.
	bazonContext := ""
	if b.Bazon != nil {
		out := b.Bazon.Handle(ctx, bazon.Message{
			UserID:            userID,
			DialogID:          dialogID,
			Channel:           channel,
			Text:              text,
			DBWriteAllowed:    profile.DBWriteAllowed,
			AllowPII:          profile.AllowPII,
			PhotoRequest:      b.photoRequestFor(text),
			PhotoFollowupOnly: b.photoFollowupOnly(text),
			AutoloadID:        autoloadID,
		})
		if out.Err != nil {
			// The connector already records method/level/dialog/status/duration;
			// do not echo raw API errors (they can contain PII or token fragments).
			b.logf("bazon %s failed", out.Method)
		}
		if out.Handled {
			if out.NeedsAdmin && strings.TrimSpace(out.Reply) == "" {
				// No draft is prepared for an undetermined product; the
				// administrator receives the exact reason instead.
				return Answer{Source: "bazon", NeedsAdmin: true, AdminReason: out.AdminReason}, nil
			}
			if strings.TrimSpace(out.Reply) != "" {
				reply, _ := profile.Review(text, out.Reply)
				photos, rawCount := b.remainingPhotos(dialogID, out.Photos)
				if rawCount > 0 && len(photos) == 0 && out.Method == "photos" {
					reply = "Дополнительных фото больше нет — все доступные фото уже отправлены."
					photos = nil
				} else if rawCount > 0 && len(photos) == 0 && strings.Contains(reply, "Фото прикрепляю к сообщению.") {
					reply = strings.Replace(reply, "Фото прикрепляю к сообщению.", "Дополнительных фото больше нет — все доступные фото уже отправлены.", 1)
				}
				ans := b.channelAnswer(dialogID, channel, "bazon", reply, nil, photos)
				ans.NeedsAdmin = out.NeedsAdmin
				ans.AdminReason = out.AdminReason
				return ans, nil
			}
			if strings.TrimSpace(out.Context) != "" {
				// Data question: skip catalog/history and let the chatbot answer
				// strictly from the compressed Bazon context.
				bazonContext = out.Context
			}
		}
	}

	if bazonContext == "" {
		if b.Catalog != nil {
			res, err := b.Catalog.Lookup(ctx, text, 5)
			if err != nil {
				b.logf("catalog lookup failed: %v; falling back", err)
			} else {
				if out := renderCatalogAnswerFor(res, b.wantsPhoto(text)); out != "" {
					reply, _ := profile.Review(text, out)
					var photos []string
					if b.wantsPhoto(text) {
						for _, it := range res.Items {
							if img := strings.TrimSpace(it.Image); img != "" {
								photos = append(photos, img)
							}
						}
					}
					return b.channelAnswer(dialogID, channel, "catalog", reply, res.Query.Terms, photos), nil
				}
				// Only an unknown part name is worth a history lookup. Greetings
				// and order questions go to the chatbot unchanged.
				if res.Reason == "no_match" {
					if reply, ok := b.Learn.Recall(text); ok {
						reply, _ = profile.Review(text, reply)
						return b.channelAnswer(dialogID, channel, "history", reply, res.Query.Terms, nil), nil
					}
				}
			}
		} else if reply, ok := b.Learn.Recall(text); ok {
			reply, _ = profile.Review(text, reply)
			return b.channelAnswer(dialogID, channel, "history", reply, nil, nil), nil
		}
	}

	// Deterministic standard replies are checked after real data sources and
	// history, before any neural fallback. The matched id is kept in Source
	// for the admin panel and logs.
	if b.StandardReplies != nil {
		if id, reply, ok := b.StandardReplies.Match(text); ok {
			reviewed, _ := profile.Review(text, reply)
			b.logf("standard reply %q matched for dialog %s", id, dialogID)
			return b.channelAnswer(dialogID, channel, "standard:"+id, reviewed, nil, nil), nil
		}
	}

	sent := profile.ComposeChatText(text, bazonContext)
	if h := strings.TrimSpace(hint); h != "" {
		sent += "\n\nУказание администратора для этого ответа: " + h
	}
	reply, err := b.chat(ctx, userID, channel, sent)
	if err != nil {
		return Answer{}, fmt.Errorf("chat: %w", err)
	}
	if reply.RateLimited {
		b.logf("chatbot rate limited the turn for %s; showing its text anyway", userID)
	}
	return b.channelAnswer(dialogID, channel, "chatbot", reviewChatReply(profile, text, reply), nil, nil), nil
}

// chat calls /chat with the dialog channel when the client supports it. Test
// doubles implementing only ChatAPI keep working unchanged.
func (b *Bridge) chat(ctx context.Context, userID, channel, text string) (ChatReply, error) {
	if cc, ok := b.Chat.(ChannelChatAPI); ok {
		return cc.ChatWithChannel(ctx, userID, channel, text)
	}
	return b.Chat.Chat(ctx, userID, text)
}

// sendPhotos uploads product photos as images (best effort). Failures are
// logged per photo without the raw URL; they never undo the text reply.
func (b *Bridge) sendPhotos(ctx context.Context, dialogID string, urls []string) (sent, failed int) {
	if len(urls) == 0 {
		return 0, 0
	}
	media, ok := b.API.(FileBotAPI)
	if !ok {
		b.logf("photos for dialog %s skipped: bot API has no file upload support", dialogID)
		return 0, len(urls)
	}
	if b.Photos == nil {
		b.logf("photos for dialog %s skipped: photo fetcher is not configured", dialogID)
		return 0, len(urls)
	}
	// Deduplicate the source list (including Bazon's own repeated/signed URL
	// variants) and skip photos already recorded in the durable journal.
	urls = b.dedupePhotoURLs(dialogID, urls)
	if len(urls) == 0 {
		return 0, 0
	}
	targetDialogID := dialogID
	caption := ""
	if b.AdminTestMode {
		target, err := b.adminTestTarget()
		if err != nil {
			b.logf("photos for dialog %s skipped: %v", dialogID, err)
			return 0, len(urls)
		}
		targetDialogID = target
		// Admin requests in ADMIN_DIALOG_ID get photos directly, without a
		// test-mode caption; client-dialog photos keep the dialog label.
		if strings.TrimSpace(dialogID) != target {
			caption = fmt.Sprintf("Тестовый режим: фото для диалога %s", dialogID)
		}
	}
	for i, raw := range urls {
		if err := ctx.Err(); err != nil {
			b.logf("photos for dialog %s stopped: %v", dialogID, err)
			return sent, failed + (len(urls) - i)
		}
		photo, err := b.Photos.Fetch(ctx, raw)
		if err != nil {
			b.logf("photo %d for dialog %s skipped: %v", i+1, dialogID, err)
			failed++
			continue
		}
		key := normalizedPhotoURL(raw)
		hash := photoContentHash(photo.Data)
		if b.PhotoJournal != nil && b.PhotoJournal.Has(dialogID, key, hash) {
			continue
		}
		name := fmt.Sprintf("part-photo-%d%s", i+1, photo.Ext)
		if err := media.SendFile(ctx, b.BotID, targetDialogID, name, photo.Data, caption); err != nil {
			if ctx.Err() != nil {
				b.logf("photo %d upload for dialog %s cancelled", i+1, dialogID)
				return sent, failed + 1 + (len(urls) - i - 1)
			}
			b.logf("photo %d upload for dialog %s failed: %v", i+1, dialogID, err)
			failed++
			continue
		}
		// Record only after a successful upload, keyed by the normalized URL
		// without query signatures plus the content hash.
		if b.PhotoJournal != nil {
			if err := b.PhotoJournal.Record(dialogID, key, hash); err != nil {
				b.logf("photo %d journal save for dialog %s failed: %v", i+1, dialogID, err)
			}
		}
		sent++
	}
	return sent, failed
}

// dedupePhotoURLs keeps the original signed URL (needed for the request) but
// de-duplicates by the normalized URL without query/fragment and drops entries
// already present in the dialog's sent-photo journal.
func (b *Bridge) dedupePhotoURLs(dialogID string, urls []string) []string {
	seen := make(map[string]struct{}, len(urls))
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		key := normalizedPhotoURL(raw)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if b.PhotoJournal != nil && b.PhotoJournal.HasURL(dialogID, key) {
			continue
		}
		out = append(out, raw)
	}
	return out
}

// remainingPhotos filters a Bazon photo list through dedupe/journal without
// fetching. rawCount is the number of non-empty raw URLs before filtering.
func (b *Bridge) remainingPhotos(dialogID string, urls []string) ([]string, int) {
	rawCount := 0
	for _, raw := range urls {
		if strings.TrimSpace(raw) != "" {
			rawCount++
		}
	}
	return b.dedupePhotoURLs(dialogID, urls), rawCount
}

// reviewChatReply runs the post-reply checks on the reply text before options
// are rendered. On refusal the options are dropped; otherwise the trimmed text
// with the disclaimer keeps the options as a numbered list.
func reviewChatReply(profile rules.Profile, question string, reply ChatReply) string {
	out, refused := profile.Review(question, strings.TrimSpace(reply.Text))
	if refused {
		reply.Options = nil
	}
	reply.Text = out
	return renderReply(reply)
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
			var err error
			if b.Engine != nil {
				err = b.Engine.HandleEvent(ctx, ev)
			} else {
				err = b.Handle(ctx, ev)
			}
			if err != nil {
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

// send delivers text with a small retry budget. In ADMIN_TEST_MODE it
// redirects replies to ADMIN_DIALOG_ID, combining the client question, bot
// answer and event listing/context into one message; the client never
// receives the message. Only transient API errors are repeated; a delivery
// retry may duplicate a message, which is preferable to silently dropping an
// answer.
func (b *Bridge) send(ctx context.Context, dialogID, text string) error {
	return b.sendWithMeta(ctx, dialogID, text, adminSendMeta{})
}

// sendWithMeta delivers one text reply. In admin test mode a reply for a
// client dialog is combined with the client question, answer source and event
// context into one message to ADMIN_DIALOG_ID; a request written directly in
// ADMIN_DIALOG_ID gets a plain reply. Clients never receive anything.
func (b *Bridge) sendWithMeta(ctx context.Context, dialogID, text string, meta adminSendMeta) error {
	target, err := b.adminTestTarget()
	if err != nil {
		return err
	}
	if target != "" {
		original := strings.TrimSpace(dialogID)
		if original == target {
			if err := b.sendText(ctx, target, text); err != nil {
				return err
			}
			b.logf("admin test mode: reply to admin request sent to admin dialog %s", target)
			return nil
		}
		msg := b.formatAdminCombined(original, text, meta)
		if err := b.sendText(ctx, target, msg); err != nil {
			return err
		}
		b.logf("admin test mode: combined question/answer/context for dialog %s sent to admin dialog %s", original, target)
		return nil
	}
	return b.sendText(ctx, dialogID, text)
}

// sendText is the raw text send with the retry budget; it never rewrites the
// destination and is used both by normal send and admin test-mode forwarding.
func (b *Bridge) sendText(ctx context.Context, dialogID, text string) error {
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
