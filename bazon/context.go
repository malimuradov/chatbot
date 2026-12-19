package bazon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// ContextOptions controls how much of a READ response is shown to the chatbot.
type ContextOptions struct {
	MaxRecords int
	AllowPII   bool
}

var (
	emailRe  = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	phoneRe1 = regexp.MustCompile(`(?:\+7|8)[\s\-()]*\d{3}[\s\-()]*\d{3}[\s\-]*\d{2}[\s\-]*\d{2}`)
	phoneRe2 = regexp.MustCompile(`\(\d{3}\)[\s\-]*\d{3}[\s\-]*\d{2}[\s\-]*\d{2}`)
	phoneRe3 = regexp.MustCompile(`\b\d{3}[\s\-]\d{3}[\s\-]\d{2}[\s\-]\d{2}\b`)
)

// redactPII masks email and phone-like substrings in free text.
func redactPII(s string) string {
	s = emailRe.ReplaceAllString(s, "[скрыто]")
	s = phoneRe1.ReplaceAllString(s, "[скрыто]")
	s = phoneRe2.ReplaceAllString(s, "[скрыто]")
	s = phoneRe3.ReplaceAllString(s, "[скрыто]")
	return s
}

// ExplicitPIIRequest reports whether the user explicitly asked for a phone,
// email or contact details. Even then PII is only shown when the rule profile
// sets allowPII=true.
func ExplicitPIIRequest(text string) bool {
	t := normalizeWords(text)
	if t == "" {
		return false
	}
	if containsAny(t, "телефон", "мобильн", "мобил", "email", "e mail", "почта", "почту",
		"почте", "почты", "мейл", "контактн", "контакты", "контакт") {
		return true
	}
	return containsWord(t, "тел", "моб", "mail")
}

// FormatContext compresses a READ response into a bounded context block for
// the /chat text. At most MaxRecords records are shown with selected scalar
// fields; phone/email values are masked unless AllowPII is true.
func FormatContext(method string, raw json.RawMessage, opts ContextOptions) string {
	maxRecords := opts.MaxRecords
	if maxRecords <= 0 {
		maxRecords = defaultMaxRecords
	}
	if maxRecords > maxContextRecords {
		maxRecords = maxContextRecords
	}
	v, err := decodeAny(raw)
	if err != nil {
		return fmt.Sprintf("Данные из Bazon (метод %s): не удалось разобрать ответ. Не выдумывай данные; сообщи, что данные недоступны.", method)
	}
	records, total := collectRecords(v)
	if len(records) == 0 {
		return fmt.Sprintf("Данные из Bazon (метод %s): записей не найдено. Не выдумывай данные; сообщи, что в Bazon ничего не найдено.", method)
	}
	if total < len(records) {
		total = len(records)
	}
	shown := len(records)
	if shown > maxRecords {
		shown = maxRecords
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Данные из Bazon (метод %s; всего записей: %d; показано: %d). Опирайся только на эти данные; если поля или записи нет — скажи, что данных нет, и не выдумывай.",
		method, total, shown)
	for i := 0; i < shown; i++ {
		fmt.Fprintf(&b, "\n- %s", formatRecord(method, records[i], opts.AllowPII))
	}
	return b.String()
}

// ErrorContext tells the chatbot that Bazon could not be queried, so it does
// not invent data.
func ErrorContext(method, reason string) string {
	return fmt.Sprintf("Данные из Bazon (метод %s) недоступны: %s. Не выдумывай данные; сообщи, что не удалось получить данные из Bazon.", method, reason)
}

func decodeAny(raw []byte) (any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New("empty body")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func collectRecords(v any) ([]map[string]any, int) {
	switch x := v.(type) {
	case nil:
		return nil, 0
	case []any:
		recs := recordsFromList(x)
		return recs, len(recs)
	case map[string]any:
		if len(x) == 0 {
			return nil, 0
		}
		// Envelope wrappers: {"result": {...}}, {"data": [...]}, etc.
		for _, key := range []string{"result", "data", "response", "payload"} {
			if inner, ok := x[key]; ok && len(x) <= 4 {
				switch inner.(type) {
				case map[string]any:
					recs, total := collectRecords(inner)
					if t := intField(x, "found", "total", "count", "totalCount", "total_count", "totalItems"); t > total {
						total = t
					}
					if total < len(recs) {
						total = len(recs)
					}
					return recs, total
				case []any:
					if key == "response" {
						// POST /batch: {"response":[result1, result2, ...]}
						var recs []map[string]any
						total := 0
						for _, el := range inner.([]any) {
							r, t := collectRecords(el)
							recs = append(recs, r...)
							total += t
						}
						return recs, total
					}
					recs, total := collectRecords(inner)
					if t := intField(x, "found", "total", "count", "totalCount", "total_count", "totalItems"); t > total {
						total = t
					}
					if total < len(recs) {
						total = len(recs)
					}
					return recs, total
				}
			}
		}
		// Documented list envelopes: {offset, limit, found, <collection>: [...]}.
		for _, key := range []string{"documents", "items", "records", "rows", "list", "results",
			"products", "sales", "incomes", "orders", "users", "contractors", "storages",
			"returns", "writeoffs", "movings", "operations", "receipts", "receiptsList",
			"partnames", "carsrcs", "paysources", "chars", "changes", "log", "paid_sources", "data"} {
			if arr, ok := x[key].([]any); ok {
				recs := recordsFromList(arr)
				total := intField(x, "found", "total", "count", "totalCount", "total_count", "totalItems")
				if total < len(recs) {
					total = len(recs)
				}
				return recs, total
			}
		}
		// Documented single-object envelopes: {"product": {...}}, {"document": {...}}, ...
		for _, key := range []string{"product", "document", "carsrc", "receipt", "contractor",
			"company", "user", "partname", "paysource", "sale", "income", "storage",
			"return", "writeoff", "moving"} {
			if inner, ok := x[key].(map[string]any); ok {
				return []map[string]any{inner}, 1
			}
		}
		// Empty page without a collection key: {offset, limit, found: 0}.
		if _, ok := x["found"]; ok {
			return nil, intField(x, "found")
		}
		return []map[string]any{x}, 1
	default:
		return []map[string]any{{"value": x}}, 1
	}
}

func recordsFromList(items []any) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		} else {
			out = append(out, map[string]any{"value": item})
		}
	}
	return out
}

func intField(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if n, err := toInt(v); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// (intField is also used for "found" in list envelopes and for totals.)

var commonFields = []string{
	"id", "document_id", "document_number", "product_id", "partname_id",
	"name", "title", "number", "article", "code", "brand", "model",
	"type", "oldbarcode", "price", "cost", "sum", "paid", "total",
	"amount", "quantity", "qty", "count", "reserved", "free",
	"expected", "stock", "in_storages", "last_rack",
	"warehouse", "storage_id", "aim_storage_id", "status", "state",
	"date", "createdAt", "updatedAt", "created_at", "updated_at",
	"matchedcount", "matchedCount", "updated_count",
	"contractor", "contractor_id", "contractor_name", "contractorName",
	"client", "clientName", "supplier", "manager_id", "manager_name",
	"user", "login", "nickname", "fio", "role", "is_banned", "balance",
	"phone", "email", "address", "description", "comment", "locked",
	"message", "success",
}

func preferredFields(method string) []string {
	switch method {
	case "getStorages":
		return []string{"id", "name", "is_hidden", "is_income_point", "is_issue_point"}
	case "getPaysources":
		return []string{"id", "name", "type", "is_archive"}
	case "getUsers":
		return []string{"id", "name", "nickname", "fio", "phone", "email", "is_banned"}
	case "getContractors":
		return []string{"id", "name", "type", "phone", "email", "manager_comment", "balance"}
	case "getProducts", "getProduct":
		return []string{"id", "name", "type", "used", "oldbarcode", "price", "amount",
			"reserved", "last_rack", "in_storages"}
	case "getSalesItems":
		return []string{"id", "document_id", "document_number", "product_id", "name",
			"amount", "price", "sum", "storage_id", "state", "created_at", "updated_at"}
	case "getSales", "getIncomes", "getReturns", "getWriteoffs", "getMovings":
		return []string{"id", "number", "type", "state", "sum", "paid", "contractor_name",
			"manager_name", "storage_id", "aim_storage_id", "created_at", "updated_at",
			"comment", "locked"}
	case "getPartnames":
		return []string{"id", "name", "ethalon_name", "ethalon_category", "created_at"}
	case "getCarsrcs", "getCarsrc":
		return []string{"id", "number", "mark", "model", "year", "body", "motor", "vin",
			"color", "mileage", "status", "description"}
	case "getCategoryChars":
		return []string{"field_name", "name", "required", "value_kind"}
	case "getProductPriceLog":
		return []string{"id", "product_id", "user_id", "old_price", "new_price", "source", "created_at"}
	case "getProductFieldLog":
		return []string{"id", "product_id", "user_id", "field", "old_value", "new_value", "source", "created_at"}
	case "getCompanySettings":
		return []string{"id", "name", "host", "timezone_name", "timezone_offset_seconds"}
	case "getOperations":
		return []string{"id", "name", "document_id", "document_number", "document_type", "user_id", "created_at"}
	case "getInventoryChanges":
		return []string{"id", "product_id", "storage_id", "document_id", "document_type",
			"amount", "created_at", "created_by"}
	case "getReceipts", "getReceipt":
		return []string{"id", "number", "sum", "state", "type", "sale_number", "created_at"}
	default:
		return commonFields
	}
}

var sensitiveKeys = map[string]struct{}{
	"password": {}, "passwd": {}, "pwd": {}, "token": {}, "secret": {}, "apikey": {},
	"hash": {}, "salt": {}, "session": {}, "cookie": {}, "authorization": {},
}

func normalizedKey(k string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(k) {
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isSensitiveKey(k string) bool {
	n := normalizedKey(k)
	if _, ok := sensitiveKeys[n]; ok {
		return true
	}
	return strings.Contains(n, "password") || strings.Contains(n, "secret") || strings.Contains(n, "token")
}

func isPIIKey(k string) bool {
	n := normalizedKey(k)
	for _, part := range []string{"phone", "telephone", "mobile", "email", "mail", "телефон", "мобил", "почт"} {
		if strings.Contains(n, part) {
			return true
		}
	}
	return false
}

func isScalar(v any) bool {
	switch v.(type) {
	case nil, map[string]any, []any:
		return false
	default:
		return true
	}
}

func formatRecord(method string, rec map[string]any, allowPII bool) string {
	var parts []string
	seen := make(map[string]struct{})
	add := func(k string, v any) {
		if _, dup := seen[k]; dup {
			return
		}
		if isSensitiveKey(k) || !isScalar(v) || v == nil {
			return
		}
		val := scalarText(v)
		if val == "" {
			return
		}
		if isPIIKey(k) && !allowPII {
			val = "[скрыто]"
		} else if !allowPII {
			val = redactPII(val)
		}
		val = truncateRunes(sanitizeInline(val), 200)
		seen[k] = struct{}{}
		parts = append(parts, k+": "+val)
	}
	for _, k := range preferredFields(method) {
		if v, ok := rec[k]; ok {
			add(k, v)
		}
	}
	// Add remaining scalar fields (sorted) for unknown response shapes, but
	// keep the context compact.
	keys := make([]string, 0, len(rec))
	for k := range rec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	const maxFields = 12
	for _, k := range keys {
		if len(parts) >= maxFields {
			break
		}
		if isSensitiveKey(k) || !isScalar(rec[k]) {
			continue
		}
		add(k, rec[k])
	}
	if len(parts) == 0 {
		sanitized := sanitizeJSONValue(rec, allowPII)
		if b, err := json.Marshal(sanitized); err == nil {
			return truncateRunes(string(b), 240)
		}
		return "(нет полей)"
	}
	return strings.Join(parts, "; ")
}

func scalarText(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		return fmt.Sprintf("%g", x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func sanitizeInline(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return strings.TrimSpace(s)
}

func sanitizeJSONValue(v any, allowPII bool) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSensitiveKey(k) {
				out[k] = "[скрыто]"
				continue
			}
			if isPIIKey(k) && !allowPII {
				out[k] = "[скрыто]"
				continue
			}
			out[k] = sanitizeJSONValue(val, allowPII)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = sanitizeJSONValue(x[i], allowPII)
		}
		return out
	case string:
		s := truncateRunes(x, 200)
		if !allowPII {
			s = redactPII(s)
		}
		return s
	default:
		return v
	}
}

// summarizeAPIResult is used in write replies: a short, PII-safe summary of
// the API response (at most maxRecords records).
func summarizeAPIResult(raw json.RawMessage, maxRecords int, allowPII bool) string {
	if maxRecords <= 0 {
		maxRecords = 3
	}
	v, err := decodeAny(raw)
	if err != nil || v == nil {
		return "API вернул пустой ответ."
	}
	recs, _ := collectRecords(v)
	if len(recs) == 0 {
		return "API вернул пустой ответ."
	}
	if len(recs) > maxRecords {
		recs = recs[:maxRecords]
	}
	lines := make([]string, 0, len(recs))
	for _, rec := range recs {
		line := formatRecord("", rec, allowPII)
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		if b, err := json.Marshal(sanitizeJSONValue(v, allowPII)); err == nil {
			return truncateRunes(string(b), 300)
		}
		return "API вернул ответ."
	}
	return truncateRunes(strings.Join(lines, " | "), 400)
}

func matchedCount(raw json.RawMessage) (string, bool) {
	v, err := decodeAny(raw)
	if err != nil {
		return "", false
	}
	return findNormalizedKey(v, "matchedcount")
}

func findNormalizedKey(v any, target string) (string, bool) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if normalizedKey(k) == target && isScalar(x[k]) {
				if s := scalarText(x[k]); s != "" {
					return s, true
				}
			}
		}
		for _, k := range keys {
			if s, ok := findNormalizedKey(x[k], target); ok {
				return s, true
			}
		}
	case []any:
		for _, item := range x {
			if s, ok := findNormalizedKey(item, target); ok {
				return s, true
			}
		}
	}
	return "", false
}

// safeErrorText converts any connector error into a token-free, PII-redacted
// description suitable for a chat reply.
func safeErrorText(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "превышено время ожидания"
	}
	if errors.Is(err, context.Canceled) {
		return "запрос отменён"
	}
	var ae *APIError
	if errors.As(err, &ae) {
		msg := ae.PublicMessage()
		if errors.Is(err, ErrWriteNotRetried) {
			msg += " (запись не повторялась автоматически; проверьте состояние чтением)"
		}
		return redactPII(msg)
	}
	if errors.Is(err, ErrWriteNotRetried) {
		base := err.Error()
		// A wrapped network error can contain the URL but never the token; keep
		// the reply short.
		return truncateRunes(redactPII(base), 240)
	}
	return truncateRunes(redactPII(err.Error()), 240)
}

// SafeErrorText returns a safe description of err with the client's token
// masked even if a transport error ever echoed it.
func (c *Client) SafeErrorText(err error) string {
	msg := safeErrorText(err)
	if c != nil && c.token != "" {
		msg = strings.ReplaceAll(msg, c.token, "[скрыто]")
	}
	return msg
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }
