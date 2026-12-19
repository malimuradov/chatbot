package bazon

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// ExplicitWriteRequest is deliberately strict: the message must start with an
// imperative verb (optionally after "пожалуйста"). A question such as "как
// создать продажу?" or a statement never counts as a write request.
func ExplicitWriteRequest(text string) bool {
	fields := strings.Fields(normalizeWords(text))
	if len(fields) == 0 {
		return false
	}
	if isWriteTrigger(fields[0]) {
		return true
	}
	if (fields[0] == "пожалуйста" || fields[0] == "плиз") && len(fields) > 1 {
		return isWriteTrigger(fields[1])
	}
	return false
}

func isWriteTrigger(w string) bool {
	_, ok := writeTriggers[w]
	return ok
}

var writeTriggers = map[string]struct{}{
	"создай": {}, "создайте": {},
	"добавь": {}, "добавьте": {},
	"измени": {}, "измените": {},
	"поменяй": {}, "поменяйте": {},
	"обнови": {}, "обновите": {},
	"загрузи": {}, "загрузите": {},
	"установи": {}, "установите": {},
	"поставь": {}, "поставьте": {},
	"проведи": {}, "проведите": {},
	"заверши": {}, "завершите": {},
	"отмени": {}, "отмените": {},
	"откати": {}, "откатите": {},
	"оплати": {}, "оплатите": {},
	"верни": {}, "верните": {},
	"выдай": {}, "выдайте": {},
	"спиши": {}, "спишите": {},
	"прими": {}, "примите": {},
	"сохрани": {}, "сохраните": {},
	"заполни": {}, "заполните": {},
	"привяжи": {}, "привяжите": {},
	"отвяжи": {}, "отвяжите": {},
	"удали": {}, "удалите": {},
	"сделай": {}, "сделайте": {},
	"оформи": {}, "оформите": {},
	"закрой": {}, "закройте": {},
	"открой": {}, "откройте": {},
	"подтверди": {}, "подтвердите": {},
	"переведи": {}, "переведите": {},
}

type writeIntent struct {
	Method string
	Params map[string]any
}

var (
	idRe = regexp.MustCompile(`(?i)(?:№|#|\bid\b|номер(?:\s+(?:документа|продажи|прихода|сделки|товара|контрагента))?|документ[а-яё]*|приход[а-яё]*|продаж[а-яё]*|сделк[а-яё]*|контрагент[а-яё]*|пользовател[а-яё]*|товар[а-яё]*|заказ[а-яё]*|чек[а-яё]*)\s*[:=№#]?\s*(\d{1,12})`)

	sumRe    = regexp.MustCompile(`(?i)(?:на\s+сумму|сумм[а-яё]*|стоимост[а-яё]*|цен[а-яё]*|по\s+цене|оплат[а-яё]*\s+на)\s*[:=]?\s*(\d+(?:[.,]\d{1,2})?)`)
	sumRubRe = regexp.MustCompile(`(?i)(\d+(?:[.,]\d{1,2})?)\s*(?:руб|₽|р\.)`)
)

func extractID(text string) (int, bool) {
	m := idRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func extractSum(text string) (any, string, bool) {
	raw := ""
	if m := sumRe.FindStringSubmatch(text); len(m) == 2 {
		raw = m[1]
	} else if m := sumRubRe.FindStringSubmatch(text); len(m) == 2 {
		raw = m[1]
	}
	if raw == "" {
		return nil, "", false
	}
	norm := strings.ReplaceAll(raw, ",", ".")
	if v, err := strconv.ParseFloat(norm, 64); err == nil {
		if v == float64(int64(v)) {
			n := int(v)
			return n, strconv.Itoa(n), true
		}
		return v, raw, true
	}
	return nil, raw, false
}

func extractJSONObject(text string) map[string]any {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text[start:end+1]), &m); err != nil {
		return nil
	}
	return m
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func containsAny(t string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(t, sub) {
			return true
		}
	}
	return false
}

func containsWord(t string, words ...string) bool {
	fields := strings.Fields(t)
	for _, w := range words {
		for _, f := range fields {
			if f == w {
				return true
			}
		}
	}
	return false
}

// detectWriteIntent chooses a write method from free text. It does not check
// whether the message is an explicit request: Service distinguishes a direct
// command from a how-to question. Order is significant: critical and specific
// actions are matched before the generic create/change rules.
func detectWriteIntent(text string) (writeIntent, bool) {
	t := normalizeWords(text)
	if t == "" {
		return writeIntent{}, false
	}
	method := ""
	switch {
	case containsAny(t, "incomecomplete"):
		method = "incomeComplete"
	case containsAny(t, "incomerevert"):
		method = "incomeRevert"
	case containsAny(t, "salepay"):
		method = "salePay"
	case containsAny(t, "salerefund"):
		method = "saleRefund"
	case containsAny(t, "saleissue"):
		method = "saleIssue"
	case containsAny(t, "salecancel"):
		method = "saleCancel"
	case containsAny(t, "setproducts"):
		method = "setProducts"
	case contains(t, "приход") && containsAny(t, "заверш", "провед", "закры", "complete"):
		method = "incomeComplete"
	case contains(t, "приход") && containsAny(t, "отмен", "откат", "revert"):
		method = "incomeRevert"
	case containsAny(t, "продаж", "сделк", "заказ") && containsAny(t, "оплат", "оплач", "pay"):
		method = "salePay"
	case containsAny(t, "продаж", "сделк") && containsAny(t, "верн", "возврат", "refund"):
		method = "saleRefund"
	case containsAny(t, "продаж", "сделк", "товар") && containsAny(t, "выдай", "выдать", "выдач", "issue"):
		method = "saleIssue"
	case containsAny(t, "продаж", "сделк") && containsAny(t, "отмен", "cancel"):
		method = "saleCancel"

	case contains(t, "приход") && containsAny(t, "добав", "позици", "строк"):
		method = "incomeAddItems"
	case contains(t, "приход") && containsAny(t, "товар", "позици") && containsAny(t, "создай", "создать", "сформ", "нов"):
		method = "incomeCreateProduct"
	case contains(t, "приход") && containsAny(t, "измен", "обнов", "исправ", "правк"):
		method = "incomeEditData"
	case contains(t, "приход") && containsAny(t, "создай", "создать", "оформ", "новый", "новая", "открой"):
		method = "incomeCreate"

	case containsAny(t, "себестоимост", "закупочн") && containsAny(t, "измен", "помен", "поставь", "обнов", "цен", "стоимост", "сумм"):
		method = "saleEditItemCost"
	case containsAny(t, "продаж", "сделк", "позици") && containsAny(t, "цен", "сумм", "стоимост", "количеств") &&
		containsAny(t, "измен", "помен", "поставь", "обнов"):
		method = "saleEditItemAmount"
	case containsAny(t, "продаж", "сделк") && containsAny(t, "создай", "создать", "оформ", "новый", "новая", "открой"):
		method = "saleCreate"

	case contains(t, "контрагент") && containsAny(t, "измен", "обнов", "создай", "добав", "сохран", "помен"):
		method = "setContractor"
	case containsAny(t, "фото", "фотограф", "картинк") && containsAny(t, "добав", "загруз", "прикреп", "обнов", "замен"):
		method = "addProductPictures"
	case containsAny(t, "товар", "позици", "каталог") &&
		(containsAny(t, "загруз", "импорт", "массов", "обнов", "выгруз") ||
			(containsAny(t, "измен") && !containsAny(t, "цен", "приход", "продаж", "сделк", "контрагент", "фото"))) &&
		!containsAny(t, "приход", "продаж", "сделк"):
		method = "setProducts"
	}
	if method == "" {
		return writeIntent{}, false
	}

	params := map[string]any{}
	id, hasID := extractID(text)
	sum, _, hasSum := extractSum(text)
	switch method {
	case "setProducts":
		// setProducts takes the documented body {"ids":[...], "dry_run":bool, "fields":[...]}.
		// It is accepted as a JSON object in the message; dry_run is forced by Service.
		if payload := extractJSONObject(text); payload != nil {
			params = payload
		}
	case "addProductPictures":
		if hasID {
			params["product_id"] = id
		}
	case "incomeCreate":
		if hasID {
			params["storage_id"] = id
		}
	case "saleCreate":
		if hasID {
			params["contractor_id"] = id
		}
	case "incomeComplete", "incomeRevert", "incomeEditData", "incomeAddItems", "incomeCreateProduct", "saleIssue", "saleCancel":
		if hasID {
			params["document_id"] = id
		}
	case "salePay", "saleRefund":
		if hasID {
			params["document_id"] = id
		}
		if hasSum {
			params["sum"] = sum
		}
	case "saleEditItemCost":
		if hasID {
			params["document_id"] = id
		}
		if hasSum {
			params["cost"] = sum
		}
	case "saleEditItemAmount":
		if hasID {
			params["document_id"] = id
		}
		if hasSum {
			params["amount"] = sum
		}
	case "setContractor":
		if hasID {
			params["id"] = id
		}
	}
	return writeIntent{Method: method, Params: params}, true
}

var lowerReadMethods = func() map[string]string {
	m := make(map[string]string)
	for name := range readMethods {
		if name == "batch" {
			continue
		}
		m[strings.ToLower(name)] = name
	}
	return m
}()

var genuineDataPlural = []string{
	"продажи", "приходы", "заказы", "возвраты", "списания", "перемещения",
	"операции", "чеки", "склады", "пользователи", "сотрудники",
	"контрагенты", "поставщики", "остатки",
}

var strongDataCues = []string{
	"покажи", "покажите", "список", "списком", "сколько", "какие", "каких",
	"какая", "какой", "найди", "найдите", "выведи", "выведите", "дай", "дайте",
	"статус", "отчет", "отчёт", "данные", "информация", "в базе", "в системе",
	"bazon", "базон",
}

var customerIntentCues = []string{
	"доставк", "гарант", "можно ли", "как ", "почему", "зачем", "где мой",
	"оформить доставку", "оформление", "сроки", "условия",
}

type readIntent struct {
	Method string
	Params map[string]any
}

func detectReadIntent(text string) (readIntent, bool) {
	t := normalizeWords(text)
	if t == "" {
		return readIntent{}, false
	}
	hasStrong := containsAny(t, strongDataCues...)
	hasPlural := containsWord(t, genuineDataPlural...)
	if !hasStrong && !hasPlural {
		return readIntent{}, false
	}
	if !hasStrong && containsAny(t, customerIntentCues...) {
		return readIntent{}, false
	}

	// Explicit method name in the message takes precedence: "покажи getProducts".
	for _, f := range strings.Fields(t) {
		if method, ok := lowerReadMethods[f]; ok {
			p := map[string]any{}
			if method == "getCategoryChars" {
				if id, ok := extractID(text); ok {
					p["category_id"] = id
				}
			} else {
				addExtractedReadID(method, p, text)
			}
			return readIntent{Method: method, Params: p}, true
		}
	}

	params := map[string]any{}
	switch {
	case contains(t, "настройк") && contains(t, "компан"):
		return readIntent{Method: "getCompanySettings", Params: params}, true
	case containsAny(t, "пользовател", "сотрудник"):
		return readIntent{Method: "getUsers", Params: params}, true
	case containsAny(t, "контрагент", "поставщик", "клиент"):
		return readIntent{Method: "getContractors", Params: params}, true
	case contains(t, "склад") && !containsAny(t, "остат", "товар", "запчаст", "позиц"):
		return readIntent{Method: "getStorages", Params: params}, true
	case contains(t, "продаж") && containsAny(t, "позици", "состав", "строк"):
		addExtractedReadID("getSalesItems", params, text)
		return readIntent{Method: "getSalesItems", Params: params}, true
	case containsAny(t, "продаж", "сделк"):
		addExtractedReadID("getSales", params, text)
		return readIntent{Method: "getSales", Params: params}, true
	case contains(t, "заказ"):
		return readIntent{Method: "getOrders", Params: params}, true
	case containsAny(t, "приход", "поступлен"):
		addExtractedReadID("getIncomes", params, text)
		return readIntent{Method: "getIncomes", Params: params}, true
	case contains(t, "возврат"):
		addExtractedReadID("getReturns", params, text)
		return readIntent{Method: "getReturns", Params: params}, true
	case contains(t, "списан"):
		addExtractedReadID("getWriteoffs", params, text)
		return readIntent{Method: "getWriteoffs", Params: params}, true
	case contains(t, "перемещен"):
		addExtractedReadID("getMovings", params, text)
		return readIntent{Method: "getMovings", Params: params}, true
	case containsAny(t, "инвентаризац", "изменения остатк", "изменений остатк"):
		return readIntent{Method: "getInventoryChanges", Params: params}, true
	case contains(t, "операц"):
		return readIntent{Method: "getOperations", Params: params}, true
	case containsAny(t, "истори цен", "productpricelog"):
		addExtractedReadID("getProductPriceLog", params, text)
		return readIntent{Method: "getProductPriceLog", Params: params}, true
	case containsAny(t, "истори изм", "productfieldlog"):
		addExtractedReadID("getProductFieldLog", params, text)
		return readIntent{Method: "getProductFieldLog", Params: params}, true
	case containsAny(t, "источник оплат", "paysources"):
		return readIntent{Method: "getPaysources", Params: params}, true
	case containsAny(t, "чек", "квитанц"):
		return readIntent{Method: "getReceipts", Params: params}, true
	case containsAny(t, "товар", "запчаст", "позици", "каталог", "остат", "продукт"):
		if id, ok := extractID(text); ok && !containsAny(t, "сколько", "все", "список", "позиции") {
			params["id"] = id
			return readIntent{Method: "getProduct", Params: params}, true
		}
		return readIntent{Method: "getProducts", Params: params}, true
	}
	return readIntent{}, false
}

// addExtractedReadID fills the documented id parameter name when the message
// mentions an entity id. Methods without id parameters ignore it.
func addExtractedReadID(method string, params map[string]any, text string) {
	id, ok := extractID(text)
	if !ok {
		return
	}
	switch method {
	case "getSalesItems":
		params["document_ids"] = []int{id}
	case "getDocumentPaidSources", "isDocumentLocked":
		params["document_id"] = id
	case "getCarsrc", "getProduct", "getProductPriceLog", "getProductFieldLog", "getReceipt":
		params["id"] = id
	case "getUsers", "getCompanySettings", "getStorages", "getPaysources", "getCategoryChars", "getOrders":
		// no single-id parameter for these methods
	default:
		// list methods accept ids[] only when explicitly requested; do not guess
		// from arbitrary numbers in the question.
	}
}

// isPaginatedRead lists READ methods that document limit/offset query
// parameters. getUsers, getOrders, getCategoryChars, getDocumentPaidSources and
// isDocumentLocked do not accept pagination and must not receive it.
func isPaginatedRead(method string) bool {
	switch method {
	case "getSales", "getSalesItems", "getProducts", "getStorages", "getReturns",
		"getWriteoffs", "getMovings", "getIncomes", "getOperations",
		"getInventoryChanges", "getProductPriceLog", "getProductFieldLog",
		"getPaysources", "getCarsrcs", "getPartnames",
		"getReceipts", "getContractors":
		return true
	}
	return false
}

// normalizeWords lowercases, maps ё to е and turns punctuation into spaces,
// keeping Latin and Cyrillic letters and digits.
func normalizeWords(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}
