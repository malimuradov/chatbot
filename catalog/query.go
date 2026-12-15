package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TermHit is a colloquial term the parser recognised (or guessed from the
// catalog vocabulary). Known=false is a synonym candidate for the learning log.
type TermHit struct {
	Term      string `json:"term"`
	Canonical string `json:"canonical"`
	Known     bool   `json:"known"`
}

type queryTarget struct {
	Label string
	Stems []string
	// Bonus counts how many of the target's words the customer actually
	// said, so "коврики в салон" prefers "коврик салона" over "коврик
	// багажника" when the term maps to several names.
	Bonus int
}

// Query is the structured interpretation of a free-text question.
type Query struct {
	Text      string
	Parts     []string
	Brands    []string
	Brand     string
	Models    []string
	Model     string
	Year      int
	Side      string
	Position  string
	Warehouse string
	Terms     []TermHit

	targets []queryTarget
}

type brandPhrase struct {
	name  string
	words []string
}

type modelEntry struct {
	name string
	key  string
	raw  string
}

var yearRe = regexp.MustCompile(`\b(?:19|20)\d{2}\b`)

var stopWords = []string{
	"а", "без", "бы", "в", "вам", "вас", "все", "вы", "где", "да", "для", "до",
	"его", "ее", "если", "есть", "еще", "же", "за", "здесь", "и", "из", "или",
	"им", "интересует", "ищу", "к", "как", "какая", "какие", "какой", "ко",
	"когда", "кто", "куда", "ли", "мне", "может", "можно", "мы", "на", "над",
	"надо", "наличии", "наличие", "не", "него", "нее", "нет", "ни", "но",
	"нужен", "нужна", "нужно", "о", "об", "он", "она", "они", "от", "по", "под",
	"пожалуйста", "при", "про", "с", "сколько", "со", "стоит", "так", "там",
	"те", "то", "у", "уже", "хочу", "чего", "чем", "что", "чтобы", "эта", "эти",
	"это", "я", "здравствуйте", "привет", "добрый", "день", "подскажите",
	"скажите", "продаете", "продаёте", "купить", "авто", "автомобиль",
	"автомобиля", "машина", "машины", "запчасть", "запчасти", "деталь", "детали",
}

var stopStemSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(stopWords))
	for _, w := range stopWords {
		m[stem(w)] = struct{}{}
	}
	return m
}()

// parseQuery interprets a free-text question: which part, brand, model, year,
// side and warehouse the customer means. Unknown part words are matched against
// the catalog's own part-name vocabulary and reported as synonym candidates.
func parseQuery(text string, st *Store) Query {
	q := Query{Text: strings.TrimSpace(text)}
	norm := normalize(text)
	qWords := strings.Fields(norm)
	qStems := stems(norm)
	used := make([]bool, len(qStems))
	usedWords := make([]bool, len(qWords))

	if st.Dict != nil {
		matches, consumed := st.Dict.MatchParts(qStems)
		copy(used, consumed)
		copy(usedWords, used)
		for _, m := range matches {
			for _, canonical := range m.Canonical {
				q.addTarget(canonical)
			}
			q.Terms = append(q.Terms, TermHit{
				Term:      m.Term,
				Canonical: strings.Join(m.Canonical, ", "),
				Known:     true,
			})
		}
	}

	if st.Dict != nil {
		matches, consumed := st.Dict.MatchBrands(qStems)
		for i := range consumed {
			usedWords[i] = usedWords[i] || consumed[i]
		}
		for _, m := range matches {
			for _, canonical := range m.Canonical {
				q.addBrand(canonical)
			}
		}
	}
	for _, bp := range st.brandPhrases {
		start := findWordSequence(qWords, bp.words, usedWords)
		if start < 0 {
			continue
		}
		for i := range bp.words {
			usedWords[start+i] = true
		}
		q.addBrand(bp.name)
	}

	if st.Dict != nil {
		matches, consumed := st.Dict.MatchModels(qStems)
		for i := range consumed {
			usedWords[i] = usedWords[i] || consumed[i]
		}
		for _, m := range matches {
			q.addModel(m.Model)
			if m.Brand != "" && len(q.Brands) == 0 {
				q.addBrand(m.Brand)
			}
		}
	}
	q.matchCatalogModels(st, qWords, qStems, used, usedWords)

	if raw := yearRe.FindString(text); raw != "" {
		q.Year, _ = strconv.Atoi(raw)
	}

	for _, s := range qStems {
		// Short stems only: "прав" is a side, "правильн" (правильно) is not.
		// Count runes, not bytes: Cyrillic letters take two bytes in UTF-8.
		if utf8.RuneCountInString(s) > 6 {
			continue
		}
		if strings.HasPrefix(s, "лев") {
			q.Side = "left"
		}
		if strings.HasPrefix(s, "прав") || strings.HasPrefix(s, "справ") {
			q.Side = "right"
		}
		if strings.HasPrefix(s, "перед") {
			q.Position = "front"
		}
		if strings.HasPrefix(s, "зад") {
			q.Position = "rear"
		}
	}

	q.Warehouse = warehouseFromText(norm)

	// A named model implies its brand: "пыльник на х4" is a BMW question even
	// if the brand was not said. Ambiguous models (two brands) are left alone.
	if q.Brand == "" {
		for _, m := range q.Models {
			if brands := st.modelBrands[translitKey(m)]; len(brands) == 1 {
				q.addBrand(brands[0])
				break
			}
		}
	}

	if len(q.targets) == 0 {
		q.guessTargetsFromCatalog(st, qWords, qStems, used, usedWords)
	}
	q.computeTargetBonus(qStems)
	return q
}

// computeTargetBonus rewards canonical names whose words the customer actually
// used. It also drops synonym expansions that hang off a word the customer used
// as a qualifier: "коврик в багажник" must not become "крышка багажника" just
// because the dictionary maps "багажник" to a boot lid.
func (q *Query) computeTargetBonus(qStems []string) {
	set := make(map[string]struct{}, len(qStems))
	for _, s := range qStems {
		set[s] = struct{}{}
	}
	maxBonus := 0
	for i := range q.targets {
		hits := 0
		for _, ts := range q.targets[i].Stems {
			if _, ok := set[ts]; ok {
				hits++
			}
		}
		q.targets[i].Bonus = hits
		if hits > maxBonus {
			maxBonus = hits
		}
	}

	kept := q.targets[:0]
	for _, t := range q.targets {
		if t.Bonus == maxBonus {
			kept = append(kept, t)
			continue
		}
		if len(t.Stems) > 0 {
			if _, anchored := set[t.Stems[0]]; anchored {
				kept = append(kept, t)
			}
		}
	}
	q.targets = kept
	q.Parts = q.Parts[:0]
	for _, t := range q.targets {
		q.Parts = append(q.Parts, t.Label)
	}
}

func (q *Query) addTarget(canonical string) {
	canonical = strings.TrimSpace(canonical)
	if canonical == "" {
		return
	}
	key := normalize(canonical)
	for _, t := range q.targets {
		if normalize(t.Label) == key {
			return
		}
	}
	st := stems(key)
	if len(st) == 0 {
		return
	}
	q.targets = append(q.targets, queryTarget{Label: canonical, Stems: st})
	q.Parts = append(q.Parts, canonical)
}

func (q *Query) addBrand(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	key := compactKey(name)
	for _, b := range q.Brands {
		if compactKey(b) == key {
			return
		}
	}
	q.Brands = append(q.Brands, name)
	if q.Brand == "" {
		q.Brand = name
	}
}

func (q *Query) addModel(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	key := compactKey(name)
	for _, m := range q.Models {
		if compactKey(m) == key {
			return
		}
	}
	q.Models = append(q.Models, name)
	if q.Model == "" {
		q.Model = name
	}
}

// matchCatalogModels finds model names that are not in the dictionary:
// "х1" -> X1, "рав 4" -> RAV4, "x trail" -> X-Trail.
func (q *Query) matchCatalogModels(st *Store, qWords, qStems []string, usedParts, usedWords []bool) {
	type candidate struct {
		model string
		score int
		start int
		end   int
	}
	var best []candidate
	consumed := make([]bool, len(qWords))

	for n := 3; n >= 1; n-- {
		for i := 0; i+n <= len(qWords); i++ {
			ok := true
			for j := 0; j < n; j++ {
				idx := i + j
				if usedWords[idx] || consumed[idx] || (idx < len(usedParts) && usedParts[idx]) {
					ok = false
					break
				}
				if idx < len(qStems) {
					if _, stop := stopStemSet[qStems[idx]]; stop {
						ok = false
						break
					}
				}
			}
			if !ok {
				continue
			}
			joined := strings.Join(qWords[i:i+n], "")
			raw := compactKey(joined)
			key := translitKey(joined)
			if len(key) < 2 || isDigits(key) {
				continue
			}
			for _, hit := range st.catalogModelMatches(raw, key) {
				best = append(best, candidate{model: hit.model, score: hit.score, start: i, end: i + n})
			}
		}
	}

	sort.Slice(best, func(i, j int) bool {
		if best[i].score != best[j].score {
			return best[i].score > best[j].score
		}
		if best[i].end-best[i].start != best[j].end-best[j].start {
			return best[i].end-best[i].start > best[j].end-best[j].start
		}
		return best[i].start < best[j].start
	})
	for _, c := range best {
		taken := false
		for i := c.start; i < c.end; i++ {
			if consumed[i] {
				taken = true
				break
			}
		}
		if taken {
			continue
		}
		for i := c.start; i < c.end; i++ {
			consumed[i] = true
		}
		q.addModel(c.model)
	}
}

func findWordSequence(hay, needle []string, used []bool) int {
	if len(needle) == 0 || len(needle) > len(hay) {
		return -1
	}
	for i := 0; i+len(needle) <= len(hay); i++ {
		ok := true
		for j := range needle {
			if used[i+j] || hay[i+j] != needle[j] {
				ok = false
				break
			}
		}
		if ok {
			return i
		}
	}
	return -1
}

type modelHit struct {
	model string
	score int
}

func (st *Store) catalogModelMatches(raw, key string) []modelHit {
	var out []modelHit
	for _, m := range st.modelEntries {
		// The catalog contains junk model values like "." and "?"; they have
		// no letters or digits and would prefix-match every query.
		if m.key == "" && m.raw == "" {
			continue
		}
		score := 0
		switch {
		case raw != "" && raw == m.raw:
			score = 300
		case len([]rune(key)) >= 2 && m.key != "" && key == m.key:
			score = 300
		case len([]rune(key)) >= 3 && len([]rune(m.key)) >= 2 &&
			(strings.HasPrefix(m.key, key) || strings.HasPrefix(key, m.key)):
			score = 200
		case len([]rune(key)) >= 4 && len([]rune(m.key)) >= 4 && fuzzy(key, m.key):
			score = 100
		}
		if score > 0 {
			out = append(out, modelHit{model: m.name, score: score})
		}
	}
	return out
}

// guessTargetsFromCatalog handles part names that are not in the dictionary:
// "коврики" finds "Коврик багажника" through the stem "коврик".
func (q *Query) guessTargetsFromCatalog(st *Store, qWords, qStems []string, usedParts, usedWords []bool) {
	type guess struct {
		idx   int
		entry VocabEntry
		score int
	}
	var guesses []guess
	for i, s := range qStems {
		if i < len(usedParts) && usedParts[i] {
			continue
		}
		if i < len(usedWords) && usedWords[i] {
			continue
		}
		if utf8.RuneCountInString(s) < 4 || i >= len(qWords) || isDigits(qWords[i]) {
			continue
		}
		if _, stop := stopStemSet[s]; stop {
			continue
		}
		var best VocabEntry
		bestScore := 0
		for _, v := range st.Vocab {
			score := 0
			switch {
			case s == v.Stem:
				score = 1000
			case prefixRatioOK(s, v.Stem):
				score = 500
			case len([]rune(s)) >= 6 && len([]rune(v.Stem)) >= 5 && fuzzy(s, v.Stem):
				score = 200
			}
			if score == 0 {
				continue
			}
			score += v.Count
			if score > bestScore {
				bestScore = score
				best = v
			}
		}
		if bestScore > 0 {
			guesses = append(guesses, guess{idx: i, entry: best, score: bestScore})
		}
	}
	sort.Slice(guesses, func(i, j int) bool {
		if guesses[i].score != guesses[j].score {
			return guesses[i].score > guesses[j].score
		}
		return guesses[i].idx < guesses[j].idx
	})
	if len(guesses) > 3 {
		guesses = guesses[:3]
	}
	for _, g := range guesses {
		q.addTarget(g.entry.Name)
		q.Terms = append(q.Terms, TermHit{
			Term:      qWords[g.idx],
			Canonical: g.entry.Name,
			Known:     false,
		})
	}
}

// prefixRatioOK reports whether a stem prefix is specific enough to mean the
// same word. Without the ratio, "картинк" (picture) would match "карт" (карта
// памяти) just because one starts with the other.
func prefixRatioOK(a, b string) bool {
	ra, rb := utf8.RuneCountInString(a), utf8.RuneCountInString(b)
	if ra < 4 || rb < 4 {
		return false
	}
	if strings.HasPrefix(a, b) {
		return float64(rb)/float64(ra) >= 0.7
	}
	if strings.HasPrefix(b, a) {
		return float64(ra)/float64(rb) >= 0.7
	}
	return false
}

func warehouseFromText(norm string) string {	best := ""
	bestAt := -1
	consider := func(at int, name string) {
		if at >= 0 && (bestAt < 0 || at < bestAt) {
			bestAt = at
			best = name
		}
	}
	consider(strings.Index(norm, "воскресенск"), "voskresensk")
	consider(strings.Index(norm, "мкад"), "mka92")
	consider(strings.Index(norm, "92 км"), "mka92")
	consider(strings.Index(norm, "92км"), "mka92")
	consider(strings.Index(norm, " на 92"), "mka92")
	consider(strings.Index(norm, "москв"), "moscow")
	return best
}
