package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"chatbot/bridge/rules"
)

const (
	StateIdle       = "idle"
	StateCollecting = "collecting"
	StateDrafting   = "drafting"
	StateReady      = "ready"
	StateSending    = "sending"
	StateHeld       = "held"

	PartPending   = "pending"
	PartSending   = "sending"
	PartSent      = "sent"
	PartFailed    = "failed"
	PartCancelled = "cancelled"

	BlockRules        = "rules"
	BlockReview       = "review_required"
	BlockRuleError    = "rule_error"
	BlockTooManyParts = "too_many_parts"
	BlockGeneration   = "generation_error"
	BlockSendFailed   = "send_failed"
	BlockNoDraft      = "no_draft"
	BlockNeedsAdmin   = "needs_admin"
)

// Clock lets tests drive every timer deterministically.
type Clock interface {
	Now() time.Time
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// PendingMessage is one unanswered client message included in the current
// batch. It stays here until the last draft part covering it is sent.
type PendingMessage struct {
	ID        string    `json:"id"`
	MessageID int64     `json:"message_id,omitempty"`
	EventID   int64     `json:"event_id,omitempty"`
	Text      string    `json:"text"`
	Time      time.Time `json:"time"`
}

// DraftPart is one outgoing message part produced from a question unit.
type DraftPart struct {
	ID            string            `json:"id"`
	Index         int               `json:"index"`
	Question      string            `json:"question"`
	Text          string            `json:"text"`
	Source        string            `json:"source,omitempty"`
	Terms         []string          `json:"terms,omitempty"`
	Photos        []string          `json:"photos,omitempty"`
	Status        string            `json:"status"`
	SentAt        *time.Time        `json:"sent_at,omitempty"`
	Error         string            `json:"error,omitempty"`
	Violations    []rules.Violation `json:"violations,omitempty"`
	AutoBlocked   bool              `json:"auto_blocked,omitempty"`
	EditedByAdmin bool              `json:"edited_by_admin,omitempty"`
	Covers        []string          `json:"covers,omitempty"`
}

// Draft is one complete generation for the current unanswered batch.
type Draft struct {
	ID              string            `json:"id"`
	CreatedAt       time.Time         `json:"created_at"`
	Parts           []DraftPart       `json:"parts"`
	AutoSendBlocked bool              `json:"auto_send_blocked,omitempty"`
	BlockReason     string            `json:"block_reason,omitempty"`
	Stale           bool              `json:"stale,omitempty"`
	Edited          bool              `json:"edited,omitempty"`
	Interrupted     bool              `json:"interrupted,omitempty"`
	Hint            string            `json:"hint,omitempty"`
	RulesChecked    bool              `json:"rules_checked,omitempty"`
	Violations      []rules.Violation `json:"violations,omitempty"`
	Error           string            `json:"error,omitempty"`
}

// DialogSession is the complete durable state of one dialog.
type DialogSession struct {
	DialogID      string           `json:"dialog_id"`
	UserID        string           `json:"user_id,omitempty"`
	State         string           `json:"state"`
	Pending       []PendingMessage `json:"pending,omitempty"`
	Draft         *Draft           `json:"draft,omitempty"`
	Deadline      time.Time        `json:"deadline,omitempty"`
	NextSendAt    time.Time        `json:"next_send_at,omitempty"`
	NextDeadline  time.Time        `json:"next_deadline,omitempty"`
	DelayOverride int              `json:"delay_override_s,omitempty"`
	Held          bool             `json:"held,omitempty"`
	HoldReason    string           `json:"hold_reason,omitempty"`
	SendNow       bool             `json:"send_now,omitempty"`
	Generation    int64            `json:"generation,omitempty"`
	LastMessageAt time.Time        `json:"last_message_at,omitempty"`
	UpdatedAt     time.Time        `json:"updated_at,omitempty"`
	LastDBQueries []DBQueryView    `json:"last_db_queries,omitempty"`
	LastError     string           `json:"last_error,omitempty"`
	AutoloadID    string           `json:"autoload_id,omitempty"`

	draftCancel   context.CancelFunc `json:"-"`
	sendCancel    context.CancelFunc `json:"-"`
	sendingPartID string             `json:"-"`
	sendingToken  int64              `json:"-"`
}

// EngineConfig controls the delayed reply pipeline.
type EngineConfig struct {
	DefaultDelay   time.Duration
	SendGap        time.Duration
	MaxParts       int
	PhotoBatchSize int
	DataDir        string
	TickInterval   time.Duration
	EventDebug     bool
}

// EngineDeps are injected so production and offline tests share the same code.
type EngineDeps struct {
	Bridge    *Bridge
	DBContext DBContextProvider
	Hub       *Hub
	Clock     Clock
	Log       *log.Logger
	Masker    *Masker
	History   *HistoryStore
	Sessions  *SessionStore
}

// Engine owns the per-dialog delayed-reply state machine.
type Engine struct {
	cfg      EngineConfig
	bridge   *Bridge
	history  *HistoryStore
	sessions *SessionStore
	hub      *Hub
	clock    Clock
	db       DBContextProvider
	masker   *Masker
	log      *log.Logger

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu       sync.Mutex
	dialogs  map[string]*DialogSession
	settings EngineSettings
}

// NewEngine creates directories, loads sessions/settings and resumes any work
// that was interrupted by a restart.
func NewEngine(cfg EngineConfig, deps EngineDeps) (*Engine, error) {
	if deps.Bridge == nil {
		return nil, errors.New("engine: bridge is required")
	}
	if cfg.MaxParts <= 0 {
		cfg.MaxParts = 5
	}
	if cfg.PhotoBatchSize < 1 || cfg.PhotoBatchSize > 10 {
		cfg.PhotoBatchSize = 9
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	if cfg.SendGap < 0 {
		cfg.SendGap = 0
	}
	if cfg.DefaultDelay < 0 {
		cfg.DefaultDelay = 0
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 100 * time.Millisecond
	}
	history := deps.History
	if history == nil {
		var err error
		history, err = NewHistoryStore(cfg.DataDir)
		if err != nil {
			return nil, err
		}
	}
	sessions := deps.Sessions
	if sessions == nil {
		var err error
		sessions, err = NewSessionStore(cfg.DataDir)
		if err != nil {
			return nil, err
		}
	}
	clock := deps.Clock
	if clock == nil {
		clock = realClock{}
	}
	logger := deps.Log
	if logger == nil {
		logger = deps.Bridge.Log
	}
	masker := deps.Masker
	if masker == nil {
		masker = NewMasker()
	}
	hub := deps.Hub
	if hub == nil {
		hub = NewHub(masker, logger, 500)
	}
	db := deps.DBContext
	if db == nil {
		db = disabledDBContext{}
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	e := &Engine{
		cfg:        cfg,
		bridge:     deps.Bridge,
		history:    history,
		sessions:   sessions,
		hub:        hub,
		clock:      clock,
		db:         db,
		masker:     masker,
		log:        logger,
		rootCtx:    rootCtx,
		rootCancel: rootCancel,
		dialogs:    make(map[string]*DialogSession),
	}
	settings, err := loadEngineSettings(cfg.DataDir)
	if err != nil {
		e.logf("settings load failed: %v; using defaults", err)
	}
	e.settings = settings
	if settings.DefaultDelaySet {
		e.cfg.DefaultDelay = time.Duration(settings.DefaultDelaySec) * time.Second
	}

	loaded, err := sessions.LoadAll()
	if err != nil {
		rootCancel()
		return nil, err
	}
	now := e.clock.Now()
	for _, sess := range loaded {
		if strings.TrimSpace(sess.DialogID) == "" {
			continue
		}
		e.normalizeLoadedSession(sess)
		e.reconcileLoadedSession(sess)
		e.dialogs[sess.DialogID] = sess
	}
	// Resume interrupted drafts and sends after all sessions are in the map.
	for _, sess := range e.dialogs {
		e.resumeLoadedSession(sess, now)
	}
	return e, nil
}

func (e *Engine) normalizeLoadedSession(sess *DialogSession) {
	sess.draftCancel = nil
	sess.sendCancel = nil
	sess.sendingPartID = ""
	if sess.Draft != nil {
		for i := range sess.Draft.Parts {
			if sess.Draft.Parts[i].Status == PartSending {
				sess.Draft.Parts[i].Status = PartPending
			}
		}
	}
	if sess.State == "" {
		sess.State = StateIdle
	}
	if sess.State == StateHeld {
		sess.Held = true
	}
}

// reconcileLoadedSession compares a reloaded session with durable history.
// If a reply was persisted as sent (and its covered messages are answered) but
// the process stopped before the session file was updated, the part is marked
// sent so a restart never sends it a second time. Answered messages are removed
// from the unanswered batch.
func (e *Engine) reconcileLoadedSession(sess *DialogSession) {
	if sess == nil {
		return
	}
	if sess.Draft != nil {
		for i := range sess.Draft.Parts {
			p := &sess.Draft.Parts[i]
			if p.Status == PartSent || len(p.Covers) == 0 {
				continue
			}
			if e.history.AllAnswered(sess.DialogID, p.Covers) {
				p.Status = PartSent
				p.Error = ""
			}
		}
	}
	if len(sess.Pending) > 0 {
		left := sess.Pending[:0]
		for _, msg := range sess.Pending {
			if e.history.IsAnswered(sess.DialogID, msg.ID) {
				continue
			}
			left = append(left, msg)
		}
		sess.Pending = left
	}
}

func (e *Engine) resumeLoadedSession(sess *DialogSession, now time.Time) {
	if sess.State == StateSending {
		// Already-sent parts were persisted as sent; only pending parts resume.
		sess.NextSendAt = now
		if !hasPartsWithStatus(sess.Draft, PartPending, PartFailed) {
			e.finishSendingLocked(sess, now)
		}
		return
	}
	if sess.State == StateDrafting || sess.State == StateCollecting {
		if len(sess.Pending) > 0 {
			deadline := sess.Deadline
			if deadline.IsZero() {
				deadline = now.Add(e.delayLocked(sess))
			}
			hint := ""
			if sess.Draft != nil {
				hint = sess.Draft.Hint
			}
			e.startDraftLocked(sess, now, hint, deadline, false)
			return
		}
		sess.State = StateIdle
		return
	}
	if sess.State == StateReady && sess.Draft == nil && len(sess.Pending) > 0 {
		e.startDraftLocked(sess, now, "", sess.Deadline, false)
		return
	}
	if sess.State == StateIdle && len(sess.Pending) > 0 {
		e.startDraftLocked(sess, now, "", now.Add(e.delayLocked(sess)), false)
	}
}

func hasPartsWithStatus(d *Draft, statuses ...string) bool {
	if d == nil {
		return false
	}
	for _, p := range d.Parts {
		for _, st := range statuses {
			if p.Status == st {
				return true
			}
		}
	}
	return false
}

// Close cancels draft/send workers and stops the engine ticker.
func (e *Engine) Close() {
	if e == nil {
		return
	}
	e.mu.Lock()
	for _, sess := range e.dialogs {
		if sess.draftCancel != nil {
			sess.draftCancel()
			sess.draftCancel = nil
		}
		if sess.sendCancel != nil {
			sess.sendCancel()
			sess.sendCancel = nil
		}
	}
	e.mu.Unlock()
	if e.rootCancel != nil {
		e.rootCancel()
	}
}

// Run starts the periodic timer ticker and blocks until ctx is cancelled.
func (e *Engine) Run(ctx context.Context) {
	interval := e.cfg.TickInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.Tick(ctx)
		}
	}
}

// delayLocked returns the effective delay for one dialog.
func (e *Engine) delayLocked(sess *DialogSession) time.Duration {
	if sess.DelayOverride > 0 {
		return time.Duration(sess.DelayOverride) * time.Second
	}
	return e.cfg.DefaultDelay
}

func (e *Engine) logf(format string, args ...any) {
	if e.log != nil {
		e.log.Printf(format, args...)
	}
}

func (e *Engine) emit(ev StreamEvent) {
	if e.hub != nil {
		e.hub.Emit(ev)
	}
}

func (e *Engine) emitStep(dialogID, step, message string, data map[string]any) {
	e.emit(StreamEvent{DialogID: dialogID, Type: "step", Step: step, Message: message, Data: data})
}

func (e *Engine) saveLocked(sess *DialogSession) {
	sess.UpdatedAt = e.clock.Now()
	if err := e.sessions.Save(sess); err != nil {
		e.logf("save session %s failed: %v", sess.DialogID, err)
	}
}

func clientMessageID(ev Event) string {
	if ev.Data.Message.ID > 0 {
		return strconv.FormatInt(ev.Data.Message.ID, 10)
	}
	if ev.EventID > 0 {
		return "ev:" + strconv.FormatInt(ev.EventID, 10)
	}
	return ""
}

// HandleEvent validates and accepts one platform event into the delayed
// pipeline. It is the path used when the engine is enabled.
func (e *Engine) HandleEvent(ctx context.Context, ev Event) error {
	if ev.Type != eventMessageAdd {
		return nil
	}
	msg := ev.Data.Message
	if msg.IsSystem {
		e.logf("skip event %d: system message", ev.EventID)
		return nil
	}
	if ev.Data.Bot.ID > 0 && msg.AuthorID == ev.Data.Bot.ID {
		e.logf("skip event %d: own message", ev.EventID)
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		e.logf("skip event %d: empty text", ev.EventID)
		return nil
	}
	dialogID := strings.TrimSpace(ev.Data.Chat.DialogID)
	if dialogID == "" {
		e.logf("skip event %d: no chat.dialogId", ev.EventID)
		return nil
	}
	msgID := clientMessageID(ev)
	if msgID == "" {
		e.logf("skip event %d: no message id", ev.EventID)
		return nil
	}
	if e.bridge.Seen != nil && !e.bridge.Seen.markSeen(messageKey(ev)) {
		e.logf("skip event %d: already processed", ev.EventID)
		return nil
	}
	if e.history.HasClient(dialogID, msgID) {
		e.logf("skip event %d: message %s already in dialog history", ev.EventID, msgID)
		return nil
	}

	if e.cfg.EventDebug {
		norm := normalizedEventForLogFor(ev, e.masker, e.bridge.dialogChannel(dialogID))
		rawKeys := rawDataKeys(ev.RawData)
		e.emitStep(dialogID, "event_debug", "normalized event: "+e.masker.Mask(mustJSON(norm))+" | raw keys: "+joinKeys(rawKeys, 80), map[string]any{
			"normalized_event": norm,
			"raw_data_keys":    rawKeys,
		})
	}

	now := e.clock.Now()
	entry := HistoryEntry{
		ID:       msgID,
		Role:     historyRoleClient,
		Text:     text,
		Time:     now,
		Status:   historyStatusUnanswered,
		EventID:  ev.EventID,
		Message:  msg.ID,
		AuthorID: msg.AuthorID,
	}
	if _, dup, err := e.history.AddClient(dialogID, entry); err != nil {
		return fmt.Errorf("save dialog history: %w", err)
	} else if dup {
		e.logf("skip event %d: message %s already stored", ev.EventID, msgID)
		return nil
	}

	e.emitStep(dialogID, "incoming", "incoming message: "+text, map[string]any{
		"message_id": msgID,
		"event_id":   ev.EventID,
		"user_id":    userIDFor(ev),
		"text":       text,
		"time":       now,
	})
	// Extracted context: only real decoded event fields, plus the local
	// answered-history window. History is displayed for the admin and is NOT
	// transferred to POST /chat until the context-transfer option is chosen.
	eventCtx := extractRequestContextFor(ev, e.masker, e.bridge.dialogChannel(dialogID))
	if e.bridge.AdminTestMode {
		e.bridge.rememberAdminIncoming(dialogID, userIDFor(ev), text, eventCtx)
	}
	historyCtx := e.history.AnsweredContext(dialogID, 20)
	e.emitStep(dialogID, "context", "extracted request context from event payload (listing/ad fields are not invented)", map[string]any{
		"event_context":            eventCtx,
		"history_context_messages": len(historyCtx),
		"history_context":          historyCtx,
		"history_transfer":         "not sent to /chat: /chat accepts only user_id, text, channel, lang, stream",
	})

	// Read-only DB context query, if a provider/path is configured.
	dbView := e.db.Query(ctx, DBContextRequest{DialogID: dialogID, UserID: userIDFor(ev), Text: text})
	msgDB := "DB context disabled"
	if dbView.Path != "" {
		msgDB = fmt.Sprintf("DB GET %s -> HTTP %d, result: %s", dbView.Path, dbView.StatusCode, dbView.Result)
		if dbView.Error != "" {
			msgDB = fmt.Sprintf("DB GET %s -> %s", dbView.Path, dbView.Error)
		}
	}
	e.emitStep(dialogID, "db_query", msgDB, map[string]any{"query": dbView})

	e.mu.Lock()
	sess := e.getOrCreateLocked(dialogID)
	sess.UserID = userIDFor(ev)
	if id, _ := eventCtx["autoload_id"].(string); strings.TrimSpace(id) != "" {
		sess.AutoloadID = strings.TrimSpace(id)
	}
	sess.Pending = append(sess.Pending, PendingMessage{
		ID: msgID, MessageID: msg.ID, EventID: ev.EventID, Text: text, Time: now,
	})
	sess.LastMessageAt = now
	sess.LastDBQueries = append([]DBQueryView{dbView}, sess.LastDBQueries...)
	if len(sess.LastDBQueries) > 10 {
		sess.LastDBQueries = sess.LastDBQueries[:10]
	}
	sess.UpdatedAt = now

	switch sess.State {
	case StateSending:
		// Current parts keep sending; the new message starts a separate batch
		// after the current draft finishes.
		sess.NextDeadline = now.Add(e.delayLocked(sess))
		e.saveLocked(sess)
		e.emitStep(dialogID, "state", "new message queued while reply parts are sending", map[string]any{
			"state": sess.State, "pending": len(sess.Pending), "next_deadline": sess.NextDeadline,
		})
	case StateHeld:
		if sess.Draft != nil {
			sess.Draft.Stale = true
			sess.Draft.AutoSendBlocked = true
			if sess.Draft.BlockReason == "" {
				sess.Draft.BlockReason = "stale_new_messages"
			}
		}
		e.saveLocked(sess)
		e.emitStep(dialogID, "state", "new message while held: draft kept and marked stale (never auto-sent)", map[string]any{
			"state": sess.State, "stale": true, "hold_reason": sess.HoldReason, "pending": len(sess.Pending),
		})
	default:
		// idle / collecting / drafting / ready: reset the timer and recreate
		// the draft for the whole unanswered batch.
		if sess.State == StateIdle || sess.State == StateReady || sess.State == StateCollecting || sess.State == StateDrafting {
			deadline := now.Add(e.delayLocked(sess))
			sess.State = StateCollecting
			sess.Held = false
			sess.HoldReason = ""
			sess.Deadline = deadline
			sess.SendNow = false
			e.startDraftLocked(sess, now, "", deadline, false)
		}
	}
	e.mu.Unlock()
	return nil
}

func (e *Engine) getOrCreateLocked(dialogID string) *DialogSession {
	if sess := e.dialogs[dialogID]; sess != nil {
		return sess
	}
	sess := &DialogSession{DialogID: dialogID, State: StateIdle}
	e.dialogs[dialogID] = sess
	return sess
}

// startDraftLocked cancels any draft generation in progress, discards the old
// draft and launches a new asynchronous generation for all pending messages.
func (e *Engine) startDraftLocked(sess *DialogSession, now time.Time, hint string, deadline time.Time, _ bool) {
	if sess.draftCancel != nil {
		sess.draftCancel()
		sess.draftCancel = nil
	}
	if sess.sendCancel != nil && sess.State != StateSending {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	if len(sess.Pending) == 0 {
		sess.Draft = nil
		sess.State = StateIdle
		sess.Deadline = time.Time{}
		e.saveLocked(sess)
		return
	}
	sess.Generation++
	gen := sess.Generation
	sess.State = StateDrafting
	sess.Held = false
	sess.HoldReason = ""
	sess.Draft = nil
	sess.Deadline = deadline
	if sess.Deadline.IsZero() {
		sess.Deadline = now.Add(e.delayLocked(sess))
	}
	sess.SendNow = false
	ctx, cancel := context.WithCancel(e.rootCtx)
	sess.draftCancel = cancel
	msgs := append([]PendingMessage(nil), sess.Pending...)
	userID := sess.UserID
	autoloadID := sess.AutoloadID
	e.saveLocked(sess)

	e.emitStep(sess.DialogID, "drafting", fmt.Sprintf("draft generation started (generation %d, %d unanswered message(s), %d part(s) scheduled by timer)", gen, len(msgs), len(splitCombinedQuestions(msgs))), map[string]any{
		"generation": gen,
		"state":      sess.State,
		"deadline":   sess.Deadline,
		"messages":   maskPending(msgs, e.masker),
		"hint":       hint,
	})
	go e.generateDraft(ctx, sess.DialogID, userID, gen, msgs, hint, deadline, autoloadID)
}

func maskPending(msgs []PendingMessage, m *Masker) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, msg := range msgs {
		text := msg.Text
		if m != nil {
			text = m.Mask(text)
		}
		out = append(out, map[string]any{"id": msg.ID, "text": text, "time": msg.Time})
	}
	return out
}

// Tick advances all timers that are due at clock.Now(). It is safe to call
// from a periodic goroutine and deterministic in tests with a fake clock.
func (e *Engine) Tick(ctx context.Context) {
	if e == nil {
		return
	}
	now := e.clock.Now()

	// Resume any loaded/queued drafts that have no active worker.
	e.mu.Lock()
	for _, sess := range e.dialogs {
		if sess.State == StateCollecting || (sess.State == StateDrafting && sess.draftCancel == nil) {
			if len(sess.Pending) > 0 {
				deadline := sess.Deadline
				if deadline.IsZero() {
					deadline = now.Add(e.delayLocked(sess))
				}
				e.startDraftLocked(sess, now, "", deadline, false)
			}
		} else if sess.State == StateIdle && len(sess.Pending) > 0 && sess.Draft == nil {
			e.startDraftLocked(sess, now, "", now.Add(e.delayLocked(sess)), false)
		}
	}
	e.mu.Unlock()

	// Send due parts. Each dialog sends at most one part per Tick call so the
	// configured gap and fake clocks are exact.
	for _, dialogID := range e.dialogIDs() {
		if ctx.Err() != nil {
			return
		}
		e.sendDuePart(ctx, dialogID, now)
	}
}

func (e *Engine) dialogIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.dialogs))
	for id := range e.dialogs {
		out = append(out, id)
	}
	return out
}

// entry into sending or no-op.
func (e *Engine) sendDuePart(ctx context.Context, dialogID string, now time.Time) {
	e.mu.Lock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		e.mu.Unlock()
		return
	}
	if sess.State == StateHeld || sess.draftCancel != nil {
		e.mu.Unlock()
		return
	}

	// Ready → sending can start only when the timer expired and every
	// automatic guard allows it. An explicit admin "send now" bypasses
	// manual-only/hold/edit/stale/rules guards.
	if sess.State == StateReady {
		if sess.Deadline.After(now) {
			e.mu.Unlock()
			return
		}
		d := sess.Draft
		allowed := sess.SendNow
		if !allowed {
			if e.settings.ManualOnly || sess.Held || d == nil || d.Edited || d.Stale || d.AutoSendBlocked || d.Interrupted {
				e.mu.Unlock()
				return
			}
		}
		if d == nil || len(d.Parts) == 0 {
			e.mu.Unlock()
			return
		}
		if !hasPartsWithStatus(d, PartPending, PartFailed) {
			e.mu.Unlock()
			return
		}
		if sess.sendingPartID != "" {
			e.mu.Unlock()
			return
		}
		// Starting the send session.
		sess.State = StateSending
		sess.NextSendAt = now
		e.saveLocked(sess)
		e.emitStep(dialogID, "state", "timer expired; sending started", map[string]any{
			"state": sess.State, "draft_id": d.ID, "parts": len(d.Parts), "send_now": sess.SendNow, "manual_only": e.settings.ManualOnly,
		})
	}

	if sess.State != StateSending {
		e.mu.Unlock()
		return
	}
	if sess.sendingPartID != "" {
		e.mu.Unlock()
		return
	}
	if sess.NextSendAt.After(now) {
		e.mu.Unlock()
		return
	}
	d := sess.Draft
	if d == nil {
		e.finishSendingLocked(sess, now)
		e.saveLocked(sess)
		e.mu.Unlock()
		return
	}
	partIdx := -1
	for i := range d.Parts {
		if d.Parts[i].Status == PartPending || d.Parts[i].Status == PartFailed {
			partIdx = i
			break
		}
	}
	if partIdx < 0 {
		e.finishSendingLocked(sess, now)
		e.saveLocked(sess)
		e.mu.Unlock()
		return
	}
	part := &d.Parts[partIdx]
	channel := e.bridge.dialogChannel(dialogID)
	if _, policyBlocked := enforceChannelPolicy(channel, part.Text); policyBlocked {
		// Final fail-closed guard: even an explicit SendNow or an admin edit
		// must not put a non-avito.ru link into an Avito dialog.
		part.Status = PartFailed
		part.Error = "ссылка на сторонний ресурс запрещена в чате Авито"
		part.AutoBlocked = true
		found := false
		for _, v := range part.Violations {
			if v.RuleID == "avito-link-policy" {
				found = true
				break
			}
		}
		if !found {
			part.Violations = append(part.Violations, rules.Violation{
				RuleID: "avito-link-policy", Severity: rules.BotSeverityHard, Type: "channel_policy",
				Explanation: "В чате Авито разрешены только ссылки на avito.ru",
				Detail:      "в тексте найдена ссылка на сторонний ресурс или домен",
			})
		}
		sess.State = StateHeld
		sess.Held = true
		sess.HoldReason = BlockRules
		sess.NextSendAt = time.Time{}
		sess.SendNow = false
		sess.LastError = part.Error
		draftID := d.ID
		partIDCopy := part.ID
		partIndexCopy := part.Index
		partSourceCopy := part.Source
		partQuestionCopy := part.Question
		textCopy := part.Text
		dialogUserID := sess.UserID
		e.saveLocked(sess)
		e.emitStep(dialogID, "send_blocked", fmt.Sprintf("part %d not sent: channel policy forbids non-Avito links in dialog %s", partIndexCopy, dialogID), map[string]any{
			"draft_id": draftID, "part_id": partIDCopy, "index": partIndexCopy, "channel": channel, "rule": "avito-link-policy",
		})
		e.mu.Unlock()
		e.alertAdmin(ctx, AdminAlert{
			Kind: "hard_blocked", DialogID: dialogID, Channel: channel, UserID: dialogUserID,
			Source: partSourceCopy, Question: partQuestionCopy, Draft: textCopy, Violations: []rules.Violation{{
				RuleID: "avito-link-policy", Severity: rules.BotSeverityHard, Type: "channel_policy",
				Explanation: "В чате Авито разрешены только ссылки на avito.ru",
				Detail:      "в тексте найдена ссылка на сторонний ресурс или домен",
			}},
		})
		return
	}
	part.Status = PartSending
	part.Error = ""
	sess.sendingPartID = part.ID
	sess.sendingToken++
	token := sess.sendingToken
	partID := part.ID
	text := part.Text
	photos := append([]string(nil), part.Photos...)
	draftID := d.ID
	partIndex := part.Index
	question := part.Question
	source := part.Source
	userID := sess.UserID
	// Hold cancels this context, aborting the in-flight API call.
	sendCtx, partCancel := context.WithCancel(e.rootCtx)
	sess.sendCancel = partCancel
	_ = token
	e.saveLocked(sess)
	e.emitStep(dialogID, "send_part", fmt.Sprintf("sending part %d/%d (draft %s)", partIndex, len(d.Parts), draftID), map[string]any{
		"draft_id": draftID, "part_id": partID, "index": partIndex, "text": text, "photos": len(photos),
	})
	e.mu.Unlock()

	sendErr := error(nil)
	hasText := strings.TrimSpace(text) != ""
	if hasText {
		sendErr = e.bridge.sendWithMeta(sendCtx, dialogID, text, adminSendMeta{
			UserID: userID, Source: source, Question: question,
		})
	}
	photoSent, photoFailed := 0, 0
	if sendErr == nil && len(photos) > 0 {
		e.emitStep(dialogID, "send_photos", fmt.Sprintf("uploading %d photo(s) for part %d", len(photos), partIndex), map[string]any{
			"draft_id": draftID, "part_id": partID, "index": partIndex, "photos": len(photos),
		})
		photoSent, photoFailed = e.bridge.sendPhotos(sendCtx, dialogID, photos)
		e.emitStep(dialogID, "sent_photos", fmt.Sprintf("part %d photos uploaded: %d, failed/skipped: %d", partIndex, photoSent, photoFailed), map[string]any{
			"draft_id": draftID, "part_id": partID, "index": partIndex, "photos_sent": photoSent, "photos_failed": photoFailed,
		})
	}
	// A photo-only batch part carries no text; if a hold interrupts its upload
	// it is cancelled (resume will retry only the photos not in the journal).
	// A text part is reconciled as sent once its text was delivered, while the
	// interrupted photos are simply not retried on resume.
	photoBatchInterrupted := !hasText && sendCtx.Err() != nil

	e.mu.Lock()
	sess = e.dialogs[dialogID]
	if sess == nil {
		e.mu.Unlock()
		return
	}
	d = sess.Draft
	var partNow *DraftPart
	if d != nil {
		for i := range d.Parts {
			if d.Parts[i].ID == partID {
				partNow = &d.Parts[i]
				break
			}
		}
	}
	if partNow == nil || sess.sendingPartID != partID {
		e.mu.Unlock()
		return
	}
	sess.sendingPartID = ""
	if sendErr == nil && !photoBatchInterrupted {
		doneAt := e.clock.Now()
		partNow.Status = PartSent
		partNow.SentAt = &doneAt
		partNow.Error = ""
		covers := e.answeredCoversLocked(sess, d)
		if hasText {
			role := historyRoleBot
			if partNow.EditedByAdmin {
				role = historyRoleAdmin
			}
			replyEntry := HistoryEntry{
				ID:      fmt.Sprintf("%s-%s", d.ID, partNow.ID),
				Role:    role,
				Text:    text,
				Time:    doneAt,
				Status:  historyStatusAnswered,
				DraftID: d.ID,
				PartID:  partNow.ID,
			}
			if err := e.history.AddReply(dialogID, replyEntry, covers); err != nil {
				e.logf("save reply history for dialog %s failed: %v", dialogID, err)
			}
		}
		e.removeAnsweredPendingLocked(sess, d.Hint)
		if hasText && e.bridge.Learn != nil {
			e.bridge.Learn.Record(Turn{
				Time: doneAt, UserID: sess.UserID, DialogID: dialogID,
				Text: partNow.Question, Reply: partNow.Text, Source: partNow.Source, Terms: partNow.Terms,
			})
		}
		e.emitStep(dialogID, "sent", fmt.Sprintf("part %d sent (%d/%d)", partNow.Index, countSent(d), len(d.Parts)), map[string]any{
			"draft_id": d.ID, "part_id": partNow.ID, "status": partNow.Status, "text": text, "covers": covers,
			"photos_expected": len(photos), "photos_sent": photoSent, "photos_failed": photoFailed,
		})
		if hasPartsWithStatus(d, PartPending, PartFailed) {
			if sess.State == StateSending {
				sess.NextSendAt = doneAt.Add(e.cfg.SendGap)
			}
			e.saveLocked(sess)
		} else {
			if sess.State == StateSending {
				e.finishSendingLocked(sess, doneAt)
			}
			e.saveLocked(sess)
		}
	} else {
		// A hold/cancel during the in-flight call leaves the part cancelled.
		if partNow.Status == PartCancelled || sess.State == StateHeld {
			if partNow.Status == PartSending {
				partNow.Status = PartCancelled
			}
			cancelErr := sendErr
			if cancelErr == nil {
				cancelErr = context.Canceled
			}
			e.saveLocked(sess)
			e.emitStep(dialogID, "send_cancelled", fmt.Sprintf("send of part %d cancelled: %v", partNow.Index, cancelErr), map[string]any{
				"draft_id": d.ID, "part_id": partNow.ID, "error": cancelErr.Error(),
			})
		} else {
			partNow.Status = PartFailed
			partNow.Error = sendErr.Error()
			sess.State = StateHeld
			sess.Held = true
			sess.HoldReason = BlockSendFailed
			sess.NextSendAt = time.Time{}
			sess.SendNow = false
			sess.LastError = sendErr.Error()
			e.saveLocked(sess)
			e.emitStep(dialogID, "send_failed", fmt.Sprintf("send of part %d failed; draft held, auto-send disabled", partNow.Index), map[string]any{
				"draft_id": d.ID, "part_id": partNow.ID, "error": sendErr.Error(),
			})
			e.alertAdmin(ctx, AdminAlert{
				Kind: "send_failed", DialogID: dialogID, Channel: channel,
				UserID: sess.UserID, Source: partNow.Source, Question: question,
				Draft: text, Err: sendErr.Error(),
			})
		}
	}
	if sess.sendCancel != nil {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	e.mu.Unlock()
}

func countSent(d *Draft) int {
	if d == nil {
		return 0
	}
	n := 0
	for _, p := range d.Parts {
		if p.Status == PartSent {
			n++
		}
	}
	return n
}

// answeredCoversLocked returns client message ids for which every draft part
// covering them has now been sent. It also returns ids still waiting.
func (e *Engine) answeredCoversLocked(sess *DialogSession, d *Draft) []string {
	if d == nil || len(d.Parts) == 0 || len(sess.Pending) == 0 {
		return nil
	}
	// For each pending message, look at all parts whose Covers include it.
	answered := make([]string, 0, len(sess.Pending))
	for _, msg := range sess.Pending {
		covered := false
		allSent := true
		for _, part := range d.Parts {
			if containsString(part.Covers, msg.ID) {
				covered = true
				if part.Status != PartSent {
					allSent = false
					break
				}
			}
		}
		if covered && allSent {
			answered = append(answered, msg.ID)
		}
	}
	return answered
}

func (e *Engine) removeAnsweredPendingLocked(sess *DialogSession, _ string) {
	d := sess.Draft
	if d == nil {
		return
	}
	answered := make(map[string]struct{})
	for _, msg := range sess.Pending {
		covered := false
		allSent := true
		for _, part := range d.Parts {
			if containsString(part.Covers, msg.ID) {
				covered = true
				if part.Status != PartSent {
					allSent = false
					break
				}
			}
		}
		if covered && allSent {
			answered[msg.ID] = struct{}{}
		}
	}
	if len(answered) == 0 {
		return
	}
	left := sess.Pending[:0]
	for _, msg := range sess.Pending {
		if _, ok := answered[msg.ID]; !ok {
			left = append(left, msg)
		}
	}
	sess.Pending = left
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// finishSendingLocked moves a dialog out of sending and starts a queued batch
// if new client messages arrived during sending.
func (e *Engine) finishSendingLocked(sess *DialogSession, now time.Time) {
	if sess.sendCancel != nil {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	sess.sendingPartID = ""
	sess.SendNow = false
	if sess.State == StateHeld {
		return
	}
	if len(sess.Pending) > 0 {
		deadline := sess.NextDeadline
		if deadline.IsZero() {
			deadline = now.Add(e.delayLocked(sess))
		}
		sess.NextDeadline = time.Time{}
		sess.State = StateCollecting
		e.startDraftLocked(sess, now, "", deadline, false)
		e.emitStep(sess.DialogID, "state", "current draft finished; queued messages start a new delayed batch", map[string]any{
			"state": StateDrafting, "pending": len(sess.Pending), "deadline": deadline,
		})
		return
	}
	sess.State = StateIdle
	sess.Deadline = time.Time{}
	sess.NextDeadline = time.Time{}
	sess.NextSendAt = time.Time{}
	sess.Held = false
	sess.HoldReason = ""
	e.emitStep(sess.DialogID, "state", "all parts sent; dialog idle", map[string]any{"state": StateIdle})
}

func (e *Engine) generateDraft(ctx context.Context, dialogID, userID string, gen int64, msgs []PendingMessage, hint string, deadline time.Time, autoloadID string) {
	units := splitCombinedQuestions(msgs)
	draftID := fmt.Sprintf("draft-%d", gen)
	draft := &Draft{ID: draftID, CreatedAt: e.clock.Now(), Hint: hint, RulesChecked: true}

	fail := func(err error) {
		e.applyDraftFailure(dialogID, gen, draftID, err.Error())
	}
	if len(units) == 0 {
		fail(errors.New("no question text to draft"))
		return
	}
	channel := e.bridge.dialogChannel(dialogID)
	profile := e.bridge.Rules.For(dialogID, channel)
	parts := make([]DraftPart, 0, len(units))
	needsAdmin := false
	adminReason := ""
	for i, unit := range units {
		if ctx.Err() != nil {
			return
		}
		part := DraftPart{
			Index:    i + 1,
			Question: unit.Text,
			Status:   PartPending,
			Covers:   append([]string(nil), unit.Covers...),
		}
		e.emitStep(dialogID, "draft_question", fmt.Sprintf("POST /chat for question part %d/%d: %s", i+1, len(units), unit.Text), map[string]any{
			"generation": gen, "index": i + 1, "question": unit.Text, "covers": unit.Covers, "channel": channel,
		})
		ans, err := e.bridge.answerWithHintAutoload(ctx, e.bridge.DB, userID, dialogID, channel, profile, unit.Text, hint, autoloadID)
		reply, source, terms := ans.Text, ans.Source, ans.Terms
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fail(fmt.Errorf("part %d: %w", i+1, err))
			return
		}
		if ctx.Err() != nil {
			return
		}
		if ans.NeedsAdmin && strings.TrimSpace(reply) == "" {
			// The product could not be determined from the autoload ID: do not
			// prepare a draft automatically, show the administrator the reason.
			e.handoffAdminWithoutDraft(ctx, dialogID, userID, channel, unit.Text, ans.AdminReason, gen)
			return
		}
		reply = strings.TrimSpace(reply)
		if reply == "" {
			e.emitStep(dialogID, "draft_question", fmt.Sprintf("part %d returned empty answer; skipped", i+1), map[string]any{
				"generation": gen, "index": i + 1, "question": unit.Text,
			})
			continue
		}
		part.Text = reply
		part.Source = source
		part.Terms = termNames(terms)
		part.Photos = append([]string(nil), ans.Photos...)
		if ans.NeedsAdmin {
			// The answer must be handed to an administrator (for example, a
			// Bazon photo request whose product card could not be identified).
			// No photos are sent or guessed and auto-send stays blocked.
			needsAdmin = true
			if strings.TrimSpace(ans.AdminReason) != "" {
				adminReason = ans.AdminReason
			}
			part.Photos = nil
			part.AutoBlocked = true
		}
		if e.bridge.Learn != nil {
			e.bridge.Learn.RecordCandidates(userID, unit.Text, terms)
		}
		e.applyRulesToPart(ctx, dialogID, userID, profile, &part, hint)
		if ctx.Err() != nil {
			return
		}
		// Split photos into batches. The first batch stays on the text part;
		// every additional batch becomes its own visible draft part, so the
		// engine sends it as a separate message after SEND_GAP_S and an admin
		// hold cancels the remaining batches like any other part.
		batches := e.photoBatches(part.Photos, part.AutoBlocked)
		if len(batches) == 0 {
			parts = append(parts, part)
			continue
		}
		part.Photos = append([]string(nil), batches[0]...)
		parts = append(parts, part)
		for _, batch := range batches[1:] {
			parts = append(parts, DraftPart{
				Question: unit.Text,
				Text:     "",
				Source:   part.Source,
				Terms:    append([]string(nil), part.Terms...),
				Photos:   append([]string(nil), batch...),
				Status:   PartPending,
				Covers:   append([]string(nil), unit.Covers...),
			})
		}
	}
	if len(parts) == 0 {
		fail(errors.New("chatbot returned no draft text"))
		return
	}
	for i := range parts {
		parts[i].Index = i + 1
		parts[i].ID = fmt.Sprintf("p%d-%d", gen, partialIndex(i+1))
	}
	draft.Parts = parts
	draft.Violations = collectDraftViolations(parts)
	textParts := draftTextPartCount(parts)
	if reason := draftBlockReason(parts, textParts > e.cfg.MaxParts); reason != "" {
		draft.AutoSendBlocked = true
		draft.BlockReason = reason
	}
	if needsAdmin {
		draft.AutoSendBlocked = true
		if draft.BlockReason != BlockTooManyParts {
			draft.BlockReason = BlockNeedsAdmin
		}
	}
	if textParts > e.cfg.MaxParts {
		draft.BlockReason = BlockTooManyParts
		draft.AutoSendBlocked = true
		e.emitStep(dialogID, "rules_check", fmt.Sprintf("draft has %d parts, maximum is %d: auto-send blocked, draft sent to admin", textParts, e.cfg.MaxParts), map[string]any{
			"draft_id": draftID, "parts": textParts, "max_parts": e.cfg.MaxParts, "blocked": true,
		})
		e.alertAdmin(ctx, AdminAlert{
			Kind: "too_many_parts", DialogID: dialogID, Channel: channel,
			UserID: userID, Source: "draft", Question: draftQuestionText(draft),
			Draft: draftPlainText(draft),
		})
	}
	if needsAdmin {
		e.emitStep(dialogID, "needs_admin", "draft handed to administrator instead of auto-send: "+adminReason, map[string]any{
			"draft_id": draftID, "reason": adminReason, "blocked": true,
		})
		e.alertAdmin(ctx, AdminAlert{
			Kind: "needs_admin", DialogID: dialogID, Channel: channel,
			UserID: userID, Source: "bazon", Question: draftQuestionText(draft),
			Draft: draftPlainText(draft), Err: adminReason,
		})
	}
	if ctx.Err() != nil {
		return
	}
	e.applyDraft(ctx, dialogID, gen, draft, deadline)
}

func partialIndex(i int) int { return i }

// draftTextPartCount counts the logical message parts (parts with text); the
// extra photo-only batch parts do not count towards MaxParts.
func draftTextPartCount(parts []DraftPart) int {
	n := 0
	for _, p := range parts {
		if strings.TrimSpace(p.Text) != "" {
			n++
		}
	}
	return n
}

// photoBatches splits a part's photo URLs into batches of the configured
// PHOTO_BATCH_SIZE. Blocked/handed-to-admin parts never get photo batches.
func (e *Engine) photoBatches(photos []string, blocked bool) [][]string {
	if blocked || len(photos) == 0 {
		return nil
	}
	size := e.cfg.PhotoBatchSize
	if size < 1 || size > 10 {
		size = 9
	}
	out := make([][]string, 0, (len(photos)+size-1)/size)
	for start := 0; start < len(photos); start += size {
		end := start + size
		if end > len(photos) {
			end = len(photos)
		}
		out = append(out, append([]string(nil), photos[start:end]...))
	}
	return out
}

func draftPlainText(d *Draft) string {
	if d == nil {
		return ""
	}
	parts := make([]string, 0, len(d.Parts))
	for _, p := range d.Parts {
		if strings.TrimSpace(p.Text) != "" {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// draftQuestionText lists the client questions covered by a draft, keeping
// their order and dropping repeats (photo batch parts repeat the same question).
func draftQuestionText(d *Draft) string {
	if d == nil {
		return ""
	}
	seen := make(map[string]struct{}, len(d.Parts))
	out := make([]string, 0, len(d.Parts))
	for _, p := range d.Parts {
		q := strings.TrimSpace(p.Question)
		if q == "" {
			continue
		}
		if _, dup := seen[q]; dup {
			continue
		}
		seen[q] = struct{}{}
		out = append(out, q)
	}
	return strings.Join(out, "\n")
}

// pendingQuestionText lists unanswered client messages for alerts emitted
// before a draft exists (generation failure).
func pendingQuestionText(pending []PendingMessage) string {
	out := make([]string, 0, len(pending))
	for _, p := range pending {
		if q := strings.TrimSpace(p.Text); q != "" {
			out = append(out, q)
		}
	}
	return strings.Join(out, "\n")
}

func collectDraftViolations(parts []DraftPart) []rules.Violation {
	var all []rules.Violation
	for _, p := range parts {
		all = append(all, p.Violations...)
	}
	return all
}

func draftBlockReason(parts []DraftPart, tooMany bool) string {
	if tooMany {
		return BlockTooManyParts
	}
	hasReview := false
	hasBlock := false
	for _, p := range parts {
		for _, v := range p.Violations {
			if v.Severity == rules.BotSeverityHard {
				return BlockRules
			}
			hasReview = true
		}
		if p.AutoBlocked && len(p.Violations) == 0 {
			hasBlock = true
		}
	}
	if hasBlock {
		return BlockRules
	}
	if hasReview {
		return BlockReview
	}
	return ""
}

// applyRulesToPart checks a generated part and, for hard violations, makes one
// regeneration attempt through the same chatbot. Violations always remain on
// the part for the admin panel and block auto-send.
func (e *Engine) applyRulesToPart(ctx context.Context, dialogID, userID string, profile rules.Profile, part *DraftPart, hint string) {
	channel := e.bridge.dialogChannel(dialogID)
	d := draftForRules{
		userID: userID, dialogID: dialogID, channel: channel,
		question: part.Question, draft: part.Text, source: part.Source, profile: profile,
	}
	violations, err := e.bridge.checkDraft(d)
	if err != nil {
		v := rules.Violation{
			RuleID: "rule-check-error", Severity: rules.BotSeverityHard, Type: "rule_error",
			Explanation: "Проверка правил не выполнена, автоотправка заблокирована", Detail: e.masker.Mask(err.Error()),
		}
		// Photos belong to the original generated card/reply; a blocked or
		// regenerated part must never carry stale photos into a later SendNow.
		part.Photos = nil
		part.Violations = []rules.Violation{v}
		part.AutoBlocked = true
		e.emitStep(dialogID, "rules_check", fmt.Sprintf("part %d rule check error: %s", part.Index, err.Error()), map[string]any{
			"index": part.Index, "question": part.Question, "violations": part.Violations, "blocked": true,
		})
		e.alertAdmin(ctx, AdminAlert{
			Kind: "rule_error", DialogID: dialogID, Channel: channel, UserID: userID,
			Source: part.Source, Question: part.Question, Draft: part.Text,
			Err: err.Error(), Violations: []rules.Violation{v},
		})
		return
	}
	hard, _ := splitViolations(violations)
	regenFailure := ""
	if len(hard) > 0 {
		// One automatic regeneration, exactly like the immediate path.
		regen, regenErr := e.bridge.regenerateDraft(ctx, d, hard)
		if regenErr == nil && strings.TrimSpace(regen) != "" {
			d.draft = strings.TrimSpace(regen)
			part.Text = d.draft
			// A regenerated reply is new text, not the Bazon card answer; the
			// photos belonged to the replaced draft and must not be attached.
			part.Photos = nil
			recheck, recheckErr := e.bridge.checkDraft(d)
			if recheckErr != nil {
				part.Photos = nil
				recheckViolation := rules.Violation{
					RuleID: "rule-check-error", Severity: rules.BotSeverityHard, Type: "rule_error",
					Explanation: "Повторная проверка правил не выполнена", Detail: e.masker.Mask(recheckErr.Error()),
				}
				part.Violations = append(append([]rules.Violation(nil), violations...), recheckViolation)
				part.AutoBlocked = true
				e.emitStep(dialogID, "rules_check", fmt.Sprintf("part %d regeneration rule check error", part.Index), map[string]any{
					"index": part.Index, "question": part.Question, "violations": part.Violations, "blocked": true,
				})
				e.alertAdmin(ctx, AdminAlert{
					Kind: "rule_error", DialogID: dialogID, Channel: channel, UserID: userID,
					Source: part.Source, Question: part.Question, Draft: part.Text,
					Err: recheckErr.Error(), Violations: append([]rules.Violation(nil), part.Violations...),
				})
				return
			}
			violations = recheck
		} else if regenErr != nil {
			regenFailure = regenErr.Error()
			e.emitStep(dialogID, "rules_check", fmt.Sprintf("part %d regeneration failed: %v", part.Index, regenErr), map[string]any{
				"index": part.Index, "question": part.Question, "violations": violations, "blocked": true,
			})
		}
	}
	part.Violations = violations
	hardNow, reviewNow := splitViolations(violations)
	if len(hardNow) > 0 || len(reviewNow) > 0 {
		part.AutoBlocked = true
		part.Photos = nil
	}
	if len(hardNow) > 0 {
		e.alertAdmin(ctx, AdminAlert{
			Kind: "hard_blocked", DialogID: dialogID, Channel: channel,
			UserID: userID, Source: part.Source, Question: part.Question,
			Draft: part.Text, Violations: violations, Err: regenFailure,
		})
	} else if len(reviewNow) > 0 {
		e.alertAdmin(ctx, AdminAlert{
			Kind: "review_required", DialogID: dialogID, Channel: channel,
			UserID: userID, Source: part.Source, Question: part.Question,
			Draft: part.Text, Violations: reviewNow,
		})
	}
	blocked := len(hardNow) > 0 || len(reviewNow) > 0
	msg := fmt.Sprintf("part %d rules check: %d violation(s), auto-send blocked=%v", part.Index, len(violations), blocked)
	if !blocked {
		msg = fmt.Sprintf("part %d rules check: OK (no violations)", part.Index)
	}
	e.emitStep(dialogID, "rules_check", msg, map[string]any{
		"index": part.Index, "question": part.Question, "draft": part.Text,
		"violations": violations, "blocked": blocked, "hard": len(hardNow), "review": len(reviewNow),
	})
}

func (e *Engine) alertAdmin(ctx context.Context, alert AdminAlert) {
	if e.bridge != nil {
		e.bridge.alertAdmin(ctx, alert)
	}
	if alert.Kind != "" {
		e.emitStep(alert.DialogID, "alert", formatAdminAlert(alert), map[string]any{
			"kind": alert.Kind, "source": alert.Source, "violations": alert.Violations, "error": alert.Err, "draft": alert.Draft,
		})
	}
}

func (e *Engine) applyDraftFailure(dialogID string, gen int64, draftID, errMsg string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil || sess.Generation != gen {
		return
	}
	sess.draftCancel = nil
	sess.Draft = &Draft{
		ID: draftID, CreatedAt: e.clock.Now(), RulesChecked: true,
		AutoSendBlocked: true, BlockReason: BlockGeneration, Error: errMsg,
	}
	sess.State = StateHeld
	sess.Held = true
	sess.HoldReason = BlockGeneration
	sess.Deadline = time.Time{}
	sess.LastError = errMsg
	question := pendingQuestionText(sess.Pending)
	e.saveLocked(sess)
	e.emitStep(dialogID, "draft_failed", "draft generation failed: "+errMsg, map[string]any{
		"draft_id": draftID, "error": errMsg, "state": sess.State,
	})
	e.alertAdmin(context.Background(), AdminAlert{
		Kind: "rule_error", DialogID: dialogID, Channel: channelBitrix,
		UserID: sess.UserID, Question: question, Err: errMsg,
	})
}

// handoffAdminWithoutDraft holds the dialog for an administrator without
// creating a draft. Used when the chat's autoload ID cannot be mapped to a
// Bazon product card, so no automatic draft may be prepared.
func (e *Engine) handoffAdminWithoutDraft(ctx context.Context, dialogID, userID, channel, question, reason string, gen int64) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "товар по ID автозагрузки не определён"
	}
	e.mu.Lock()
	sess := e.dialogs[dialogID]
	if sess == nil || sess.Generation != gen {
		e.mu.Unlock()
		return
	}
	sess.draftCancel = nil
	sess.Draft = nil
	sess.State = StateHeld
	sess.Held = true
	sess.HoldReason = BlockNeedsAdmin
	sess.Deadline = time.Time{}
	sess.SendNow = false
	sess.LastError = reason
	e.saveLocked(sess)
	e.mu.Unlock()
	e.emitStep(dialogID, "needs_admin", "draft not prepared: "+reason, map[string]any{
		"reason": reason, "blocked": true, "draft_prepared": false,
	})
	e.alertAdmin(ctx, AdminAlert{
		Kind: "needs_admin", DialogID: dialogID, Channel: channel,
		UserID: userID, Source: "bazon", Question: question, Err: reason,
	})
}

func (e *Engine) applyDraft(ctx context.Context, dialogID string, gen int64, draft *Draft, deadline time.Time) {
	e.mu.Lock()
	sess := e.dialogs[dialogID]
	if sess == nil || sess.Generation != gen {
		e.mu.Unlock()
		return
	}
	sess.draftCancel = nil
	sess.Draft = draft
	now := e.clock.Now()
	if deadline.IsZero() {
		deadline = sess.Deadline
	}
	if sess.SendNow {
		// Explicit send now: stay ready and let Tick send immediately.
		sess.State = StateReady
		sess.Held = false
		sess.HoldReason = ""
		sess.Deadline = now
	} else if draft.AutoSendBlocked {
		sess.State = StateHeld
		sess.Held = true
		sess.HoldReason = draft.BlockReason
		sess.Deadline = time.Time{}
	} else {
		sess.State = StateReady
		sess.Held = false
		sess.HoldReason = ""
		if deadline.IsZero() {
			deadline = now.Add(e.delayLocked(sess))
		}
		sess.Deadline = deadline
	}
	e.saveLocked(sess)
	parts := make([]map[string]any, 0, len(draft.Parts))
	for _, p := range draft.Parts {
		parts = append(parts, map[string]any{
			"id": p.ID, "index": p.Index, "question": p.Question, "text": p.Text,
			"source": p.Source, "status": p.Status, "violations": p.Violations,
			"auto_blocked": p.AutoBlocked, "covers": p.Covers,
		})
	}
	msg := fmt.Sprintf("draft %s ready: %d part(s), state=%s", draft.ID, len(draft.Parts), sess.State)
	if draft.AutoSendBlocked {
		msg = fmt.Sprintf("draft %s BLOCKED (%s): %d part(s), state=%s", draft.ID, draft.BlockReason, len(draft.Parts), sess.State)
	}
	e.emitStep(dialogID, "draft_ready", msg, map[string]any{
		"draft_id": draft.ID, "state": sess.State, "parts": parts,
		"auto_send_blocked": draft.AutoSendBlocked, "block_reason": draft.BlockReason,
		"violations": draft.Violations, "deadline": sess.Deadline, "hold_reason": sess.HoldReason,
	})
	e.mu.Unlock()
}

// ---- Admin actions and panel snapshot ----

// Hold stops automatic sending. During sending it cancels every not-yet-sent
// part. The current draft stays visible.
func (e *Engine) Hold(dialogID string) error {
	dialogID = strings.TrimSpace(dialogID)
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		return fmt.Errorf("dialog %q not found", dialogID)
	}
	now := e.clock.Now()
	wasSending := sess.State == StateSending
	if sess.draftCancel != nil {
		sess.draftCancel()
		sess.draftCancel = nil
	}
	if sess.sendCancel != nil {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	if wasSending || sess.sendingPartID != "" {
		if sess.Draft != nil {
			cancelled := 0
			for i := range sess.Draft.Parts {
				p := &sess.Draft.Parts[i]
				if p.Status == PartPending || p.Status == PartFailed {
					p.Status = PartCancelled
					cancelled++
				} else if p.Status == PartSending {
					// Keep the in-flight part id: its goroutine/result still has
					// to reconcile an actual successful send. Marking it
					// cancelled lets a cancelled request stay unsent.
					p.Status = PartCancelled
					cancelled++
				}
			}
			if cancelled > 0 {
				sess.Draft.Interrupted = true
				if sess.Draft.BlockReason == "" {
					sess.Draft.BlockReason = "interrupted"
				}
			}
			if sess.Draft.Stale || cancelled > 0 {
				sess.Draft.AutoSendBlocked = true
			}
		}
	}
	sess.State = StateHeld
	sess.Held = true
	if sess.HoldReason == "" || sess.HoldReason == BlockSendFailed || sess.HoldReason == BlockRules || sess.HoldReason == BlockReview || sess.HoldReason == BlockTooManyParts {
		sess.HoldReason = "admin_hold"
	}
	if wasSending {
		sess.HoldReason = "admin_hold"
	}
	sess.SendNow = false
	sess.NextSendAt = time.Time{}
	sess.Deadline = time.Time{}
	sess.UpdatedAt = now
	e.saveLocked(sess)
	e.emitStep(dialogID, "held", "admin hold: auto-send disabled; unsent parts cancelled if sending was in progress", map[string]any{
		"state": sess.State, "hold_reason": sess.HoldReason, "interrupted": wasSending,
	})
	return nil
}

// Resume re-enables auto-send after a plain hold. An edited draft or one with
// new stale messages is not auto-sent: stale batches regenerate; edited/rules-
// blocked drafts stay held until SendNow or Regenerate. A draft interrupted
// during sending resumes only its unsent parts, so already-sent parts are
// never sent again.
func (e *Engine) Resume(dialogID string) error {
	dialogID = strings.TrimSpace(dialogID)
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		return fmt.Errorf("dialog %q not found", dialogID)
	}
	now := e.clock.Now()
	sess.Held = false
	d := sess.Draft
	if d != nil && d.Stale && len(sess.Pending) > 0 {
		sess.HoldReason = ""
		deadline := now.Add(e.delayLocked(sess))
		if !sess.LastMessageAt.IsZero() {
			deadline = sess.LastMessageAt.Add(e.delayLocked(sess))
		}
		e.emitStep(dialogID, "state", "resume: stale draft will be regenerated from unanswered messages", map[string]any{
			"state": StateDrafting, "deadline": deadline,
		})
		e.startDraftLocked(sess, now, "", deadline, false)
		return nil
	}
	if d != nil && d.Interrupted {
		if d.Edited || draftHasRuleBlock(d) {
			sess.State = StateHeld
			sess.Held = true
			if sess.HoldReason == "" || sess.HoldReason == "admin_hold" {
				sess.HoldReason = d.BlockReason
			}
			e.saveLocked(sess)
			e.emitStep(dialogID, "state", "resume kept interrupted draft held: edited or blocked drafts require send now or regenerate", map[string]any{
				"state": sess.State, "hold_reason": sess.HoldReason,
			})
			return nil
		}
		// Stop during sending cancelled the unsent parts. Resume only those;
		// parts already marked sent stay sent and are never re-sent.
		sendable := 0
		for i := range d.Parts {
			p := &d.Parts[i]
			if p.Status == PartCancelled || p.Status == PartFailed {
				p.Status = PartPending
				p.Error = ""
			}
			if p.Status == PartPending {
				sendable++
			}
		}
		d.Interrupted = false
		d.AutoSendBlocked = false
		d.BlockReason = ""
		sess.HoldReason = ""
		if sendable == 0 {
			sess.State = StateIdle
			sess.Deadline = time.Time{}
			sess.NextSendAt = time.Time{}
			e.saveLocked(sess)
			e.emitStep(dialogID, "state", "resume: all parts were already sent; dialog idle", map[string]any{"state": sess.State})
			return nil
		}
		sess.State = StateReady
		sess.Deadline = now
		sess.NextSendAt = now
		e.saveLocked(sess)
		e.emitStep(dialogID, "state", "resumed: sending remaining unsent parts only", map[string]any{
			"state": sess.State, "remaining_parts": sendable,
		})
		return nil
	}
	if d != nil && (d.Edited || d.AutoSendBlocked) {
		// Edit and rule blocks intentionally survive a plain resume.
		sess.State = StateHeld
		sess.Held = true
		if d.Edited {
			sess.HoldReason = "edited_requires_send_now_or_regenerate"
		} else if sess.HoldReason == "" {
			sess.HoldReason = d.BlockReason
		}
		e.saveLocked(sess)
		e.emitStep(dialogID, "state", "resume kept draft held: edited or auto-send-blocked drafts require send now or regenerate", map[string]any{
			"state": sess.State, "hold_reason": sess.HoldReason, "edited": d.Edited, "auto_send_blocked": d.AutoSendBlocked,
		})
		return nil
	}
	if d == nil {
		deadline := sess.Deadline
		if deadline.IsZero() || deadline.Before(now) {
			deadline = now.Add(e.delayLocked(sess))
		}
		e.startDraftLocked(sess, now, "", deadline, false)
		return nil
	}
	// Plain hold: resume auto-send now (timer no longer blocks).
	sess.State = StateReady
	sess.HoldReason = ""
	sess.Deadline = now
	sess.NextSendAt = now
	e.saveLocked(sess)
	e.emitStep(dialogID, "state", "resumed: auto-send re-enabled", map[string]any{"state": sess.State})
	return nil
}

func draftHasRuleBlock(d *Draft) bool {
	if d == nil {
		return false
	}
	if len(d.Violations) > 0 {
		return true
	}
	for _, p := range d.Parts {
		if p.AutoBlocked || len(p.Violations) > 0 {
			return true
		}
	}
	switch d.BlockReason {
	case BlockRules, BlockReview, BlockRuleError, BlockTooManyParts, BlockGeneration:
		return true
	}
	return false
}

// Regenerate discards the old draft, stops any sending, and creates a fresh
// draft from all unanswered messages, optionally with an admin hint.
func (e *Engine) Regenerate(dialogID, hint string) error {
	dialogID = strings.TrimSpace(dialogID)
	hint = strings.TrimSpace(hint)
	if len(hint) > 2000 {
		hint = hint[:2000]
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		return fmt.Errorf("dialog %q not found", dialogID)
	}
	if len(sess.Pending) == 0 {
		return errors.New("no unanswered messages to regenerate")
	}
	now := e.clock.Now()
	if sess.draftCancel != nil {
		sess.draftCancel()
		sess.draftCancel = nil
	}
	if sess.sendCancel != nil {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	sess.sendingPartID = ""
	sess.SendNow = false
	e.startDraftLocked(sess, now, hint, now, false)
	return nil
}

// EditPart changes one unsent part, immediately checks bot rules and disables
// auto-send (the draft goes to held).
func (e *Engine) EditPart(ctx context.Context, dialogID, partID, text string) error {
	dialogID = strings.TrimSpace(dialogID)
	partID = strings.TrimSpace(partID)
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("edited text is empty; use delete to remove a part")
	}
	e.mu.Lock()
	sess := e.dialogs[dialogID]
	if sess == nil || sess.Draft == nil {
		e.mu.Unlock()
		return errors.New("no draft for dialog")
	}
	var part *DraftPart
	for i := range sess.Draft.Parts {
		if sess.Draft.Parts[i].ID == partID {
			part = &sess.Draft.Parts[i]
			break
		}
	}
	if part == nil {
		e.mu.Unlock()
		return fmt.Errorf("part %q not found", partID)
	}
	if part.Status == PartSent || part.Status == PartSending {
		e.mu.Unlock()
		return errors.New("cannot edit a part that is already sent or sending")
	}
	part.Text = text
	part.EditedByAdmin = true
	part.Error = ""
	part.AutoBlocked = false
	part.Violations = nil
	sess.Draft.Edited = true
	sess.Draft.AutoSendBlocked = true
	if sess.Draft.BlockReason == "" {
		sess.Draft.BlockReason = "edited"
	}
	sess.HoldReason = "edited"
	sess.State = StateHeld
	sess.Held = true
	sess.Deadline = time.Time{}
	sess.NextSendAt = time.Time{}
	sess.SendNow = false
	if sess.sendCancel != nil {
		sess.sendCancel()
		sess.sendCancel = nil
	}
	// Stop any remaining parts if editing arrived while sending.
	if sess.sendingPartID != "" || hasPartsWithStatus(sess.Draft, PartSending) {
		for i := range sess.Draft.Parts {
			p := &sess.Draft.Parts[i]
			if p.Status == PartPending || p.Status == PartSending || p.Status == PartFailed {
				p.Status = PartCancelled
			}
		}
		sess.sendingPartID = ""
		sess.Draft.Interrupted = true
	}
	draftSnapshot := *sess.Draft
	channel := e.bridge.dialogChannel(dialogID)
	profile := e.bridge.Rules.For(dialogID, channel)
	userID := sess.UserID
	source := part.Source
	question := part.Question
	e.saveLocked(sess)
	e.mu.Unlock()

	// Rules are checked on the edited draft too. The Avito link policy is a
	// hard rule on every Avito-channel draft, including admin edits.
	violations, err := e.bridge.checkDraft(draftForRules{
		userID: userID, dialogID: dialogID, channel: channel,
		question: question, draft: text, source: source, profile: profile,
	})
	if err == nil {
		if _, blocked := enforceChannelPolicy(channel, text); blocked {
			violations = append(violations, rules.Violation{
				RuleID: "avito-link-policy", Severity: rules.BotSeverityHard, Type: "channel_policy",
				Explanation: "В чате Авито разрешены только ссылки на avito.ru",
				Detail:      "в тексте найдена ссылка на сторонний ресурс или домен",
			})
		}
	}
	e.mu.Lock()
	sess = e.dialogs[dialogID]
	if sess != nil && sess.Draft != nil && sess.Draft.ID == draftSnapshot.ID {
		for i := range sess.Draft.Parts {
			if sess.Draft.Parts[i].ID == partID {
				sess.Draft.Parts[i].Text = text
				if err != nil {
					sess.Draft.Parts[i].Violations = []rules.Violation{{
						RuleID: "rule-check-error", Severity: rules.BotSeverityHard, Type: "rule_error",
						Explanation: "Проверка правил не выполнена", Detail: e.masker.Mask(err.Error()),
					}}
					sess.Draft.Parts[i].AutoBlocked = true
				} else {
					sess.Draft.Parts[i].Violations = violations
					sess.Draft.Parts[i].AutoBlocked = len(violations) > 0
				}
				break
			}
		}
		sess.Draft.Violations = collectDraftViolations(sess.Draft.Parts)
		if len(violations) > 0 {
			if _, review := splitViolations(violations); len(review) == len(violations) {
				sess.Draft.BlockReason = BlockReview
			} else {
				sess.Draft.BlockReason = BlockRules
			}
			sess.Draft.AutoSendBlocked = true
		} else if err == nil {
			sess.Draft.AutoSendBlocked = true // an admin edit always disables auto-send
			sess.Draft.BlockReason = "edited"
		}
		e.saveLocked(sess)
	}
	e.mu.Unlock()

	blocked := err != nil || len(violations) > 0
	e.emitStep(dialogID, "rules_check", fmt.Sprintf("part %s edited by admin; rules check violations=%d, auto-send disabled", partID, len(violations)), map[string]any{
		"part_id": partID, "text": text, "violations": violations, "blocked": blocked, "error": fmt.Sprint(err),
	})
	e.emitStep(dialogID, "held", "draft edited by admin: auto-send disabled until send now or regenerate", map[string]any{
		"state": StateHeld, "part_id": partID,
	})
	return nil
}

// DeletePart removes one unsent part. Auto-send is disabled.
func (e *Engine) DeletePart(dialogID, partID string) error {
	dialogID = strings.TrimSpace(dialogID)
	partID = strings.TrimSpace(partID)
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil || sess.Draft == nil {
		return errors.New("no draft for dialog")
	}
	idx := -1
	for i := range sess.Draft.Parts {
		if sess.Draft.Parts[i].ID == partID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("part %q not found", partID)
	}
	if sess.Draft.Parts[idx].Status == PartSent || sess.Draft.Parts[idx].Status == PartSending {
		return errors.New("cannot delete a part that is already sent or sending")
	}
	// If sending is in progress, cancel remaining unsent parts and stop.
	if sess.State == StateSending || hasPartsWithStatus(sess.Draft, PartSending) {
		if sess.sendCancel != nil {
			sess.sendCancel()
			sess.sendCancel = nil
		}
		for i := range sess.Draft.Parts {
			p := &sess.Draft.Parts[i]
			if p.Status == PartPending || p.Status == PartSending || p.Status == PartFailed {
				p.Status = PartCancelled
			}
		}
		sess.Draft.Interrupted = true
	}
	sess.Draft.Parts = append(sess.Draft.Parts[:idx], sess.Draft.Parts[idx+1:]...)
	for i := range sess.Draft.Parts {
		sess.Draft.Parts[i].Index = i + 1
	}
	sess.Draft.Edited = true
	sess.Draft.AutoSendBlocked = true
	if sess.Draft.BlockReason == "" {
		sess.Draft.BlockReason = "deleted_part"
	}
	sess.Draft.Violations = collectDraftViolations(sess.Draft.Parts)
	sess.State = StateHeld
	sess.Held = true
	sess.HoldReason = "edited"
	sess.Deadline = time.Time{}
	sess.NextSendAt = time.Time{}
	sess.SendNow = false
	e.saveLocked(sess)
	e.emitStep(dialogID, "held", fmt.Sprintf("part %s deleted by admin: auto-send disabled", partID), map[string]any{
		"state": StateHeld, "part_id": partID, "parts_left": len(sess.Draft.Parts),
	})
	return nil
}

// SendNow is an explicit admin override. It sends all pending (or previously
// failed) parts, separated by SEND_GAP_S, even when manual-only, held, edited,
// stale or auto-send-blocked. Cancelled parts are never sent.
func (e *Engine) SendNow(dialogID string) error {
	dialogID = strings.TrimSpace(dialogID)
	e.mu.Lock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		e.mu.Unlock()
		return fmt.Errorf("dialog %q not found", dialogID)
	}
	now := e.clock.Now()
	if sess.sendingPartID != "" {
		e.mu.Unlock()
		return errors.New("a part is already being sent; wait for it to finish")
	}
	if sess.Draft != nil && len(sess.Draft.Parts) == 0 {
		// A previous generation failed before producing any part; retry.
		sess.Draft = nil
	}
	if sess.Draft != nil {
		hasPending := false
		for i := range sess.Draft.Parts {
			p := &sess.Draft.Parts[i]
			if p.Status == PartFailed || p.Status == PartPending || p.Status == PartCancelled {
				p.Status = PartPending
				p.Error = ""
				hasPending = true
			}
		}
		if !hasPending {
			e.mu.Unlock()
			return errors.New("draft has no unsent parts left")
		}
		if sess.sendCancel != nil {
			sess.sendCancel()
			sess.sendCancel = nil
		}
		sess.Draft.Stale = false
		sess.Draft.Interrupted = false
		sess.State = StateReady
		sess.Held = false
		sess.HoldReason = ""
		sess.SendNow = true
		sess.Deadline = now
		sess.NextSendAt = now
		e.saveLocked(sess)
		e.emitStep(dialogID, "send_now", "admin requested send now; sending pending parts", map[string]any{
			"state": sess.State, "draft_id": sess.Draft.ID, "parts": len(sess.Draft.Parts),
		})
		e.mu.Unlock()
		e.Tick(context.Background())
		return nil
	}
	if len(sess.Pending) == 0 {
		e.mu.Unlock()
		return errors.New("no unanswered messages to send")
	}
	// No draft yet: generate immediately and send as soon as it is ready.
	sess.SendNow = true
	sess.Deadline = now
	if sess.draftCancel == nil {
		e.startDraftLocked(sess, now, "", now, false)
		sess.SendNow = true
		e.saveLocked(sess)
	}
	e.mu.Unlock()
	return nil
}

// SetDelay sets a per-dialog override in seconds; 0 resets to the global
// default. It recomputes the active deadline for collecting/ready drafts.
func (e *Engine) SetDelay(dialogID string, seconds int) error {
	dialogID = strings.TrimSpace(dialogID)
	if seconds < 0 || seconds > 3600 {
		return errors.New("delay must be between 0 and 3600 seconds (0 = default)")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[dialogID]
	if sess == nil {
		return fmt.Errorf("dialog %q not found", dialogID)
	}
	sess.DelayOverride = seconds
	now := e.clock.Now()
	if (sess.State == StateCollecting || sess.State == StateDrafting || sess.State == StateReady) && !sess.LastMessageAt.IsZero() {
		sess.Deadline = sess.LastMessageAt.Add(e.delayLocked(sess))
		if sess.State == StateReady && sess.Draft == nil {
			sess.Deadline = now.Add(e.delayLocked(sess))
		}
	}
	sess.UpdatedAt = now
	e.saveLocked(sess)
	e.emitStep(dialogID, "settings", fmt.Sprintf("per-dialog delay override set to %d s (effective %s)", seconds, e.delayLocked(sess)), map[string]any{
		"delay_override_s": seconds, "effective_delay_s": int(e.delayLocked(sess) / time.Second), "deadline": sess.Deadline,
	})
	return nil
}

// SetDefaultDelay changes the global default delay (persisted in settings).
func (e *Engine) SetDefaultDelay(seconds int) error {
	if seconds < 0 || seconds > 3600 {
		return errors.New("default delay must be between 0 and 3600 seconds")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cfg.DefaultDelay = time.Duration(seconds) * time.Second
	e.settings.DefaultDelaySec = seconds
	e.settings.DefaultDelaySet = true
	if err := saveEngineSettings(e.cfg.DataDir, e.settings); err != nil {
		return err
	}
	now := e.clock.Now()
	for _, sess := range e.dialogs {
		if sess.DelayOverride == 0 && (sess.State == StateCollecting || sess.State == StateDrafting || sess.State == StateReady) && !sess.LastMessageAt.IsZero() {
			sess.Deadline = sess.LastMessageAt.Add(e.delayLocked(sess))
			sess.UpdatedAt = now
			e.saveLocked(sess)
		}
	}
	e.emit(StreamEvent{Type: "settings", Step: "settings", Message: fmt.Sprintf("global default reply delay set to %d s", seconds), Data: map[string]any{"default_delay_s": seconds}})
	return nil
}

// SetManualOnly toggles the global "manual send only" mode.
func (e *Engine) SetManualOnly(v bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settings.ManualOnly = v
	if err := saveEngineSettings(e.cfg.DataDir, e.settings); err != nil {
		return err
	}
	e.emit(StreamEvent{Type: "settings", Step: "settings", Message: fmt.Sprintf("global manual-only mode set to %v", v), Data: map[string]any{"manual_only": v}})
	if !v {
		// Overdue ready drafts will be picked up by the next Tick; run it now
		// for a prompt response in tests/panel.
		go e.Tick(context.Background())
	}
	return nil
}

// ManualOnly reports the global manual mode.
func (e *Engine) ManualOnly() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.settings.ManualOnly
}

// ---- Snapshot types ----

type DialogView struct {
	DialogID         string           `json:"dialog_id"`
	UserID           string           `json:"user_id,omitempty"`
	State            string           `json:"state"`
	Held             bool             `json:"held"`
	HoldReason       string           `json:"hold_reason,omitempty"`
	Stale            bool             `json:"stale"`
	Edited           bool             `json:"edited"`
	AutoSendBlocked  bool             `json:"auto_send_blocked"`
	BlockReason      string           `json:"block_reason,omitempty"`
	Deadline         time.Time        `json:"deadline,omitempty"`
	RemainingSeconds int              `json:"remaining_s"`
	NextSendAt       time.Time        `json:"next_send_at,omitempty"`
	SendNow          bool             `json:"send_now,omitempty"`
	DelayOverride    int              `json:"delay_override_s"`
	EffectiveDelayS  int              `json:"effective_delay_s"`
	Generation       int64            `json:"generation"`
	LastMessageAt    time.Time        `json:"last_message_at,omitempty"`
	UpdatedAt        time.Time        `json:"updated_at,omitempty"`
	Pending          []map[string]any `json:"pending"`
	Draft            *DraftView       `json:"draft,omitempty"`
	History          []HistoryView    `json:"history"`
	HistoryContext   []HistoryView    `json:"history_context"`
	LastDBQueries    []DBQueryView    `json:"last_db_queries,omitempty"`
	LastError        string           `json:"last_error,omitempty"`
	AutoloadID       string           `json:"autoload_id,omitempty"`
}

type DraftView struct {
	ID              string            `json:"id"`
	CreatedAt       time.Time         `json:"created_at"`
	AutoSendBlocked bool              `json:"auto_send_blocked"`
	BlockReason     string            `json:"block_reason,omitempty"`
	Stale           bool              `json:"stale"`
	Edited          bool              `json:"edited"`
	Interrupted     bool              `json:"interrupted"`
	Hint            string            `json:"hint,omitempty"`
	RulesChecked    bool              `json:"rules_checked"`
	Violations      []rules.Violation `json:"violations,omitempty"`
	Error           string            `json:"error,omitempty"`
	Parts           []PartView        `json:"parts"`
}

type PartView struct {
	ID            string            `json:"id"`
	Index         int               `json:"index"`
	Question      string            `json:"question"`
	DisplayText   string            `json:"display_text"`
	Text          string            `json:"text"`
	Source        string            `json:"source,omitempty"`
	Terms         []string          `json:"terms,omitempty"`
	Photos        []string          `json:"photos,omitempty"`
	Status        string            `json:"status"`
	SentAt        *time.Time        `json:"sent_at,omitempty"`
	Error         string            `json:"error,omitempty"`
	Violations    []rules.Violation `json:"violations,omitempty"`
	AutoBlocked   bool              `json:"auto_blocked"`
	EditedByAdmin bool              `json:"edited_by_admin"`
	Covers        []string          `json:"covers,omitempty"`
}

type HistoryView struct {
	ID      string    `json:"id"`
	Role    string    `json:"role"`
	Text    string    `json:"text"`
	Time    time.Time `json:"time"`
	Status  string    `json:"status"`
	DraftID string    `json:"draft_id,omitempty"`
	PartID  string    `json:"part_id,omitempty"`
}

type Snapshot struct {
	Time          time.Time    `json:"time"`
	ManualOnly    bool         `json:"manual_only"`
	DefaultDelayS int          `json:"default_delay_s"`
	SendGapS      int          `json:"send_gap_s"`
	MaxParts      int          `json:"max_parts"`
	HistoryWindow int          `json:"history_context_limit"`
	Dialogs       []DialogView `json:"dialogs"`
}

// Snapshot returns the complete panel state. History/pending/stream text is
// masked; authenticated draft edit APIs receive raw text separately in
// PartView.Text so an admin can edit it.
func (e *Engine) Snapshot() Snapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.clock.Now()
	snap := Snapshot{
		Time: now, ManualOnly: e.settings.ManualOnly,
		DefaultDelayS: int(e.cfg.DefaultDelay / time.Second),
		SendGapS:      int(e.cfg.SendGap / time.Second),
		MaxParts:      e.cfg.MaxParts,
		HistoryWindow: 20,
	}
	for _, sess := range e.dialogs {
		v := e.viewLocked(sess, now)
		snap.Dialogs = append(snap.Dialogs, v)
	}
	sortDialogs(snap.Dialogs)
	return snap
}

func sortDialogs(list []DialogView) {
	// Most recently updated first; deterministic tie-break by dialog id.
	for i := 1; i < len(list); i++ {
		for j := i; j > 0; j-- {
			a, b := list[j-1], list[j]
			less := false
			if a.UpdatedAt.Equal(b.UpdatedAt) {
				less = a.DialogID > b.DialogID
			} else {
				less = a.UpdatedAt.Before(b.UpdatedAt)
			}
			if !less {
				break
			}
			list[j-1], list[j] = list[j], list[j-1]
		}
	}
}

func (e *Engine) viewLocked(sess *DialogSession, now time.Time) DialogView {
	v := DialogView{
		DialogID: sess.DialogID, UserID: sess.UserID, State: sess.State,
		Held: sess.Held, HoldReason: sess.HoldReason,
		Deadline: sess.Deadline, NextSendAt: sess.NextSendAt, SendNow: sess.SendNow,
		DelayOverride: sess.DelayOverride, EffectiveDelayS: int(e.delayLocked(sess) / time.Second),
		Generation: sess.Generation, LastMessageAt: sess.LastMessageAt, UpdatedAt: sess.UpdatedAt,
		LastDBQueries: append([]DBQueryView(nil), sess.LastDBQueries...), LastError: sess.LastError,
		AutoloadID: sess.AutoloadID,
	}
	if sess.State == StateReady || sess.State == StateDrafting || sess.State == StateCollecting {
		if !sess.Deadline.IsZero() {
			if d := sess.Deadline.Sub(now); d > 0 {
				if rem := int((d + time.Second - 1) / time.Second); rem > 0 {
					v.RemainingSeconds = rem
				}
			}
		}
	}
	if sess.Draft != nil {
		v.Stale = sess.Draft.Stale
		v.Edited = sess.Draft.Edited
		v.AutoSendBlocked = sess.Draft.AutoSendBlocked
		v.BlockReason = sess.Draft.BlockReason
		dv := &DraftView{
			ID: sess.Draft.ID, CreatedAt: sess.Draft.CreatedAt,
			AutoSendBlocked: sess.Draft.AutoSendBlocked, BlockReason: sess.Draft.BlockReason,
			Stale: sess.Draft.Stale, Edited: sess.Draft.Edited, Interrupted: sess.Draft.Interrupted,
			Hint: sess.Draft.Hint, RulesChecked: sess.Draft.RulesChecked,
			Violations: sess.Draft.Violations, Error: sess.Draft.Error,
		}
		for _, p := range sess.Draft.Parts {
			pv := PartView{
				ID: p.ID, Index: p.Index, Question: e.masker.Mask(p.Question),
				DisplayText: e.masker.Mask(p.Text), Text: p.Text, Source: p.Source, Terms: p.Terms,
				Photos: append([]string(nil), p.Photos...),
				Status: p.Status, SentAt: p.SentAt, Error: p.Error, Violations: p.Violations,
				AutoBlocked: p.AutoBlocked, EditedByAdmin: p.EditedByAdmin, Covers: p.Covers,
			}
			dv.Parts = append(dv.Parts, pv)
		}
		v.Draft = dv
	}
	for _, msg := range sess.Pending {
		v.Pending = append(v.Pending, map[string]any{"id": msg.ID, "text": e.masker.Mask(msg.Text), "time": msg.Time})
	}
	for _, h := range e.history.List(sess.DialogID) {
		v.History = append(v.History, HistoryView{
			ID: h.ID, Role: h.Role, Text: e.masker.Mask(h.Text), Time: h.Time,
			Status: h.Status, DraftID: h.DraftID, PartID: h.PartID,
		})
	}
	for _, h := range e.history.AnsweredContext(sess.DialogID, 20) {
		v.HistoryContext = append(v.HistoryContext, HistoryView{
			ID: h.ID, Role: h.Role, Text: e.masker.Mask(h.Text), Time: h.Time,
			Status: h.Status, DraftID: h.DraftID, PartID: h.PartID,
		})
	}
	return v
}

// DialogSnapshot returns one dialog view.
func (e *Engine) DialogSnapshot(dialogID string) (DialogView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sess := e.dialogs[strings.TrimSpace(dialogID)]
	if sess == nil {
		return DialogView{}, false
	}
	return e.viewLocked(sess, e.clock.Now()), true
}

// DebugJSON is used by tests to inspect internal state safely.
func (e *Engine) DebugJSON() string {
	return mustJSON(e.Snapshot())
}

// JSON helper used by panel SSE snapshots.
func (e *Engine) SnapshotJSON() []byte {
	raw, _ := json.Marshal(e.Snapshot())
	return raw
}
