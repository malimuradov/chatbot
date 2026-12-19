package main

import (
	"sort"
	"strings"
)

// QueryView is the JSON form of the parsed question.
type QueryView struct {
	Text      string    `json:"text"`
	Parts     []string  `json:"parts,omitempty"`
	Brand     string    `json:"brand,omitempty"`
	Brands    []string  `json:"brands,omitempty"`
	Model     string    `json:"model,omitempty"`
	Models    []string  `json:"models,omitempty"`
	Year      int       `json:"year,omitempty"`
	Side      string    `json:"side,omitempty"`
	Position  string    `json:"position,omitempty"`
	Warehouse string    `json:"warehouse,omitempty"`
	Terms     []TermHit `json:"terms,omitempty"`
}

// ItemView is one catalog row in an answer.
type ItemView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Brand        string `json:"brand,omitempty"`
	Model        string `json:"model,omitempty"`
	Body         string `json:"body,omitempty"`
	Year         string `json:"year,omitempty"`
	Side         string `json:"side,omitempty"`     // left | right
	Position     string `json:"position,omitempty"` // front | rear
	Price        int    `json:"price"`
	PriceLabel   string `json:"price_label"`
	Manufacturer string `json:"manufacturer,omitempty"`
	OEM          string `json:"oem,omitempty"`
	Cross        string `json:"cross,omitempty"`
	Donor        string `json:"donor,omitempty"`
	Image        string `json:"image,omitempty"`
	Stock        Stock  `json:"stock"`
	Free         int    `json:"free"`
	Expected     int    `json:"expected"`
	Available    bool   `json:"available"`
}

// LookupResult is the /v1/lookup answer. It is DB-shaped: the caller decides
// how to phrase it.
type LookupResult struct {
	Found  bool       `json:"found"`
	Exact  bool       `json:"exact"`
	Reason string     `json:"reason,omitempty"` // no_part | no_match
	Query  QueryView  `json:"query"`
	Items  []ItemView `json:"items,omitempty"`
	Total  int        `json:"total"`
	Relaxed []string  `json:"relaxed,omitempty"`
	Near   []string   `json:"near,omitempty"`
}

type stage struct {
	brand bool
	model bool
	year  bool
}

type scoredItem struct {
	index  int
	score  int
	strong bool
}

// Lookup is the single read operation the bridge uses. It tries the strict
// interpretation first and then relaxes year, model and brand in that order,
// reporting which filters were relaxed.
func (s *Store) Lookup(text string, limit int) LookupResult {
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	q := parseQuery(text, s)
	out := LookupResult{Query: queryView(q)}
	if len(q.targets) == 0 {
		out.Reason = "no_part"
		return out
	}

	brandKeys := make([]string, 0, len(q.Brands))
	for _, b := range q.Brands {
		brandKeys = append(brandKeys, compactKey(b))
	}
	modelKeys := make([]struct{ key, raw string }, 0, len(q.Models))
	for _, m := range q.Models {
		modelKeys = append(modelKeys, struct{ key, raw string }{translitKey(m), compactKey(m)})
	}

	stages := []stage{{brand: true, model: true, year: true}}
	if q.Year > 0 {
		stages = append(stages, stage{brand: true, model: true, year: false})
	}
	if len(q.Models) > 0 {
		// The model implies the brand: "камри на BMW" is nonsense, so the
		// brand filter is never dropped once a model was named.
		stages = append(stages, stage{brand: true, model: false, year: false})
	}

	for _, st := range stages {
		var found []scoredItem
		hasStrong := false
		for i := range s.Parts {
			p := &s.Parts[i]
			score, strong := partScore(q, p)
			if score == 0 {
				continue
			}
			if st.brand && len(brandKeys) > 0 && !brandKeyMatches(p.BrandKey, brandKeys) {
				continue
			}
			if st.model && len(modelKeys) > 0 && !modelKeyMatches(p, modelKeys) {
				continue
			}
			if st.year && q.Year > 0 && !yearMatches(p, q.Year) {
				continue
			}
			if q.Side != "" && p.Side != "" && p.Side != q.Side {
				continue
			}
			if strong {
				hasStrong = true
			}
			found = append(found, scoredItem{index: i, score: boost(score, q, p), strong: strong})
		}
		if len(found) == 0 {
			continue
		}
		if hasStrong {
			filtered := found[:0]
			for _, it := range found {
				if it.strong {
					filtered = append(filtered, it)
				}
			}
			found = filtered
		}
		sort.Slice(found, func(i, j int) bool {
			a, b := found[i], found[j]
			if a.score != b.score {
				return a.score > b.score
			}
			pa, pb := &s.Parts[a.index], &s.Parts[b.index]
			if pa.Free() != pb.Free() {
				return pa.Free() > pb.Free()
			}
			if pa.Price != pb.Price {
				return pa.Price < pb.Price
			}
			return pa.ID < pb.ID
		})
		out.Found = true
		out.Exact = hasStrong
		out.Total = len(found)
		if len(found) > limit {
			found = found[:limit]
		}
		out.Items = make([]ItemView, len(found))
		for i, it := range found {
			out.Items[i] = itemView(s.Parts[it.index])
		}
		out.Relaxed = relaxedFilters(q, st)
		return out
	}

	out.Reason = "no_match"
	out.Near = nearNames(s, q)
	return out
}

func queryView(q Query) QueryView {
	return QueryView{
		Text:      q.Text,
		Parts:     q.Parts,
		Brand:     q.Brand,
		Brands:    q.Brands,
		Model:     q.Model,
		Models:    q.Models,
		Year:      q.Year,
		Side:      q.Side,
		Position:  q.Position,
		Warehouse: q.Warehouse,
		Terms:     q.Terms,
	}
}

func partScore(q Query, p *Part) (int, bool) {
	best := 0
	strong := false
	for _, t := range q.targets {
		if len(t.Stems) == 0 {
			continue
		}
		if hasStemPrefix(p.NameStems, t.Stems) {
			n := 130 - minInt(len(p.NameStems), 25) + t.Bonus*3
			if n > best {
				best = n
				strong = true
			}
			continue
		}
		if containsStems(p.NameStems, t.Stems) && best < 30 {
			best = 30
		}
	}
	return best, strong
}

func boost(score int, q Query, p *Part) int {
	if p.Free() > 0 {
		score += 10
	}
	if p.Expected() > 0 {
		score += 2
	}
	if q.Side != "" && p.Side == q.Side {
		score += 5
	}
	if q.Position != "" && p.Position == q.Position {
		score += 4
	}
	if p.Price > 0 {
		score += 2
	}
	return score
}

func hasStemPrefix(name, target []string) bool {
	if len(target) > len(name) {
		return false
	}
	for i := range target {
		if name[i] != target[i] {
			return false
		}
	}
	return true
}

func containsStems(name, target []string) bool {
	for _, t := range target {
		found := false
		for _, n := range name {
			if n == t {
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

func brandKeyMatches(rowKey string, canonicalKeys []string) bool {
	if rowKey == "" {
		return false
	}
	for _, key := range canonicalKeys {
		if key == "" {
			continue
		}
		if rowKey == key {
			return true
		}
		// The row is allowed to be more specific: "mercedesbenz" matches
		// "mercedes", "ladavaz" matches "lada".
		if len([]rune(key)) >= 4 && strings.Contains(rowKey, key) {
			return true
		}
		if len([]rune(key)) >= 6 && len([]rune(rowKey)) >= 6 &&
			levenshtein(rowKey, key) <= 2 {
			return true
		}
	}
	return false
}

func modelKeyMatches(p *Part, canonical []struct{ key, raw string }) bool {
	if p.ModelKey == "" && p.ModelRawKey == "" {
		return false
	}
	for _, m := range canonical {
		if m.key == "" {
			continue
		}
		if p.ModelKey == m.key || p.ModelRawKey == m.raw {
			return true
		}
		if len([]rune(m.key)) >= 3 &&
			(strings.HasPrefix(p.ModelKey, m.key) || strings.HasPrefix(m.key, p.ModelKey)) {
			return true
		}
		if len([]rune(m.key)) >= 4 && len([]rune(p.ModelKey)) >= 4 && fuzzy(m.key, p.ModelKey) {
			return true
		}
	}
	return false
}

func yearMatches(p *Part, year int) bool {
	if p.YearFrom == 0 {
		return false
	}
	to := p.YearTo
	if to == 0 {
		to = p.YearFrom
	}
	return year >= p.YearFrom && year <= to
}

func relaxedFilters(q Query, st stage) []string {
	var out []string
	if q.Year > 0 && !st.year {
		out = append(out, "year")
	}
	if len(q.Models) > 0 && !st.model {
		out = append(out, "model")
	}
	if len(q.Brands) > 0 && !st.brand {
		out = append(out, "brand")
	}
	return out
}

func nearNames(s *Store, q Query) []string {
	if len(q.targets) == 0 {
		return nil
	}
	var out []string
	for _, n := range s.Names {
		ns := stems(normalize(n.Name))
		if len(ns) == 0 {
			continue
		}
		for _, t := range q.targets {
			if len(t.Stems) == 0 {
				continue
			}
			first := t.Stems[0]
			if ns[0] == first ||
				(len([]rune(first)) >= 4 && len([]rune(ns[0])) >= 4 &&
					(strings.HasPrefix(ns[0], first) || strings.HasPrefix(first, ns[0]))) ||
				(len([]rune(first)) >= 6 && fuzzy(ns[0], first)) {
				out = append(out, n.Name)
				break
			}
		}
		if len(out) >= 5 {
			break
		}
	}
	return out
}

func itemView(p Part) ItemView {
	return ItemView{
		ID:           p.ID,
		Name:         p.Name,
		Brand:        p.Brand,
		Model:        p.Model,
		Body:         p.Body,
		Year:         p.Year,
		Side:         p.Side,
		Position:     p.Position,
		Price:        p.Price,
		PriceLabel:   formatRub(p.Price),
		Manufacturer: p.Manufacturer,
		OEM:          p.OEM,
		Cross:        p.Cross,
		Donor:        p.Donor,
		Image:        p.Image,
		Stock:        p.Stock,
		Free:         p.Free(),
		Expected:     p.Expected(),
		Available:    p.Free() > 0,
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
