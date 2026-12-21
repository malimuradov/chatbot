package bazon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// ConfirmTTL is how long a one-time confirmation code stays valid.
	ConfirmTTL = 2 * time.Minute
	// ConfirmAttempts is how many wrong codes keep the pending action alive.
	confirmMaxPending = 64
)

// ListingContext is the chat/listing context extracted by the bridge from the
// real event's chat.description and chat.name. It is never invented: empty
// fields mean the payload did not contain them. Avito source-post/chat links
// are only carried as context; the Avito API is not connected yet.
type ListingContext struct {
	Title         string
	Description   string
	SourcePostURL string
	ChatURL       string
	Article       string
	Price         string
	City          string
	Brand         string
	Model         string
	Year          string
}

// Message is one incoming customer message as seen by the connector.
type Message struct {
	UserID         string
	DialogID       string
	Channel        string
	Text           string
	DBWriteAllowed bool
	AllowPII       bool
	// PhotoRequest is the bridge-detected photo request mode: none/preview/
	// all/more. PhotoFollowupOnly is true when the message contains only the
	// configured photo-request wording and no new part/donor descriptors.
	PhotoRequest      string
	PhotoFollowupOnly bool
	// AutoloadID is the numeric listing/autoload ID extracted by the bridge
	// from the real event's chat.description. Empty means not present.
	AutoloadID string
	// Listing is the real listing/chat context (title, article, vehicle,
	// price, source-post/chat links) extracted from the event payload.
	Listing ListingContext
}

// Outcome is the connector's decision for one message.
//
//   - Handled=false: this is not a Bazon request; the bridge continues with
//     catalog / history / chatbot as usual.
//   - Reply != "": the bridge sends Reply directly (write flow, confirmation).
//   - Context != "": the bridge sends the question plus this context to /chat.
type Outcome struct {
	Handled bool
	Reply   string
	Context string
	Photos  []string
	Method  string
	Err     error
	// NeedsAdmin asks the bridge to hand the draft to an administrator
	// instead of auto-sending it (for example, a photo request for a Bazon
	// card that cannot be identified). No photos are ever guessed in that case.
	NeedsAdmin  bool
	AdminReason string
}

var confirmRe = regexp.MustCompile(`(?i)^\s*подтверждаю\s+(\d{6})\s*\.?$`)

type pendingAction struct {
	code      string
	method    string
	params    map[string]any
	session   Session
	expiresAt time.Time
}

// Service implements the Bazon read/write behaviour above the raw client:
// intent detection, read context compression, write gates, dry-run for
// setProducts and two-step confirmation for critical calls and setProducts.
type Service struct {
	client *Client

	now     func() time.Time
	newCode func() (string, error)
	mu      sync.Mutex
	pending map[string]pendingAction
	order   []string

	// Parts flow state: per-dialog donor/part context, cached part-name
	// dictionary, and the optional Avito listing resolver.
	parts           map[string]*partSession
	avito           AvitoResolver
	adResolver      AdResolver
	partnames       []partnameInfo
	partnamesLoaded bool
}

// NewService wraps a ready client. A nil client returns a disabled service
// that handles nothing. The logger argument is kept for API compatibility;
// call-level logs are written only by the HTTP client (method, level,
// dialogId, status, duration).
func NewService(client *Client, _ Logger) *Service {
	return &Service{
		client:     client,
		now:        time.Now,
		newCode:    randomCode,
		pending:    make(map[string]pendingAction),
		adResolver: noneAdResolver{},
	}
}

// Enabled reports whether the service has a client/token.
func (s *Service) Enabled() bool { return s != nil && s.client != nil }

func randomCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// Handle decides what to do with one customer message.
func (s *Service) Handle(ctx context.Context, msg Message) Outcome {
	if s == nil || s.client == nil {
		return Outcome{}
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return Outcome{}
	}
	sess := Session{
		DialogID:          strings.TrimSpace(msg.DialogID),
		Channel:           msg.Channel,
		UserText:          text,
		DBWriteAllowed:    msg.DBWriteAllowed,
		AllowPII:          msg.AllowPII,
		PhotoRequest:      normalizePhotoRequest(msg.PhotoRequest),
		PhotoFollowupOnly: msg.PhotoFollowupOnly,
	}

	// 1. Confirmation replies are always consumed by the pending flow.
	if m := confirmRe.FindStringSubmatch(text); m != nil {
		return s.confirm(ctx, sess, m[1])
	}

	// 2. Write intents. A how-to question ("как создать продажу?") is left to
	// the normal chatbot flow; only an explicit imperative request is handled.
	if wi, ok := detectWriteIntent(text); ok {
		if !ExplicitWriteRequest(text) {
			return Outcome{}
		}
		return s.write(ctx, sess, wi)
	}

	// 3. Listing/chat context from the real chat description: infer the item
	// from the title/article/vehicle, find its Bazon product and donor, then
	// offer donor-compatible parts that are still available. Only documented
	// GET methods are used. The autoload resolver remains the fallback when
	// the listing context cannot identify a product.
	if out, ok := s.handleListing(ctx, sess, text, msg); ok {
		return out
	}

	// 3b. Listing/autoload context from the real chat description. A resolved
	// product is read with documented getProduct(with=chars); an unresolved ID
	// is handed to the administrator without preparing a draft.
	if out, ok := s.handleAutoload(ctx, sess, msg); ok {
		return out
	}

	// 4. Parts/donor selection flow (uses real Bazon payloads only). Read
	// intents are checked first so a generic data request never hits the
	// part-name dictionary needlessly.
	if _, isRead := detectReadIntent(text); !isRead {
		if out, ok := s.handleParts(ctx, sess, text); ok {
			return out
		}
	}

	// 5. Read intents become bounded context for the chatbot instead of a
	// direct reply.
	if ri, ok := detectReadIntent(text); ok {
		if ri.Params == nil {
			ri.Params = map[string]any{}
		}
		if isPaginatedRead(ri.Method) {
			if _, exists := ri.Params["limit"]; !exists {
				ri.Params["limit"] = s.client.cfg.MaxContextRecords
			}
			if _, exists := ri.Params["offset"]; !exists {
				ri.Params["offset"] = 0
			}
		}
		raw, err := s.client.Read(ctx, sess, ri.Method, ri.Params)
		if err != nil {
			return Outcome{
				Handled: true,
				Method:  ri.Method,
				Context: ErrorContext(ri.Method, s.client.SafeErrorText(err)),
				Err:     err,
			}
		}
		allowPII := sess.AllowPII && ExplicitPIIRequest(text)
		ctxText := FormatContext(ri.Method, raw, ContextOptions{
			MaxRecords: s.client.cfg.MaxContextRecords,
			AllowPII:   allowPII,
		})
		return Outcome{Handled: true, Method: ri.Method, Context: ctxText}
	}
	return Outcome{}
}

// write checks the policy gates and either performs a plain WRITE or starts
// the dry-run / confirmation flow.
func (s *Service) write(ctx context.Context, sess Session, wi writeIntent) Outcome {
	level, ok := LevelOf(wi.Method)
	if !ok {
		return Outcome{}
	}
	if err := s.client.checkWriteGates(sess, level); err != nil {
		return Outcome{Handled: true, Reply: s.denial(wi.Method, err), Method: wi.Method, Err: err}
	}

	if wi.Method == "setProducts" {
		dry := setDryRun(wi.Params, true)
		raw, err := s.client.Call(ctx, sess, wi.Method, dry)
		if err != nil {
			return Outcome{
				Handled: true,
				Method:  wi.Method,
				Reply:   fmt.Sprintf("Не удалось выполнить проверку setProducts (dry_run=true): %s", s.client.SafeErrorText(err)),
				Err:     err,
			}
		}
		matched := "не указан"
		if mc, ok := matchedCount(raw); ok {
			matched = mc
		}
		real := setDryRun(wi.Params, false)
		code, err := s.addPending(sess, wi.Method, real)
		if err != nil {
			return Outcome{Handled: true, Method: wi.Method, Reply: "Не удалось создать код подтверждения. Повторите запрос позже.", Err: err}
		}
		reply := fmt.Sprintf("Проверка setProducts (dry_run=true): matched_count=%s. Изменения пока не внесены.\n"+
			"Для реального выполнения отправьте в течение 2 минут: подтверждаю %s", matched, code)
		return Outcome{Handled: true, Method: wi.Method, Reply: reply}
	}

	if level == LevelCritical {
		code, err := s.addPending(sess, wi.Method, cloneParams(wi.Params))
		if err != nil {
			return Outcome{Handled: true, Method: wi.Method, Reply: "Не удалось создать код подтверждения. Повторите запрос позже.", Err: err}
		}
		reply := fmt.Sprintf("Критическая операция %s требует подтверждения.\nДействие: %s\nУсловия: %s\n"+
			"Для выполнения отправьте в течение 2 минут: подтверждаю %s",
			wi.Method, describeAction(wi.Method, wi.Params), describeActionDetails(wi.Params), code)
		return Outcome{Handled: true, Method: wi.Method, Reply: reply}
	}

	// Plain WRITE: no confirmation needed, executed once, never auto-retried.
	raw, err := s.client.Call(ctx, sess, wi.Method, wi.Params)
	if err != nil {
		return Outcome{
			Handled: true,
			Method:  wi.Method,
			Reply:   fmt.Sprintf("Не удалось выполнить %s: %s", wi.Method, s.client.SafeErrorText(err)),
			Err:     err,
		}
	}
	return Outcome{
		Handled: true,
		Method:  wi.Method,
		Reply:   fmt.Sprintf("Выполнено: %s. %s", wi.Method, summarizeAPIResult(raw, 3, sess.AllowPII)),
	}
}

func (s *Service) confirm(ctx context.Context, sess Session, code string) Outcome {
	key := sess.DialogID
	s.mu.Lock()
	p, ok := s.pending[key]
	if ok {
		if !s.now().Before(p.expiresAt) {
			delete(s.pending, key)
			s.removeOrder(key)
			ok = false
			s.mu.Unlock()
			return Outcome{Handled: true, Reply: "Код подтверждения истёк. Повторите запрос на операцию, чтобы получить новый код."}
		} else if subtle.ConstantTimeCompare([]byte(p.code), []byte(code)) != 1 {
			s.mu.Unlock()
			return Outcome{Handled: true, Reply: fmt.Sprintf("Неверный код подтверждения для %s. Отправьте: подтверждаю <код из предыдущего сообщения>.", p.method)}
		}
		delete(s.pending, key)
		s.removeOrder(key)
	}
	s.mu.Unlock()
	if !ok {
		return Outcome{Handled: true, Reply: "Нет операции, ожидающей подтверждения (код недействителен или уже использован)."}
	}

	// Re-create the write session text as an explicit request: the original
	// user message was explicit, and the confirmation message is not.
	p.session.UserText = "подтвердите " + p.method
	raw, err := s.client.call(ctx, p.session, p.method, p.params, true)
	if err != nil {
		return Outcome{
			Handled: true,
			Method:  p.method,
			Reply:   fmt.Sprintf("Не удалось выполнить %s: %s", p.method, s.client.SafeErrorText(err)),
			Err:     err,
		}
	}
	return Outcome{
		Handled: true,
		Method:  p.method,
		Reply:   fmt.Sprintf("Выполнено: %s. %s", p.method, summarizeAPIResult(raw, 3, p.session.AllowPII)),
	}
}

func (s *Service) addPending(sess Session, method string, params map[string]any) (string, error) {
	code, err := s.newCode()
	if err != nil {
		return "", err
	}
	key := sess.DialogID
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.pending[key]; !exists {
		s.order = append(s.order, key)
	}
	s.pending[key] = pendingAction{
		code:      code,
		method:    method,
		params:    params,
		session:   sess,
		expiresAt: s.now().Add(ConfirmTTL),
	}
	for len(s.order) > confirmMaxPending {
		old := s.order[0]
		s.order = s.order[1:]
		delete(s.pending, old)
	}
	return code, nil
}

// removeOrder must be called with s.mu held.
func (s *Service) removeOrder(key string) {
	for i, k := range s.order {
		if k == key {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func cloneParams(in map[string]any) map[string]any {
	out := make(map[string]any, len(in)+1)
	for k, v := range in {
		out[k] = v
	}
	return out
}

// setDryRun returns a copy of params with the documented setProducts dry_run
// flag set; legacy spellings are removed so they cannot leak into the body.
func setDryRun(in map[string]any, v bool) map[string]any {
	out := cloneParams(in)
	delete(out, "dryrun")
	delete(out, "dryRun")
	out["dry_run"] = v
	return out
}

func describeAction(method string, params map[string]any) string {
	parts := []string{fmt.Sprintf("метод %s", method)}
	if label, id, ok := actionID(params); ok {
		parts = append(parts, fmt.Sprintf("%s=%d", label, id))
	}
	if sum, ok := actionSum(params); ok {
		parts = append(parts, fmt.Sprintf("сумма=%v", sum))
	}
	// Never echo arbitrary JSON bodies: they may contain personal data.
	return strings.Join(parts, ", ")
}

func describeActionDetails(params map[string]any) string {
	var parts []string
	if label, id, ok := actionID(params); ok {
		parts = append(parts, fmt.Sprintf("%s: %d", label, id))
	}
	if sum, ok := actionSum(params); ok {
		parts = append(parts, fmt.Sprintf("сумма: %v", sum))
	}
	if len(parts) == 0 {
		return "параметры из вашего запроса"
	}
	return strings.Join(parts, ", ")
}

func actionID(params map[string]any) (string, int, bool) {
	for _, k := range []string{"document_id", "product_id", "storage_id", "item_id", "contractor_id", "id"} {
		if v, ok := params[k]; ok {
			if n, ok := intValue(v); ok {
				return k, n, true
			}
		}
	}
	return "", 0, false
}

func actionSum(params map[string]any) (any, bool) {
	for _, k := range []string{"sum", "cost", "amount"} {
		if v, ok := params[k]; ok && v != nil {
			return v, true
		}
	}
	return nil, false
}

func intValue(v any) (int, bool) {
	n, err := toInt(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

func (s *Service) denial(method string, err error) string {
	head := fmt.Sprintf("Операция %s отклонена правилами безопасности: ", method)
	msg := s.client.SafeErrorText(err)
	switch {
	case errorIs(err, ErrReadOnly):
		return head + "connector работает в режиме только чтения (BAZON_MODE=readonly)."
	case errorIs(err, ErrChatNotAllowed):
		return head + "этот чат не входит в список разрешённых для записи (BAZON_WRITE_CHATS)."
	case errorIs(err, ErrProfileWriteDenied):
		return head + "профиль правил не разрешает запись в базу (dbWriteAllowed=false)."
	case errorIs(err, ErrNoExplicitRequest):
		return head + "нужен явный запрос на изменение (например: «создай приход ...»)."
	case errorIs(err, ErrCriticalDisabled):
		return head + "критические операции отключены (BAZON_CRITICAL_ENABLED=true не задан)."
	default:
		return head + msg
	}
}

func errorIs(err, target error) bool {
	return err != nil && target != nil && (err == target || strings.Contains(err.Error(), target.Error()))
}

// PendingCount reports how many actions await confirmation (used in tests).
func (s *Service) PendingCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	n := 0
	for _, p := range s.pending {
		if now.Before(p.expiresAt) {
			n++
		}
	}
	return n
}
