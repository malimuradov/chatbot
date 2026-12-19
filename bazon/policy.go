// Package bazon is a tiny stdlib-only connector to the Bazon External API 2.0.
//
// The method access levels below are hard-coded on purpose: no rule file, model
// or caller can turn a write into a read or add an unknown method. Every call
// is checked before any network I/O.
package bazon

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// AccessLevel is the hard-coded risk class of an API method.
type AccessLevel string

const (
	// LevelRead only reads data.
	LevelRead AccessLevel = "read"
	// LevelWrite changes data but is not a final money/document transaction.
	LevelWrite AccessLevel = "write"
	// LevelCritical completes/reverts/pays/refunds/issues/cancels documents.
	LevelCritical AccessLevel = "write_critical"
	// LevelUnknown is returned for methods not present in the allowlists.
	LevelUnknown AccessLevel = "unknown"
)

// Limits from the API contract.
const (
	MaxBatchCalls = 100 // batch may contain at most 100 calls
	MaxPageLimit  = 500 // pagination limit is capped at 500
)

var readMethods = map[string]struct{}{
	"getSales":               {},
	"getSalesItems":          {},
	"getProducts":            {},
	"getProduct":             {},
	"getStorages":            {},
	"getReturns":             {},
	"getWriteoffs":           {},
	"getMovings":             {},
	"getIncomes":             {},
	"getOperations":          {},
	"getInventoryChanges":    {},
	"getProductPriceLog":     {},
	"getProductFieldLog":     {},
	"getPaysources":          {},
	"getCompanySettings":     {},
	"getCarsrcs":             {},
	"getCarsrc":              {},
	"getPartnames":           {},
	"getCategoryChars":       {},
	"getReceipts":            {},
	"getReceipt":             {},
	"getOrders":              {},
	"getDocumentPaidSources": {},
	"isDocumentLocked":       {},
	"getContractors":         {},
	"getUsers":               {},
	"batch":                  {},
}

var writeMethods = map[string]struct{}{
	"setProducts":         {},
	"setContractor":       {},
	"incomeCreate":        {},
	"incomeCreateProduct": {},
	"incomeAddItems":      {},
	"incomeEditData":      {},
	"saleCreate":          {},
	"saleEditItemAmount":  {},
	"saleEditItemCost":    {},
	"addProductPictures":  {},
}

var criticalMethods = map[string]struct{}{
	"incomeComplete": {},
	"incomeRevert":   {},
	"salePay":        {},
	"saleRefund":     {},
	"saleIssue":      {},
	"saleCancel":     {},
}

// LevelOf returns the hard-coded access level of method. ok is false for any
// method outside the three allowlists.
func LevelOf(method string) (AccessLevel, bool) {
	if _, ok := readMethods[method]; ok {
		return LevelRead, true
	}
	if _, ok := writeMethods[method]; ok {
		return LevelWrite, true
	}
	if _, ok := criticalMethods[method]; ok {
		return LevelCritical, true
	}
	return LevelUnknown, false
}

// IsReadMethod reports whether method is a known READ method (batch included).
func IsReadMethod(method string) bool {
	lvl, ok := LevelOf(method)
	return ok && lvl == LevelRead
}

// IsWrite reports whether the level modifies data.
func (l AccessLevel) IsWrite() bool {
	return l == LevelWrite || l == LevelCritical
}

func (l AccessLevel) allowed(chat string, allowlist map[string]struct{}) bool {
	_, ok := allowlist[chat]
	return ok
}

// WriteMethods returns a sorted copy of the hard-coded WRITE allowlist.
func WriteMethods() []string { return sortedSet(writeMethods) }

// CriticalMethods returns a sorted copy of the hard-coded WRITE_CRITICAL list.
func CriticalMethods() []string { return sortedSet(criticalMethods) }

// ReadMethods returns a sorted copy of the hard-coded READ allowlist.
func ReadMethods() []string { return sortedSet(readMethods) }

func sortedSet(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ErrInvalidBatch is returned when batch contains a non-READ call, an unknown
// method, a nested batch or more than MaxBatchCalls calls.
var ErrInvalidBatch = errors.New("batch принимает только READ-методы, не более 100 вызовов")

// batchRequest is one call inside POST /batch. The documented request body is
// {"request":[{"method":"getSales","params":{...}}, ...]}.
type batchRequest struct {
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

// BatchMethods extracts and validates the nested call names from the supported
// batch shapes:
//
//	{"request": [{"method": "getProducts", "params": {...}}, ...]} // documented
//	{"calls": [...]}, {"requests": [...]}, {"batch": [...]}         // aliases
//	[{"method": "getProducts"}, ...]
//	{"getProducts": {...}, "getStorages": {...}}
//
// Anything ambiguous is rejected rather than guessed.
func BatchMethods(params any) ([]string, error) {
	reqs, err := parseBatch(params)
	if err != nil {
		return nil, err
	}
	methods := make([]string, len(reqs))
	for i, r := range reqs {
		methods[i] = r.Method
	}
	return methods, nil
}

// encodeBatch converts any supported batch shape to the documented request
// body {"request":[{"method":...,"params":...}]}.
func encodeBatch(params any) ([]byte, error) {
	reqs, err := parseBatch(params)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"request": reqs})
}

func parseBatch(params any) ([]batchRequest, error) {
	switch p := params.(type) {
	case json.RawMessage:
		if len(strings.TrimSpace(string(p))) == 0 {
			return nil, fmt.Errorf("%w: пустой batch", ErrInvalidBatch)
		}
		var v any
		if err := json.Unmarshal(p, &v); err != nil {
			return nil, fmt.Errorf("%w: некорректный JSON", ErrInvalidBatch)
		}
		return parseBatch(v)
	case []byte:
		return parseBatch(json.RawMessage(p))
	case []any:
		return parseBatchList(p)
	case []map[string]any:
		list := make([]any, len(p))
		for i := range p {
			list[i] = p[i]
		}
		return parseBatchList(list)
	case map[string]any:
		for _, key := range []string{"request", "calls", "requests", "batch"} {
			v, ok := p[key]
			if !ok {
				continue
			}
			switch list := v.(type) {
			case []any:
				return parseBatchList(list)
			case []map[string]any:
				conv := make([]any, len(list))
				for i := range list {
					conv[i] = list[i]
				}
				return parseBatchList(conv)
			default:
				return nil, fmt.Errorf("%w: %s должен быть массивом", ErrInvalidBatch, key)
			}
		}
		if len(p) == 0 {
			return nil, fmt.Errorf("%w: пустой batch", ErrInvalidBatch)
		}
		// Legacy map form {"getProducts": {...}}.
		keys := make([]string, 0, len(p))
		for k := range p {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		items := make([]map[string]any, 0, len(keys))
		for _, k := range keys {
			params := p[k]
			if params != nil {
				if _, ok := params.(map[string]any); !ok {
					return nil, fmt.Errorf("%w: params метода %s должен быть объектом", ErrInvalidBatch, k)
				}
			}
			items = append(items, map[string]any{"method": k, "params": params})
		}
		return parseBatchListMaps(items)
	default:
		return nil, fmt.Errorf("%w: неподдерживаемый формат параметров", ErrInvalidBatch)
	}
}

func parseBatchList(items []any) ([]batchRequest, error) {
	maps := make([]map[string]any, 0, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: элемент %d не объект", ErrInvalidBatch, i+1)
		}
		maps = append(maps, m)
	}
	return parseBatchListMaps(maps)
}

func parseBatchListMaps(items []map[string]any) ([]batchRequest, error) {
	if len(items) == 0 || len(items) > MaxBatchCalls {
		return nil, fmt.Errorf("%w: вызовов %d, допустимо 1..%d", ErrInvalidBatch, len(items), MaxBatchCalls)
	}
	out := make([]batchRequest, 0, len(items))
	for i, m := range items {
		// Some batch formats carry an explicit HTTP verb; anything but GET is
		// a write attempt and is rejected.
		for _, vk := range []string{"httpMethod", "http_method", "verb", "requestMethod"} {
			if raw, exists := m[vk]; exists {
				verb := strings.ToUpper(strings.TrimSpace(fmt.Sprint(raw)))
				if verb != "" && verb != "GET" {
					return nil, fmt.Errorf("%w: элемент %d использует %s, разрешён только GET", ErrInvalidBatch, i+1, verb)
				}
			}
		}
		raw, ok := m["method"]
		if !ok {
			return nil, fmt.Errorf("%w: у элемента %d нет method", ErrInvalidBatch, i+1)
		}
		method, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("%w: method элемента %d не строка", ErrInvalidBatch, i+1)
		}
		method = strings.TrimSpace(method)
		if method == "" {
			return nil, fmt.Errorf("%w: пустой method у элемента %d", ErrInvalidBatch, i+1)
		}
		lvl, known := LevelOf(method)
		if !known || lvl != LevelRead {
			return nil, fmt.Errorf("%w: метод %q не является READ-методом", ErrInvalidBatch, method)
		}
		if method == "batch" {
			return nil, fmt.Errorf("%w: вложенный batch запрещён", ErrInvalidBatch)
		}
		var params any
		if p, exists := m["params"]; exists && p != nil {
			switch pv := p.(type) {
			case map[string]any:
				params = pv
			case json.RawMessage:
				var obj map[string]any
				if err := json.Unmarshal(pv, &obj); err != nil {
					return nil, fmt.Errorf("%w: params элемента %d должен быть объектом", ErrInvalidBatch, i+1)
				}
				params = obj
			default:
				return nil, fmt.Errorf("%w: params элемента %d должен быть объектом", ErrInvalidBatch, i+1)
			}
		}
		out = append(out, batchRequest{Method: method, Params: params})
	}
	return out, nil
}

// NormalizePage validates and clamps pagination parameters. limit is capped by
// MaxPageLimit and must be positive; offset must not be negative. The input map
// is never modified.
func NormalizePage(params map[string]any) (map[string]any, error) {
	if params == nil {
		return nil, nil
	}
	out := make(map[string]any, len(params)+2)
	for k, v := range params {
		out[k] = v
	}
	if raw, ok := out["limit"]; ok {
		n, err := toInt(raw)
		if err != nil {
			return nil, fmt.Errorf("limit: %w", err)
		}
		if n < 1 {
			n = 1
		}
		if n > MaxPageLimit {
			n = MaxPageLimit
		}
		out["limit"] = n
	}
	if raw, ok := out["offset"]; ok {
		n, err := toInt(raw)
		if err != nil {
			return nil, fmt.Errorf("offset: %w", err)
		}
		if n < 0 {
			return nil, fmt.Errorf("offset must be >= 0, got %d", n)
		}
		out["offset"] = n
	}
	return out, nil
}

// Page builds pagination parameters with the limit clamped to 1..500.
func Page(limit, offset int) map[string]any {
	if limit < 1 {
		limit = 1
	}
	if limit > MaxPageLimit {
		limit = MaxPageLimit
	}
	if offset < 0 {
		offset = 0
	}
	return map[string]any{"limit": limit, "offset": offset}
}

func toInt(v any) (int, error) {
	switch n := v.(type) {
	case int:
		return n, nil
	case int8:
		return int(n), nil
	case int16:
		return int(n), nil
	case int32:
		return int(n), nil
	case int64:
		return int(n), nil
	case uint:
		return int(n), nil
	case uint8:
		return int(n), nil
	case uint16:
		return int(n), nil
	case uint32:
		return int(n), nil
	case uint64:
		return int(n), nil
	case float32:
		if float64(n) != float64(int(n)) {
			return 0, fmt.Errorf("ожидается целое число, получено %v", n)
		}
		return int(n), nil
	case float64:
		if n != float64(int(n)) {
			return 0, fmt.Errorf("ожидается целое число, получено %v", n)
		}
		return int(n), nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, fmt.Errorf("ожидается целое число, получено %q", n)
		}
		return i, nil
	case json.Number:
		i, err := strconv.Atoi(strings.TrimSpace(n.String()))
		if err != nil {
			return 0, fmt.Errorf("ожидается целое число, получено %q", n.String())
		}
		return i, nil
	default:
		return 0, fmt.Errorf("ожидается целое число, получено %T", v)
	}
}
