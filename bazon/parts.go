package bazon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// URL and error helpers used by the parts flow and shared with the bridge
// link policy. Only absolute http(s) URLs with a host are accepted.
func parseHTTPURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("not an absolute http(s) url")
	}
	return u, nil
}

func isHTTPURL(raw string) bool {
	_, err := parseHTTPURL(raw)
	return err == nil
}

func isHTTPStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.StatusCode == status
}

// Donor-based selection of used parts.
//
// The flow uses only documented Bazon External API 2.0 methods and fields:
//
//   - getPartnames (dictionary of part names);
//   - getCarsrc / getCarsrcs (donor cards: number, mark, model, year, ...);
//   - getProducts with category_id=1, carsrc_number=<donor>, in_stock_filter=available
//     and with=chars_full (chars.chars_part holds partname_id/name, side/axis and
//     the original manufacturer number mfrnumber);
//   - getProduct is not needed: everything shown comes from the getProducts payload.
//
// Only data actually present in payloads is shown to the customer. Photos are
// returned as URLs from the real product payload (Outcome.Photos); the bridge
// downloads and uploads them as images instead of sending links. After the
// customer approves an option, AvitoResolver is asked for an Avito listing link
// by the original part number (mfrnumber); only avito.ru links are ever sent.

const (
	partsCategoryID       = 1
	partsPageLimit        = 500
	partnamesMaxPages     = 10
	donorScanMaxPages     = 10
	productsMaxPages      = 4
	partsMaxOptions       = 5
	partsMaxDonors        = 5
	partsPhotosPerOption  = 2
	partSessionMax        = 256
	photoContinuationText = "Фото прикрепляю к сообщению."
)

// AvitoQuery is everything the connector knows about the approved part when
// it asks for the Avito listing link. PartNumber is the original manufacturer
// number from chars.chars_part.mfrnumber.
type AvitoQuery struct {
	ProductID   int
	PartNumber  string
	Name        string
	DonorNumber string
}

// AvitoResolver returns the Avito listing URL for an approved part. The
// connector validates that the returned URL is an avito.ru link before it is
// ever shown to a customer.
type AvitoResolver interface {
	FindItemLink(ctx context.Context, q AvitoQuery) (string, error)
}

type sideKind int

const (
	sideUnknown sideKind = iota
	sideLeft
	sideRight
	sideBoth
)

type axisKind int

const (
	axisUnknown axisKind = iota
	axisFront
	axisRear
)

// partSession is the per-dialog context remembered between messages: the
// donor(s) found for the car, the part being looked for, and the options that
// were offered for selection.
type partSession struct {
	Donors     []donorInfo
	Part       partSpec
	Side       sideKind
	Axis       axisKind
	Candidates []partCandidate
	// Current is the first shown position (or the position resolved by its
	// article). Its donor is preferred for follow-up questions about another
	// part of the same car.
	Current    partCandidate
	HasCurrent bool
}

type partSpec struct {
	ID        string
	Name      string
	KeyTokens []string
}

type partnameInfo struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	EthalonName string `json:"ethalon_name"`
}

type donorInfo struct {
	ID           int      `json:"id"`
	Number       string   `json:"number"`
	Mark         string   `json:"mark"`
	Model        string   `json:"model"`
	Year         string   `json:"year"`
	Status       string   `json:"status"`
	PicturesURLs []string `json:"pictures_urls"`
}

type partCandidate struct {
	Product productInfo
	Donor   donorInfo
}

// strField accepts both JSON strings and JSON numbers/scalars for fields that
// the API documents as strings but may serialize as numbers.
type strField string

func (s *strField) UnmarshalJSON(b []byte) error {
	t := strings.TrimSpace(string(b))
	if t == "" || t == "null" {
		*s = ""
		return nil
	}
	if b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = strField(strings.TrimSpace(v))
		return nil
	}
	*s = strField(strings.TrimSpace(strings.Trim(t, `"`)))
	return nil
}

type partChars struct {
	PartnameID   strField `json:"partname_id"`
	PartnameName strField `json:"partname_name"`
	Carsrc       strField `json:"carsrc"`
	CarsrcMark   strField `json:"carsrc_mark"`
	CarsrcModel  strField `json:"carsrc_model"`
	CarsrcYear   strField `json:"carsrc_year"`
	FrontBack    strField `json:"front_back"`
	LeftRight    strField `json:"left_right"`
	Manufacturer strField `json:"manufacturer"`
	MfrNumber    strField `json:"mfrnumber"`
	CrossNumbers strField `json:"crossnumbers"`
}

type productChars struct {
	Condition strField  `json:"condition"`
	CharsPart partChars `json:"chars_part"`
}

type storageStock struct {
	StorageID      int     `json:"storage_id"`
	Amount         float64 `json:"amount"`
	Reserved       float64 `json:"reserved"`
	MovingAmount   float64 `json:"moving_amount"`
	MovingReserved float64 `json:"moving_reserved"`
}

type productInfo struct {
	ID           int            `json:"id"`
	Name         string         `json:"name"`
	Used         strField       `json:"used"`
	Price        *float64       `json:"price"`
	Amount       *int           `json:"amount"`
	Reserved     *int           `json:"reserved"`
	InStorages   strField       `json:"in_storages"`
	ByStorages   []storageStock `json:"by_storages"`
	PicturesURLs []string       `json:"pictures_urls"`
	Chars        productChars   `json:"chars"`
}

var (
	donorCueRe   = regexp.MustCompile(`(?i)(?:донор[а-яё]*|разборк[а-яё]*|кузов[а-яё]*)[^0-9a-zа-яё]{0,6}([0-9a-zа-яё-]*\d[0-9a-zа-яё-]*)`)
	partYearRe   = regexp.MustCompile(`\b(?:19[5-9]\d|20[0-3]\d)\b`)
	steerWheelRe = regexp.MustCompile(`(?:прав|лев)[а-я]*\s+рул[а-я]*`)
	// partArticleRe matches manufacturer part numbers such as 81110-33A70,
	// 8K0941005 or 06A103351. A hyphen, slash or a letter group is required so
	// years, prices and donor numbers are not mistaken for articles.
	partArticleRe = regexp.MustCompile(`(?i)\b(?:\d{3,6}[-/][0-9a-z]{2,8}(?:[-/][0-9a-z]{1,8})?|\d{2,6}[a-z]{1,4}\d{2,8})\b`)
)

var partStopwords = func() map[string]struct{} {
	words := []string{
		"есть", "ли", "в", "во", "на", "для", "под", "по", "с", "со", "у", "к", "от", "до", "из", "и", "или", "а", "но", "же", "бы", "не", "нет", "да",
		"нужен", "нужна", "нужно", "нужны", "надо", "ищу", "ищем", "куплю", "купить", "хочу", "продайте", "продаете", "продаёте",
		"есть", "можно", "подскажите", "скажите", "пожалуйста", "спасибо", "здравствуйте", "привет", "приветствую", "добрый", "доброе", "день", "вечер", "утро", "хай",
		"срочно", "сегодня", "завтра", "цена", "цену", "стоимость", "сколько", "стоит", "наличие", "наличии", "остаток", "остатки", "осталось", "остались",
		"фото", "фотки", "фотографию", "фотографии", "фотография", "картинку", "картинки", "изображения", "снимки",
		"покажи", "покажите", "пришлите", "скиньте", "дай", "дайте", "все", "ещё", "еще", "дополнительные", "больше",
		"состояние", "доставка", "самовывоз", "оплата", "гарантия", "возврат", "качество", "оригинал", "аналог", "новый", "новая", "новое", "новые", "бу",
		"вариант", "варианты", "номер", "деталь", "детали", "запчасть", "запчасти", "запчастей",
		"левая", "левое", "левый", "левые", "левого", "левой", "левую", "левом", "слева",
		"правая", "правое", "правый", "правые", "правого", "правой", "правую", "правом", "справа",
		"передняя", "переднее", "передний", "передние", "переднего", "передней", "переднюю", "переднем", "спереди",
		"задняя", "заднее", "задний", "задние", "заднего", "задней", "заднюю", "заднем", "сзади",
		"обе", "оба", "обеих", "двух", "сторон",
		"первый", "первая", "первое", "первую", "первого", "первой", "второй", "вторая", "второе", "вторую", "второго",
		"третий", "третья", "третье", "третью", "третьего", "четвертый", "четвертая", "четвертую", "пятый", "пятая", "пятую",
		"а", "ну", "вот", "это", "этот", "эта", "такой", "такая", "такое", "какой", "какая", "какие", "что", "чем", "где", "как",
		"еще", "ещё", "также", "тоже", "только", "уже", "будет", "будут", "был", "была", "были", "вас", "вам", "ваши", "ваш", "ваша", "мы", "вы", "мне", "нам",
		"авто", "автомобиль", "автомобиля", "машина", "машины", "марка", "марку", "модель", "модели", "год", "года", "годов", "кузов", "донор", "донора", "разборка", "разборки",
	}
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[normalizeWords(w)] = struct{}{}
	}
	return m
}()

var partnameNoise = func() map[string]struct{} {
	words := []string{"для", "под", "на", "в", "во", "с", "со", "и", "к", "от", "до", "по", "из", "не", "б", "у", "новый", "новая", "новое", "новые", "бу", "авто"}
	m := make(map[string]struct{}, len(words))
	for _, w := range words {
		m[normalizeWords(w)] = struct{}{}
	}
	return m
}()

// SetAvitoResolver installs the Avito listing resolver used after a customer
// approves one of the offered options.
func (s *Service) SetAvitoResolver(r AvitoResolver) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.avito = r
	s.mu.Unlock()
}

func (s *Service) partSessionSnapshot(key string) *partSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps := s.parts[key]
	if ps == nil {
		return nil
	}
	cp := *ps
	cp.Donors = append([]donorInfo(nil), ps.Donors...)
	cp.Candidates = append([]partCandidate(nil), ps.Candidates...)
	return &cp
}

func (s *Service) savePartSession(key string, ps *partSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.parts == nil {
		s.parts = make(map[string]*partSession)
	}
	if _, exists := s.parts[key]; !exists && len(s.parts) >= partSessionMax {
		for k := range s.parts {
			if k != key {
				delete(s.parts, k)
				break
			}
		}
	}
	s.parts[key] = ps
}

// IsAvitoLink reports whether raw is an http(s) URL on avito.ru or one of its
// subdomains. It is the single link policy used for Avito chats: every other
// link is rejected or stripped before a draft can be sent.
func IsAvitoLink(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, " \t\r\n<>\"'") {
		return false
	}
	u, err := parseHTTPURL(raw)
	if err != nil || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	return host == "avito.ru" || strings.HasSuffix(host, ".avito.ru")
}

// handleParts recognizes donor/part requests, option selection and approval.
// The second return value reports whether the connector handled the message
// (true) or the bridge should continue with other answer sources (false).
func (s *Service) handleParts(ctx context.Context, sess Session, text string) (Outcome, bool) {
	key := strings.TrimSpace(sess.DialogID)
	if key == "" {
		return Outcome{}, false
	}
	norm := normalizeWords(text)
	if norm == "" {
		return Outcome{}, false
	}
	tokens := strings.Fields(norm)
	snap := s.partSessionSnapshot(key)
	photoReq := normalizePhotoRequest(sess.PhotoRequest)

	// 1. Selection or approval of an already offered option.
	if snap != nil && len(snap.Candidates) > 0 {
		n := len(snap.Candidates)
		if idx, ok := parseChoice(norm, n); ok {
			if idx < 1 || idx > n {
				return Outcome{Handled: true, Reply: fmt.Sprintf("Такого варианта нет. Доступны варианты с 1 по %d.", n)}, true
			}
			return s.resolvePartLink(ctx, key, snap.Candidates[idx-1]), true
		}
		if looksLikeApproval(norm) {
			if n == 1 {
				return s.resolvePartLink(ctx, key, snap.Candidates[0]), true
			}
			return Outcome{Handled: true, Reply: fmt.Sprintf("Уточните, пожалуйста, номер подходящего варианта (от 1 до %d).", n)}, true
		}
	}

	// 1b. Follow-up photo requests ("все фото", "ещё фото") continue from the
	// identified cards already shown for this dialog. They never re-run the
	// donor/product lookup and never invent photos when no card was identified.
	donorPhotoRequest := isDonorPhotoText(tokens)
	if photoReq != PhotoRequestNone && (sess.PhotoFollowupOnly || isPhotoContinuationText(tokens) || donorPhotoRequest) {
		if snap != nil && len(snap.Candidates) > 0 {
			return s.photoContinuationOutcome(snap, photoReq), true
		}
		if donorPhotoRequest && snap != nil {
			if photos := collectDonorPhotos(snap.Donors, 0); len(photos) > 0 {
				return Outcome{
					Handled: true, Method: "photos",
					Reply:  "Фото автомобиля прикрепляю к сообщению.",
					Photos: photos,
				}, true
			}
			return Outcome{
				Handled: true, Method: "photos",
				Reply: "У этого автомобиля нет доступных фото.",
			}, true
		}
		if photoReq == PhotoRequestAll || photoReq == PhotoRequestMore {
			return Outcome{
				Handled: true, Method: "photos",
				Reply:       "Не удалось определить карточку товара для подбора фото. Уточните, пожалуйста, автомобиль и нужную деталь.",
				NeedsAdmin:  true,
				AdminReason: "no identified Bazon card for photo request",
			}, true
		}
	}

	// 2. Parse the part/donor request.
	donorNumber := extractDonorNumber(text)
	article := extractPartArticle(text)
	side := extractSide(norm)
	axis := extractAxis(norm)
	year := extractYear(norm)

	names, err := s.loadPartnames(ctx, sess)
	if err != nil {
		if donorNumber != "" || side != sideUnknown || axis != axisUnknown || year != "" || (snap != nil && snap.Part.Name != "") {
			return Outcome{
				Handled: true, Method: "getPartnames",
				Reply: "Не удалось проверить наличие по базе Bazon. Попробуйте, пожалуйста, позже.",
				Err:   err,
			}, true
		}
		return Outcome{}, false
	}

	spec, ambiguous, matched := matchPartname(norm, names, side, axis)
	reusePart := false
	if !matched {
		if len(ambiguous) > 0 {
			return Outcome{
				Handled: true,
				Reply:   "Уточните, пожалуйста, какая именно деталь нужна: " + strings.Join(limitStrings(ambiguous, 5), ", ") + ".",
			}, true
		}
		if snap != nil && snap.Part.Name != "" &&
			(donorNumber != "" || side != sideUnknown || axis != axisUnknown || year != "" || hasFollowupCue(tokens)) {
			spec = snap.Part
			if side != sideUnknown || axis != axisUnknown {
				ts, ta := side, axis
				if ts == sideUnknown {
					ts = snap.Side
				}
				if ta == axisUnknown {
					ta = snap.Axis
				}
				spec = variantPartSpec(spec, names, ts, ta)
			}
			reusePart = true
		} else {
			return Outcome{}, false
		}
	}

	residual := residualVehicleTokens(tokens, spec)

	// 3. Resolve the donor(s): explicit donor number, remembered donor, or a
	// bounded local scan of getCarsrcs (the method has no server-side
	// mark/model/year filters, only pagination).
	var donors []donorInfo
	switch {
	case donorNumber != "":
		d, err := s.findDonorByNumber(ctx, sess, donorNumber)
		if err != nil {
			if isHTTPStatus(err, 404) {
				return Outcome{
					Handled: true, Method: "getCarsrc",
					Reply: fmt.Sprintf("Автомобиль с номером %s не найден в базе Bazon. Проверьте, пожалуйста, номер автомобиля.", donorNumber),
				}, true
			}
			return Outcome{
				Handled: true, Method: "getCarsrc",
				Reply: "Не удалось проверить данные автомобиля в Bazon. Попробуйте, пожалуйста, позже.",
				Err:   err,
			}, true
		}
		donors = []donorInfo{d}
	case article != "":
		// A manufacturer part number identifies the exact product card and
		// therefore the donor car; the rest of the request is checked against
		// that donor (for example "есть ли права" after a left headlight).
		d, err := s.findDonorByArticle(ctx, sess, article)
		if err != nil {
			if isHTTPStatus(err, 404) {
				return Outcome{
					Handled: true, Method: "getProducts",
					Reply: fmt.Sprintf("По номеру %s позиция в базе Bazon не нашлась. Проверьте, пожалуйста, номер детали.", article),
				}, true
			}
			return Outcome{
				Handled: true, Method: "getProducts",
				Reply: "Не удалось проверить номер детали в Bazon. Попробуйте, пожалуйста, позже.",
				Err:   err,
			}, true
		}
		donors = []donorInfo{d}
	case snap != nil && snap.HasCurrent && snap.Current.Donor.Number != "" &&
		(len(residual) == 0 || donorMatchesText(snap.Current.Donor, tokens)) &&
		(year == "" || yearMatchesDonor(snap.Current.Donor, year)):
		// Continue with the car of the position already shown/resolved.
		donors = []donorInfo{snap.Current.Donor}
	case snap != nil && len(snap.Donors) > 0 &&
		(len(residual) == 0 || donorMatchesText(snap.Donors[0], tokens)) &&
		(year == "" || yearMatchesDonor(snap.Donors[0], year)):
		donors = append([]donorInfo(nil), snap.Donors...)
	default:
		if len(residual) == 0 && year == "" {
			return Outcome{
				Handled: true,
				Reply:   "Укажите, пожалуйста, марку, модель и год автомобиля или его номер с разборки — проверю наличие по базе.",
			}, true
		}
		found, err := s.findDonorsByText(ctx, sess, tokens, year)
		if err != nil {
			return Outcome{
				Handled: true, Method: "getCarsrcs",
				Reply: "Не удалось проверить данные автомобилей в Bazon. Попробуйте, пожалуйста, позже.",
				Err:   err,
			}, true
		}
		if len(found) == 0 {
			return Outcome{
				Handled: true, Method: "getCarsrcs",
				Reply: "Не нашлось подходящего автомобиля по указанным данным. Уточните, пожалуйста, номер автомобиля или марку, модель и год.",
			}, true
		}
		donors = found
	}

	// 4. Side/axis: an explicit mention overrides; a follow-up without a
	// mention keeps the previous filter for the same part.
	reqSide, reqAxis := side, axis
	if reusePart {
		if reqSide == sideUnknown {
			reqSide = snap.Side
		}
		if reqAxis == axisUnknown {
			reqAxis = snap.Axis
		}
	}

	// 5. Look up the active (non-archived) products with free stock for each
	// donor and filter by part / side / axis locally.
	var cands []partCandidate
	seen := make(map[int]struct{})
	total := 0
	for _, d := range donors {
		got, count, err := s.findDonorPartProducts(ctx, sess, d, spec, reqSide, reqAxis)
		if err != nil {
			return Outcome{
				Handled: true, Method: "getProducts",
				Reply: "Не удалось проверить наличие в Bazon. Попробуйте, пожалуйста, позже.",
				Err:   err,
			}, true
		}
		total += count
		for _, c := range got {
			if _, dup := seen[c.Product.ID]; dup {
				continue
			}
			seen[c.Product.ID] = struct{}{}
			cands = append(cands, c)
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		pi, pj := priceValue(cands[i].Product), priceValue(cands[j].Product)
		if pi != pj {
			return pi < pj
		}
		return cands[i].Product.ID < cands[j].Product.ID
	})
	shown := cands
	if len(shown) > partsMaxOptions {
		shown = shown[:partsMaxOptions]
	}

	desc := describePartRequest(spec, donors, reqSide, reqAxis)
	reply := ""
	var photos []string
	needsAdmin := false
	adminReason := ""
	if len(shown) == 0 {
		reply = fmt.Sprintf("По вашему запросу (%s) свободных в наличии сейчас нет. Могу проверить другую сторону или другую деталь.", desc)
		if photoReq != PhotoRequestNone {
			if donorPhotos := collectDonorPhotos(donors, 0); len(donorPhotos) > 0 {
				photos = donorPhotos
				reply = fmt.Sprintf("По вашему запросу (%s) свободных в наличии сейчас нет. Фото автомобиля прикрепляю к сообщению.", desc)
			}
		}
	} else {
		collectAll := photoReq == PhotoRequestAll || photoReq == PhotoRequestMore
		var unidentified bool
		photos, unidentified = collectPartPhotosChecked(shown, collectAll)
		if unidentified {
			// Do not send or guess photos for a card Bazon did not identify.
			photos = nil
			needsAdmin = true
			adminReason = "Bazon card cannot be identified for photo attachment"
		}
		reply = formatPartOptionsReply(desc, shown, total, photos)
	}

	ps := &partSession{
		Donors:     append([]donorInfo(nil), donors...),
		Part:       spec,
		Side:       reqSide,
		Axis:       reqAxis,
		Candidates: append([]partCandidate(nil), shown...),
	}
	if len(shown) > 0 {
		ps.Current = shown[0]
		ps.HasCurrent = true
	} else if snap != nil && snap.HasCurrent {
		// Keep the previously identified position so a photo request or a
		// follow-up still knows the donor car.
		ps.Current = snap.Current
		ps.HasCurrent = true
	}
	s.savePartSession(key, ps)
	out := Outcome{
		Handled: true, Reply: reply, Photos: photos, Method: "getProducts",
		NeedsAdmin: needsAdmin, AdminReason: adminReason,
	}
	return out, true
}

// resolvePartLink answers an approval/selection: it resolves the Avito listing
// link by the original manufacturer number from the real product payload and
// refuses anything that is not an avito.ru link.
func (s *Service) resolvePartLink(ctx context.Context, key string, cand partCandidate) Outcome {
	cp := cand.Product.Chars.CharsPart
	sku := strings.TrimSpace(string(cp.MfrNumber))
	if sku == "" {
		return Outcome{
			Handled: true, Method: "getProducts",
			Reply: "В карточке выбранной позиции не указан оригинальный номер производителя, поэтому подобрать объявление Авито по номеру нельзя. Уточните, пожалуйста, у менеджера.",
		}
	}
	s.mu.Lock()
	resolver := s.avito
	s.mu.Unlock()
	if resolver == nil {
		return Outcome{
			Handled: true,
			Reply:   "Ссылку на объявление Авито сейчас получить не удалось. Уточните, пожалуйста, у менеджера.",
		}
	}
	link, err := resolver.FindItemLink(ctx, AvitoQuery{
		ProductID:   cand.Product.ID,
		PartNumber:  sku,
		Name:        productDisplayName(cand.Product),
		DonorNumber: donorNumberFor(cand),
	})
	if err != nil || !IsAvitoLink(link) {
		if err == nil {
			err = fmt.Errorf("avito resolver returned a non-Avito link")
		}
		return Outcome{
			Handled: true, Method: "avito",
			Reply: "Ссылку на объявление Авито сейчас получить не удалось. Попробуйте, пожалуйста, позже или уточните у менеджера.",
			Err:   err,
		}
	}
	s.mu.Lock()
	if ps := s.parts[key]; ps != nil {
		ps.Candidates = nil
	}
	s.mu.Unlock()
	reply := fmt.Sprintf("Отлично! Ссылка на объявление Авито для оформления: %s\nПозиция: %s.", strings.TrimSpace(link), productDisplayName(cand.Product))
	return Outcome{Handled: true, Method: "avito", Reply: reply}
}

// ---- Bazon reads -----------------------------------------------------------

func (s *Service) loadPartnames(ctx context.Context, sess Session) ([]partnameInfo, error) {
	s.mu.Lock()
	if s.partnamesLoaded {
		names := s.partnames
		s.mu.Unlock()
		return names, nil
	}
	s.mu.Unlock()

	var all []partnameInfo
	offset := 0
	for page := 0; page < partnamesMaxPages; page++ {
		raw, err := s.client.Read(ctx, sess, "getPartnames", map[string]any{"limit": partsPageLimit, "offset": offset})
		if err != nil {
			return nil, err
		}
		var env struct {
			Found     int            `json:"found"`
			Partnames []partnameInfo `json:"partnames"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("getPartnames: decode response: %w", err)
		}
		all = append(all, env.Partnames...)
		offset += len(env.Partnames)
		if len(env.Partnames) == 0 || (env.Found > 0 && offset >= env.Found) || (env.Found <= 0 && len(env.Partnames) < partsPageLimit) {
			break
		}
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("getPartnames returned no part names")
	}
	s.mu.Lock()
	if !s.partnamesLoaded {
		s.partnames = all
		s.partnamesLoaded = true
	}
	s.mu.Unlock()
	return all, nil
}

func (s *Service) findDonorByNumber(ctx context.Context, sess Session, number string) (donorInfo, error) {
	raw, err := s.client.Read(ctx, sess, "getCarsrc", map[string]any{"number": number})
	if err != nil {
		return donorInfo{}, err
	}
	var env struct {
		Carsrc donorInfo `json:"carsrc"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return donorInfo{}, fmt.Errorf("getCarsrc: decode response: %w", err)
	}
	if strings.TrimSpace(env.Carsrc.Number) == "" {
		// The documented single-donor envelope always carries the number.
		return donorInfo{}, &APIError{StatusCode: 404, Method: "getCarsrc", Message: "donor has no number"}
	}
	return env.Carsrc, nil
}

// findDonorByArticle resolves a manufacturer part number (mfrnumber) through
// getProducts with the documented search_by_part_number filter, then reads the
// donor card of the found product. That lets a follow-up about another part
// ("есть ли права") use the donor of the current part instead of scanning
// donors by vehicle text.
func (s *Service) findDonorByArticle(ctx context.Context, sess Session, article string) (donorInfo, error) {
	article = strings.TrimSpace(article)
	if article == "" {
		return donorInfo{}, &APIError{StatusCode: 404, Method: "getProducts", Message: "article is empty"}
	}
	params := map[string]any{
		"category_id":           partsCategoryID,
		"search_by_part_number": article,
		"with":                  []string{"chars_full"},
		"limit":                 partsPageLimit,
		"offset":                0,
	}
	raw, err := s.client.Read(ctx, sess, "getProducts", params)
	if err != nil {
		return donorInfo{}, err
	}
	var env struct {
		Found    int           `json:"found"`
		Products []productInfo `json:"products"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return donorInfo{}, fmt.Errorf("getProducts: decode response: %w", err)
	}
	for _, p := range env.Products {
		number := strings.TrimSpace(string(p.Chars.CharsPart.Carsrc))
		if number == "" {
			continue
		}
		return s.findDonorByNumber(ctx, sess, number)
	}
	return donorInfo{}, &APIError{StatusCode: 404, Method: "getProducts", Message: "article not found"}
}

func (s *Service) findDonorsByText(ctx context.Context, sess Session, tokens []string, year string) ([]donorInfo, error) {
	var matches []donorInfo
	offset := 0
	for page := 0; page < donorScanMaxPages; page++ {
		raw, err := s.client.Read(ctx, sess, "getCarsrcs", map[string]any{"limit": partsPageLimit, "offset": offset})
		if err != nil {
			return nil, err
		}
		var env struct {
			Found   int         `json:"found"`
			Carsrcs []donorInfo `json:"carsrcs"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("getCarsrcs: decode response: %w", err)
		}
		for _, d := range env.Carsrcs {
			if !yearMatchesDonor(d, year) || !donorMatchesText(d, tokens) {
				continue
			}
			matches = append(matches, d)
			if len(matches) >= partsMaxDonors {
				break
			}
		}
		offset += len(env.Carsrcs)
		if len(matches) >= partsMaxDonors || len(env.Carsrcs) == 0 ||
			(env.Found > 0 && offset >= env.Found) || (env.Found <= 0 && len(env.Carsrcs) < partsPageLimit) {
			break
		}
	}
	return matches, nil
}

// findDonorPartProducts reads getProducts for one donor with the documented
// filters (category_id=1 is required with carsrc_number; only_archived is left
// at its default false, i.e. active products only; in_stock_filter=available
// requires free stock; with=chars_full adds chars_part).
func (s *Service) findDonorPartProducts(ctx context.Context, sess Session, donor donorInfo, spec partSpec, side sideKind, axis axisKind) ([]partCandidate, int, error) {
	var out []partCandidate
	total := 0
	offset := 0
	for page := 0; page < productsMaxPages; page++ {
		params := map[string]any{
			"category_id":     partsCategoryID,
			"carsrc_number":   donor.Number,
			"in_stock_filter": "available",
			"with":            []string{"chars_full"},
			"limit":           partsPageLimit,
			"offset":          offset,
		}
		raw, err := s.client.Read(ctx, sess, "getProducts", params)
		if err != nil {
			return nil, 0, err
		}
		var env struct {
			Found    int           `json:"found"`
			Products []productInfo `json:"products"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, 0, fmt.Errorf("getProducts: decode response: %w", err)
		}
		for _, p := range env.Products {
			if !productMatches(p, spec, side, axis) {
				continue
			}
			total++
			out = append(out, partCandidate{Product: p, Donor: donor})
		}
		offset += len(env.Products)
		if len(env.Products) == 0 || (env.Found > 0 && offset >= env.Found) || (env.Found <= 0 && len(env.Products) < partsPageLimit) {
			break
		}
	}
	return out, total, nil
}

// ---- Recognizers and filters ----------------------------------------------

func extractDonorNumber(text string) string {
	m := donorCueRe.FindStringSubmatch(text)
	if len(m) != 2 {
		return ""
	}
	return strings.Trim(strings.TrimSpace(m[1]), "-")
}

// extractPartArticle returns a manufacturer part number from the original
// message (hyphens are meaningful and are stripped by normalizeWords).
func extractPartArticle(norm string) string {
	m := partArticleRe.FindString(norm)
	if m == "" {
		return ""
	}
	return strings.ToUpper(strings.TrimSpace(m))
}

func extractYear(norm string) string {
	return partYearRe.FindString(norm)
}

func extractSide(norm string) sideKind {
	norm = steerWheelRe.ReplaceAllString(norm, " ")
	left, right := false, false
	for _, t := range strings.Fields(norm) {
		switch {
		case strings.HasPrefix(t, "лев") || t == "слева":
			left = true
		case strings.HasPrefix(t, "прав") || t == "справа":
			right = true
		}
	}
	switch {
	case left && right:
		return sideBoth
	case left:
		return sideLeft
	case right:
		return sideRight
	}
	return sideUnknown
}

func extractAxis(norm string) axisKind {
	front, rear := false, false
	for _, t := range strings.Fields(norm) {
		switch {
		case strings.HasPrefix(t, "передн") || t == "спереди":
			front = true
		case strings.HasPrefix(t, "задн") || t == "сзади":
			rear = true
		}
	}
	switch {
	case front && !rear:
		return axisFront
	case rear && !front:
		return axisRear
	}
	return axisUnknown
}

func hasFollowupCue(tokens []string) bool {
	for _, t := range tokens {
		switch t {
		case "еще", "есть", "наличие", "наличии", "осталось", "остались", "дай", "дайте", "покажи", "покажите",
			"цена", "цену", "стоимость", "сколько", "стоит", "фото", "фотки", "фотографии", "а", "ну":
			return true
		}
	}
	return false
}

func significantTokens(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		if len([]rune(t)) < 3 || isDigits(t) {
			continue
		}
		if _, stop := partStopwords[t]; stop {
			continue
		}
		out = append(out, t)
	}
	return out
}

func residualVehicleTokens(tokens []string, spec partSpec) []string {
	var out []string
	for _, t := range tokens {
		if len([]rune(t)) < 2 || isDigits(t) {
			continue
		}
		if _, stop := partStopwords[t]; stop {
			continue
		}
		matchedPart := false
		for _, kt := range spec.KeyTokens {
			if wordStemScore(t, kt) >= 60 {
				matchedPart = true
				break
			}
		}
		if !matchedPart {
			out = append(out, t)
		}
	}
	return out
}

// matchPartname picks the best part name from the getPartnames dictionary.
// ambiguous is non-empty when several part names score equally (for example
// "Фара левая" and "Фара правая" when the side was not specified).
func matchPartname(norm string, names []partnameInfo, side sideKind, axis axisKind) (partSpec, []string, bool) {
	sig := significantTokens(strings.Fields(norm))
	if len(sig) == 0 {
		return partSpec{}, nil, false
	}
	type scored struct {
		info  partnameInfo
		score int
		keys  []string
	}
	best := 0
	var top []scored
	for _, n := range names {
		nameToks := strings.Fields(normalizeWords(n.Name))
		var keys []string
		for _, t := range nameToks {
			if _, noise := partnameNoise[t]; noise || len([]rune(t)) < 3 {
				continue
			}
			keys = append(keys, t)
		}
		if len(keys) == 0 {
			continue
		}
		nameSide := sideFromTokens(keys)
		if side == sideLeft || side == sideRight {
			if nameSide != sideUnknown && nameSide != sideBoth && nameSide != side {
				continue
			}
		}
		nameAxis := axisFromTokens(keys)
		if axis == axisFront || axis == axisRear {
			if nameAxis != axisUnknown && nameAxis != axis {
				continue
			}
		}
		total := 0
		matched := 0
		unmatched := 0
		for _, kt := range keys {
			ws := 0
			for _, c := range sig {
				if sc := wordStemScore(c, kt); sc > ws {
					ws = sc
				}
			}
			if ws > 0 {
				total += ws
				matched++
			} else {
				unmatched++
			}
		}
		if matched == 0 {
			continue
		}
		total -= unmatched * 20
		if nameSide != sideUnknown && nameSide == side {
			total += 30
		}
		if nameAxis != axisUnknown && nameAxis == axis {
			total += 20
		}
		if len(sig) > matched {
			total -= (len(sig) - matched) * 5
		}
		if total <= 0 {
			continue
		}
		switch {
		case total > best:
			best = total
			top = []scored{{info: n, score: total, keys: keys}}
		case total == best:
			top = append(top, scored{info: n, score: total, keys: keys})
		}
	}
	if best <= 0 || len(top) == 0 {
		return partSpec{}, nil, false
	}
	if len(top) > 1 {
		seen := make(map[string]struct{}, len(top))
		var amb []string
		for _, s := range top {
			name := strings.TrimSpace(s.info.Name)
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			amb = append(amb, name)
		}
		if len(amb) > 1 {
			return partSpec{}, amb, false
		}
	}
	n := top[0]
	return partSpecForInfo(n.info), nil, true
}

// partSpecForInfo builds a partSpec from a dictionary entry, deriving key
// tokens the same way matchPartname does.
func partSpecForInfo(n partnameInfo) partSpec {
	var keys []string
	for _, t := range strings.Fields(normalizeWords(n.Name)) {
		if _, noise := partnameNoise[t]; noise || len([]rune(t)) < 3 {
			continue
		}
		keys = append(keys, t)
	}
	return partSpec{
		ID:        strconv.Itoa(n.ID),
		Name:      strings.TrimSpace(n.Name),
		KeyTokens: keys,
	}
}

// variantPartSpec adapts a remembered part name to a newly requested side or
// axis ("Фара левая" + right -> "Фара правая") and looks the variant up in the
// dictionary. When the dictionary has no such variant (a universal part name)
// the original spec is returned and the product side/axis filter does the work.
func variantPartSpec(base partSpec, names []partnameInfo, side sideKind, axis axisKind) partSpec {
	toks := strings.Fields(normalizeWords(base.Name))
	if len(toks) == 0 {
		return base
	}
	changed := false
	for i, t := range toks {
		switch {
		case (side == sideLeft || side == sideRight) && strings.HasPrefix(t, "лев"):
			if side == sideRight {
				toks[i] = "прав" + strings.TrimPrefix(t, "лев")
				changed = true
			}
		case (side == sideLeft || side == sideRight) && strings.HasPrefix(t, "прав"):
			if side == sideLeft {
				toks[i] = "лев" + strings.TrimPrefix(t, "прав")
				changed = true
			}
		case axis == axisRear && strings.HasPrefix(t, "передн"):
			toks[i] = "задн" + strings.TrimPrefix(t, "передн")
			changed = true
		case axis == axisFront && strings.HasPrefix(t, "задн"):
			toks[i] = "передн" + strings.TrimPrefix(t, "задн")
			changed = true
		}
	}
	if !changed {
		return base
	}
	candidate := strings.Join(toks, " ")
	for _, n := range names {
		if normalizeWords(n.Name) == candidate {
			return partSpecForInfo(n)
		}
	}
	return base
}

// wordStemScore scores a rough Russian inflection match: exact = 100; common
// prefix of at least 3 characters scaled by the longer word, below 60 rejected.
func wordStemScore(a, b string) int {
	if a == b {
		return 100
	}
	ar, br := []rune(a), []rune(b)
	cp := 0
	for cp < len(ar) && cp < len(br) && ar[cp] == br[cp] {
		cp++
	}
	if cp < 3 {
		return 0
	}
	maxL := len(ar)
	if len(br) > maxL {
		maxL = len(br)
	}
	score := 100 * cp / maxL
	if score < 60 {
		return 0
	}
	return score
}

func sideFromTokens(tokens []string) sideKind {
	s := extractSide(strings.Join(tokens, " "))
	return s
}

func axisFromTokens(tokens []string) axisKind {
	return extractAxis(strings.Join(tokens, " "))
}

func productMatches(p productInfo, spec partSpec, side sideKind, axis axisKind) bool {
	if !productMatchesPart(p, spec) {
		return false
	}
	cp := p.Chars.CharsPart
	if side == sideLeft || side == sideRight {
		ps := sideOfValue(string(cp.LeftRight))
		if ps == sideUnknown {
			return false
		}
		if ps != sideBoth && ps != side {
			return false
		}
	}
	if axis == axisFront || axis == axisRear {
		pa := axisOfValue(string(cp.FrontBack))
		if pa == axisUnknown || pa != axis {
			return false
		}
	}
	if !productHasFreeStock(p) {
		return false
	}
	return true
}

func productMatchesPart(p productInfo, spec partSpec) bool {
	cp := p.Chars.CharsPart
	pid := strings.TrimSpace(string(cp.PartnameID))
	if spec.ID != "" && pid != "" {
		return pid == spec.ID
	}
	var text string
	if spec.ID == "" || pid == "" {
		text = normalizeWords(string(cp.PartnameName) + " " + p.Name)
	} else {
		text = normalizeWords(p.Name)
	}
	if text == "" || len(spec.KeyTokens) == 0 {
		return false
	}
	toks := strings.Fields(text)
	for _, kt := range spec.KeyTokens {
		found := false
		for _, t := range toks {
			if wordStemScore(t, kt) >= 60 {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func productHasFreeStock(p productInfo) bool {
	if p.Amount != nil {
		free := *p.Amount
		if p.Reserved != nil {
			free -= *p.Reserved
		}
		if free <= 0 {
			return false
		}
	}
	return true
}

func sideOfValue(s string) sideKind {
	t := normalizeWords(s)
	if t == "" {
		return sideUnknown
	}
	left := strings.Contains(t, "left") || strings.Contains(t, "лев") || t == "л" || t == "l"
	right := strings.Contains(t, "right") || strings.Contains(t, "прав") || t == "п" || t == "r"
	both := strings.Contains(t, "both") || strings.Contains(t, "универс") || strings.Contains(t, "люб")
	switch {
	case both || (left && right):
		return sideBoth
	case left:
		return sideLeft
	case right:
		return sideRight
	}
	return sideUnknown
}

func axisOfValue(s string) axisKind {
	t := normalizeWords(s)
	if t == "" {
		return axisUnknown
	}
	front := strings.Contains(t, "front") || strings.Contains(t, "перед")
	rear := strings.Contains(t, "rear") || strings.Contains(t, "back") || strings.Contains(t, "задн")
	switch {
	case front && !rear:
		return axisFront
	case rear && !front:
		return axisRear
	}
	return axisUnknown
}

// ---- Donor matching --------------------------------------------------------

func yearMatchesDonor(d donorInfo, year string) bool {
	if strings.TrimSpace(year) == "" {
		return true
	}
	dy := extractYear(normalizeWords(d.Year))
	if dy == "" {
		return false
	}
	return dy == year
}

// donorMatchesText checks that the donor model (when known) is named in the
// customer text; a donor with no model is matched by its mark. Tokens are
// transliterated so "Тойота Камри" matches Toyota Camry, with a small edit
// distance for transliteration variants. Requiring the model lets a customer
// write just "Камри 2012" without the brand.
func donorMatchesText(d donorInfo, textTokens []string) bool {
	modelToks := strings.Fields(normalizeWords(d.Model))
	markToks := strings.Fields(normalizeWords(d.Mark))
	required := modelToks
	if len(required) == 0 {
		required = markToks
	}
	if len(required) == 0 {
		return false
	}
	for _, dt := range required {
		if len([]rune(dt)) < 2 {
			continue
		}
		found := false
		for _, t := range textTokens {
			if vehicleTokenMatch(dt, t) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func vehicleTokenMatch(a, b string) bool {
	if a == b {
		return true
	}
	ta, tb := translitLatin(a), translitLatin(b)
	if ta == tb {
		return true
	}
	ar, br := []rune(ta), []rune(tb)
	maxL := len(ar)
	if len(br) > maxL {
		maxL = len(br)
	}
	limit := 0
	switch {
	case maxL >= 5:
		limit = 2
	case maxL == 4:
		limit = 1
	}
	if limit == 0 {
		return false
	}
	return levenshtein(ar, br) <= limit
}

func translitLatin(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case 'а':
			b.WriteString("a")
		case 'б':
			b.WriteString("b")
		case 'в':
			b.WriteString("v")
		case 'г':
			b.WriteString("g")
		case 'д':
			b.WriteString("d")
		case 'е', 'ё', 'э':
			b.WriteString("e")
		case 'ж':
			b.WriteString("zh")
		case 'з':
			b.WriteString("z")
		case 'и':
			b.WriteString("i")
		case 'й':
			b.WriteString("y")
		case 'к':
			b.WriteString("k")
		case 'л':
			b.WriteString("l")
		case 'м':
			b.WriteString("m")
		case 'н':
			b.WriteString("n")
		case 'о':
			b.WriteString("o")
		case 'п':
			b.WriteString("p")
		case 'р':
			b.WriteString("r")
		case 'с':
			b.WriteString("s")
		case 'т':
			b.WriteString("t")
		case 'у':
			b.WriteString("u")
		case 'ф':
			b.WriteString("f")
		case 'х':
			b.WriteString("h")
		case 'ц':
			b.WriteString("ts")
		case 'ч':
			b.WriteString("ch")
		case 'ш':
			b.WriteString("sh")
		case 'щ':
			b.WriteString("sch")
		case 'ъ', 'ь': // dropped
		case 'ы':
			b.WriteString("y")
		case 'ю':
			b.WriteString("yu")
		case 'я':
			b.WriteString("ya")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func levenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			m := prev[j] + 1
			if cur[j-1]+1 < m {
				m = cur[j-1] + 1
			}
			if prev[j-1]+cost < m {
				m = prev[j-1] + cost
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// ---- Selection and approval ------------------------------------------------

func parseChoice(norm string, _ int) (int, bool) {
	toks := strings.Fields(norm)
	if len(toks) == 0 || len(toks) > 6 {
		return 0, false
	}
	ordinals := map[string]int{
		"первый": 1, "первая": 1, "первое": 1, "первую": 1, "первого": 1, "первой": 1, "первом": 1,
		"второй": 2, "вторая": 2, "второе": 2, "вторую": 2, "второго": 2, "втором": 2,
		"третий": 3, "третья": 3, "третье": 3, "третью": 3, "третьего": 3,
		"четвертый": 4, "четвертая": 4, "четвертое": 4, "четвертую": 4, "четвертого": 4,
		"пятый": 5, "пятая": 5, "пятое": 5, "пятую": 5, "пятого": 5,
	}
	for _, t := range toks {
		if v, ok := ordinals[t]; ok {
			return v, true
		}
		if len([]rune(t)) <= 2 && isDigits(t) {
			if v, err := strconv.Atoi(t); err == nil && v >= 1 && v <= 99 {
				return v, true
			}
		}
	}
	return 0, false
}

func looksLikeApproval(norm string) bool {
	phrase := strings.Join(strings.Fields(norm), " ")
	if phrase == "" {
		return false
	}
	exact := map[string]struct{}{
		"да": {}, "ага": {}, "ок": {}, "окей": {}, "хорошо": {}, "беру": {}, "берем": {}, "оформляй": {},
		"оформляем": {}, "оформляйте": {}, "подходит": {}, "давайте": {}, "давай": {}, "согласен": {},
		"согласна": {}, "го": {}, "погнали": {}, "подтверждаю": {}, "да бери": {}, "да беру": {},
		"беру его": {}, "беру этот": {}, "берем его": {}, "оформляем его": {}, "давайте его": {},
		"да оформляем": {}, "давайте этот": {}, "берем этот": {},
	}
	if _, ok := exact[phrase]; ok {
		return true
	}
	toks := strings.Fields(phrase)
	if len(toks) == 0 || len(toks) > 4 {
		return false
	}
	for _, t := range toks {
		if t == "нет" || t == "не" {
			return false
		}
	}
	return toks[0] == "да" || toks[0] == "беру" || toks[0] == "берем" || toks[0] == "оформляем"
}

// ---- Reply formatting ------------------------------------------------------

func formatPartOptionsReply(desc string, shown []partCandidate, total int, photos []string) string {
	var b strings.Builder
	if len(shown) == 1 {
		fmt.Fprintf(&b, "По вашему запросу (%s) есть подходящий вариант:\n", desc)
	} else {
		fmt.Fprintf(&b, "По вашему запросу (%s) нашлось несколько вариантов:\n", desc)
	}
	for i, c := range shown {
		fmt.Fprintf(&b, "%d) %s\n", i+1, formatCandidate(c))
	}
	if total > len(shown) {
		fmt.Fprintf(&b, "Показаны первые %d из %d подходящих позиций по цене.\n", len(shown), total)
	}
	if len(photos) > 0 {
		b.WriteString("Фото прикрепляю к сообщению.\n")
	}
	if len(shown) == 1 {
		b.WriteString("Чтобы получить ссылку на объявление Авито для оформления, напишите «да».")
	} else {
		b.WriteString("Напишите номер подходящего варианта (например, «1») — пришлю ссылку на объявление Авито для оформления.")
	}
	return strings.TrimSpace(b.String())
}

func formatCandidate(c partCandidate) string {
	p := c.Product
	cp := p.Chars.CharsPart
	parts := []string{productDisplayName(p)}
	donor := donorNumberFor(c)
	if donor != "" {
		parts = append(parts, "авто №"+donor)
	}
	if cond := strings.TrimSpace(string(p.Chars.Condition)); cond != "" {
		parts = append(parts, "состояние: "+truncateRunes(cond, 80))
	} else if used := strings.TrimSpace(string(p.Used)); used != "" {
		parts = append(parts, "состояние: "+truncateRunes(used, 80))
	}
	if p.Price != nil && *p.Price > 0 {
		parts = append(parts, "цена "+formatPrice(*p.Price)+" ₽")
	}
	if mfr := strings.TrimSpace(string(cp.MfrNumber)); mfr != "" {
		parts = append(parts, "номер производителя "+mfr)
	}
	if mf := strings.TrimSpace(string(cp.Manufacturer)); mf != "" {
		parts = append(parts, "производитель "+truncateRunes(mf, 60))
	}
	_ = cp
	return strings.Join(parts, ", ")
}

func productDisplayName(p productInfo) string {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = strings.TrimSpace(string(p.Chars.CharsPart.PartnameName))
	}
	if name == "" {
		name = fmt.Sprintf("позиция #%d", p.ID)
	}
	return name
}

func donorNumberFor(c partCandidate) string {
	if n := strings.TrimSpace(c.Donor.Number); n != "" {
		return n
	}
	return strings.TrimSpace(string(c.Product.Chars.CharsPart.Carsrc))
}

func describePartRequest(spec partSpec, donors []donorInfo, side sideKind, axis axisKind) string {
	parts := []string{"деталь: " + partSpecLabel(spec)}
	switch side {
	case sideLeft:
		parts = append(parts, "сторона: левая")
	case sideRight:
		parts = append(parts, "сторона: правая")
	case sideBoth:
		parts = append(parts, "сторона: обе")
	}
	switch axis {
	case axisFront:
		parts = append(parts, "расположение: переднее")
	case axisRear:
		parts = append(parts, "расположение: заднее")
	}
	if len(donors) > 0 {
		labels := make([]string, 0, len(donors))
		for _, d := range donors {
			labels = append(labels, formatDonor(d))
		}
		parts = append(parts, "автомобиль: "+strings.Join(labels, ", "))
	}
	return strings.Join(parts, "; ")
}

// formatDonor renders a donor car for a customer without internal jargon:
// the car model/year come first and the internal number is only a short
// reference in parentheses.
func formatDonor(d donorInfo) string {
	car := strings.TrimSpace(strings.TrimSpace(d.Mark) + " " + strings.TrimSpace(d.Model))
	year := strings.TrimSpace(d.Year)
	label := strings.TrimSpace(d.Number)
	if label == "" && d.ID > 0 {
		label = fmt.Sprintf("#%d", d.ID)
	}
	switch {
	case car != "" && year != "" && label != "":
		return car + ", " + year + " (№" + label + ")"
	case car != "" && label != "":
		return car + " (№" + label + ")"
	case car != "" && year != "":
		return car + ", " + year
	case car != "":
		return car
	case year != "" && label != "":
		return year + " (№" + label + ")"
	case year != "":
		return year
	case label != "":
		return "№" + label
	}
	return "без номера"
}

func partSpecLabel(spec partSpec) string {
	if name := strings.TrimSpace(spec.Name); name != "" {
		return name
	}
	return strings.Join(spec.KeyTokens, " ")
}

func collectPartPhotos(shown []partCandidate, all bool) ([]string, bool) {
	return collectPartPhotosChecked(shown, all)
}

// collectPartPhotosChecked returns valid photo URLs from identified product
// cards. Preview mode keeps partsPhotosPerOption per option; all mode collects
// every photo of every shown option (no 6-photo cap). The second result is
// true when a card with picture URLs cannot be identified (missing product id
// or name), in which case the caller must not send or guess photos.
func collectPartPhotosChecked(shown []partCandidate, all bool) ([]string, bool) {
	var out []string
	seen := make(map[string]struct{})
	unidentified := false
	for _, c := range shown {
		urls := c.Product.PicturesURLs
		if len(urls) == 0 {
			continue
		}
		if !productCardIdentified(c.Product) {
			unidentified = true
			continue
		}
		taken := 0
		for _, raw := range urls {
			u := strings.TrimSpace(raw)
			if u == "" || !isHTTPURL(u) {
				continue
			}
			if _, dup := seen[u]; dup {
				continue
			}
			seen[u] = struct{}{}
			out = append(out, u)
			taken++
			if !all && taken >= partsPhotosPerOption {
				break
			}
		}
	}
	if unidentified {
		// One unidentifiable card with photos is enough: do not attach a
		// partial/guessed set; hand the whole draft to an administrator.
		return nil, true
	}
	return out, false
}

func productCardIdentified(p productInfo) bool {
	if p.ID <= 0 {
		return false
	}
	return strings.TrimSpace(p.Name) != "" ||
		strings.TrimSpace(string(p.Chars.CharsPart.PartnameName)) != ""
}

// collectDonorPhotos returns validated photo URLs from identified donor car
// cards. limit <= 0 means no limit. Cards without a number and id are not
// identified and their URLs are never guessed or sent.
func collectDonorPhotos(donors []donorInfo, limit int) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, d := range donors {
		if d.ID <= 0 && strings.TrimSpace(d.Number) == "" {
			continue
		}
		for _, raw := range d.PicturesURLs {
			u := strings.TrimSpace(raw)
			if u == "" || !isHTTPURL(u) {
				continue
			}
			if _, dup := seen[u]; dup {
				continue
			}
			seen[u] = struct{}{}
			out = append(out, u)
			if limit > 0 && len(out) >= limit {
				return out
			}
		}
	}
	return out
}

// isDonorPhotoText reports whether a message asks for photos of the donor car
// itself ("покажи фото донора", "фото автомобиля") and nothing else.
func isDonorPhotoText(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	allow := map[string]struct{}{
		"все": {}, "еще": {}, "фото": {}, "фотки": {}, "фотографию": {}, "фотографии": {}, "фотография": {},
		"картинку": {}, "картинки": {}, "изображения": {}, "изображение": {}, "снимки": {}, "снимок": {},
		"покажи": {}, "покажите": {}, "дай": {}, "дайте": {}, "пришли": {}, "пришлите": {},
		"скинь": {}, "скиньте": {}, "можно": {}, "а": {}, "ну": {}, "и": {}, "его": {}, "ее": {},
		"хочу": {}, "увидеть": {}, "посмотреть": {}, "пожалуйста": {}, "этого": {},
		"донор": {}, "донора": {}, "донору": {}, "доноре": {}, "авто": {}, "автомобиль": {},
		"автомобиля": {}, "автомобилю": {}, "машина": {}, "машины": {}, "машину": {},
	}
	hasPhoto := false
	hasCar := false
	for _, t := range tokens {
		if _, ok := allow[t]; !ok {
			return false
		}
		switch t {
		case "фото", "фотки", "фотографию", "фотографии", "фотография", "картинку", "картинки",
			"изображения", "изображение", "снимки", "снимок":
			hasPhoto = true
		case "донор", "донора", "донору", "доноре", "авто", "автомобиль", "автомобиля", "автомобилю",
			"машина", "машины", "машину":
			hasCar = true
		}
	}
	return hasPhoto && hasCar
}

// isPhotoContinuationText reports whether a message contains only a photo
// request plus filler words and no new part/donor descriptors.
func isPhotoContinuationText(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	allow := map[string]struct{}{
		"все": {}, "еще": {}, "фото": {}, "фотки": {}, "фотографию": {}, "фотографии": {}, "фотография": {},
		"картинку": {}, "картинки": {}, "изображения": {}, "изображение": {}, "снимки": {}, "снимок": {},
		"покажи": {}, "покажите": {}, "дай": {}, "дайте": {}, "пришли": {}, "пришлите": {},
		"скинь": {}, "скиньте": {}, "можно": {}, "а": {}, "ну": {}, "и": {}, "доп": {},
		"дополнительные": {}, "больше": {}, "следующие": {}, "дальше": {}, "есть": {}, "ли": {},
		"же": {}, "те": {}, "эти": {}, "его": {}, "хочу": {}, "увидеть": {}, "посмотреть": {},
		"загрузи": {}, "загрузите": {}, "отправь": {}, "отправьте": {}, "пожалуйста": {},
	}
	hasPhotoWord := false
	for _, t := range tokens {
		if _, ok := allow[t]; !ok {
			return false
		}
		switch {
		case strings.Contains(t, "фото"), strings.Contains(t, "фотк"), strings.Contains(t, "картин"),
			strings.Contains(t, "изображен"), strings.Contains(t, "снимк"), strings.Contains(t, "скриншот"):
			hasPhotoWord = true
		}
	}
	return hasPhotoWord
}

// photoContinuationOutcome answers an all/more-photo follow-up from the
// options already shown in this dialog. The bridge deduplicates against its
// durable sent-photo journal and turns an empty remaining set into an honest
// "no more photos" reply.
func (s *Service) photoContinuationOutcome(snap *partSession, mode string) Outcome {
	if snap == nil || len(snap.Candidates) == 0 {
		if snap != nil {
			if photos := collectDonorPhotos(snap.Donors, 0); len(photos) > 0 {
				return Outcome{Handled: true, Method: "photos", Reply: "Фото автомобиля прикрепляю к сообщению.", Photos: photos}
			}
		}
		return Outcome{Handled: true, Method: "photos", Reply: "У выбранных позиций нет доступных фото."}
	}
	photos, unidentified := collectPartPhotosChecked(snap.Candidates, true)
	if unidentified {
		return Outcome{
			Handled: true, Method: "photos",
			Reply:       "Не удалось определить карточку товара для подбора фото. Уточните, пожалуйста, деталь и автомобиль.",
			NeedsAdmin:  true,
			AdminReason: "Bazon card cannot be identified for photo attachment",
		}
	}
	if len(photos) == 0 {
		return Outcome{
			Handled: true, Method: "photos",
			Reply: "У выбранных позиций нет доступных фото.",
		}
	}
	reply := photoContinuationText
	if mode == PhotoRequestMore {
		reply = "Дополнительные фото прикрепляю к сообщению."
	}
	return Outcome{Handled: true, Method: "photos", Reply: reply, Photos: photos}
}

func formatPrice(v float64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	whole := int64(v)
	frac := int64((v-float64(whole))*100 + 0.5)
	if frac >= 100 {
		whole++
		frac -= 100
	}
	s := strconv.FormatInt(whole, 10)
	var out strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out.WriteByte(' ')
		}
		out.WriteRune(r)
	}
	if frac > 0 {
		fmt.Fprintf(&out, ",%02d", frac)
	}
	if neg {
		return "-" + out.String()
	}
	return out.String()
}

func priceValue(p productInfo) float64 {
	if p.Price == nil {
		return 0
	}
	return *p.Price
}

func limitStrings(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}
