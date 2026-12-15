package main

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// WarehouseStock is the stock of one part at one warehouse.
type WarehouseStock struct {
	Free     int `json:"free"`
	Reserved int `json:"reserved"`
	Expected int `json:"expected"`
}

// Stock is the stock of a part at the three warehouses of the catalog.
type Stock struct {
	Moscow      WarehouseStock `json:"moscow"`
	Mka92       WarehouseStock `json:"mka92"`
	Voskresensk WarehouseStock `json:"voskresensk"`
}

// Part is one row of the catalog, trimmed to the fields a support answer uses.
type Part struct {
	ID           string
	Name         string
	Brand        string
	Model        string
	Body         string
	Year         string
	YearFrom     int
	YearTo       int
	Side         string // "left", "right" or ""
	Position     string // "front", "rear" or ""
	Donor        string
	Price        int
	Manufacturer string
	OEM          string
	Cross        string
	Image        string

	Stock Stock

	// Precomputed search keys (see Finalize).
	NameKey    string
	NameStems  []string
	BrandKey   string
	ModelKey   string
	ModelRawKey string
}

// Free returns the number of freely available units at all warehouses.
func (p Part) Free() int {
	return p.Stock.Moscow.Free + p.Stock.Mka92.Free + p.Stock.Voskresensk.Free
}

// Expected returns the number of units expected at all warehouses.
func (p Part) Expected() int {
	return p.Stock.Moscow.Expected + p.Stock.Mka92.Expected + p.Stock.Voskresensk.Expected
}

// NameCount is a distinct part name with its row count.
type NameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// VocabEntry maps a part-name stem to a representative catalog name.
type VocabEntry struct {
	Stem  string
	Name  string
	Count int
}

// Stats describes the loaded catalog.
type Stats struct {
	Rows       int       `json:"rows"`
	Parts      int       `json:"parts"`
	Brands     int       `json:"brands"`
	Models     int       `json:"models"`
	WithFree   int       `json:"with_free"`
	CSVPath    string    `json:"csv_path,omitempty"`
	DictPath   string    `json:"dict_path,omitempty"`
	LoadedAt   time.Time `json:"loaded_at"`
	LoadMillis int64     `json:"load_ms"`
}

// Store is the in-memory catalog. It is read-only after Finalize.
type Store struct {
	Parts  []Part
	ByID   map[string]int
	Dict   *Dictionary
	Stats  Stats
	Names  []NameCount
	Vocab  []VocabEntry
	Brands []string
	Models []string

	brandModels  map[string][]string // compact brand key -> model names
	brandPhrases []brandPhrase
	modelEntries []modelEntry
	modelBrands  map[string][]string // translit model key -> brands
}

// Finalize precomputes every key used by search and builds the small indexes.
// LoadCSV calls it; tests call it after constructing Parts by hand.
func (s *Store) Finalize() {
	s.ByID = make(map[string]int, len(s.Parts))
	brandSet := make(map[string]struct{})
	modelSet := make(map[string]struct{})
	nameSet := make(map[string]struct{})
	brandModels := make(map[string]map[string]struct{})
	vocabCount := make(map[string]int)
	vocabName := make(map[string]string)
	withFree := 0

	for i := range s.Parts {
		p := &s.Parts[i]
		p.NameKey = normalize(p.Name)
		p.NameStems = stems(p.NameKey)
		p.BrandKey = compactKey(p.Brand)
		p.ModelKey = translitKey(p.Model)
		p.ModelRawKey = compactKey(p.Model)
		if p.ID != "" {
			if _, exists := s.ByID[p.ID]; !exists {
				s.ByID[p.ID] = i
			}
		}
		if p.Free() > 0 {
			withFree++
		}
		if b := strings.TrimSpace(p.Brand); b != "" {
			brandSet[b] = struct{}{}
			key := compactKey(b)
			if key != "" {
				if brandModels[key] == nil {
					brandModels[key] = make(map[string]struct{})
				}
				if m := strings.TrimSpace(p.Model); m != "" {
					brandModels[key][m] = struct{}{}
				}
			}
		}
		if m := strings.TrimSpace(p.Model); m != "" {
			modelSet[m] = struct{}{}
		}
		if n := strings.TrimSpace(p.Name); n != "" {
			if _, seen := nameSet[n]; !seen {
				nameSet[n] = struct{}{}
			}
			if len(p.NameStems) > 0 {
				st := p.NameStems[0]
				vocabCount[st]++
				if old, ok := vocabName[st]; !ok || n < old {
					vocabName[st] = n
				}
			}
		}
	}

	s.Brands = sortedKeys(brandSet)
	s.Models = sortedKeys(modelSet)
	s.Names = make([]NameCount, 0, len(nameSet))
	for n := range nameSet {
		s.Names = append(s.Names, NameCount{Name: n})
	}
	// The count of a distinct name is the number of rows with that name.
	counts := make(map[string]int, len(s.Names))
	for i := range s.Parts {
		counts[strings.TrimSpace(s.Parts[i].Name)]++
	}
	for i := range s.Names {
		s.Names[i].Count = counts[s.Names[i].Name]
	}
	sort.Slice(s.Names, func(i, j int) bool {
		if s.Names[i].Count != s.Names[j].Count {
			return s.Names[i].Count > s.Names[j].Count
		}
		return s.Names[i].Name < s.Names[j].Name
	})

	s.Vocab = make([]VocabEntry, 0, len(vocabCount))
	for st, n := range vocabCount {
		s.Vocab = append(s.Vocab, VocabEntry{Stem: st, Name: vocabName[st], Count: n})
	}
	sort.Slice(s.Vocab, func(i, j int) bool {
		if s.Vocab[i].Count != s.Vocab[j].Count {
			return s.Vocab[i].Count > s.Vocab[j].Count
		}
		return s.Vocab[i].Stem < s.Vocab[j].Stem
	})

	s.brandModels = make(map[string][]string, len(brandModels))
	for key, models := range brandModels {
		s.brandModels[key] = sortedKeys(models)
	}

	s.brandPhrases = make([]brandPhrase, 0, len(s.Brands))
	for _, b := range s.Brands {
		s.brandPhrases = append(s.brandPhrases, brandPhrase{
			name:  b,
			words: strings.Fields(normalize(b)),
		})
	}
	sort.Slice(s.brandPhrases, func(i, j int) bool {
		a, b := s.brandPhrases[i], s.brandPhrases[j]
		if len(a.words) != len(b.words) {
			return len(a.words) > len(b.words)
		}
		return len([]rune(a.name)) > len([]rune(b.name))
	})

	s.modelEntries = make([]modelEntry, 0, len(s.Models))
	for _, m := range s.Models {
		s.modelEntries = append(s.modelEntries, modelEntry{
			name: m,
			key:  translitKey(m),
			raw:  compactKey(m),
		})
	}
	sort.Slice(s.modelEntries, func(i, j int) bool {
		return len([]rune(s.modelEntries[i].name)) > len([]rune(s.modelEntries[j].name))
	})

	// Which brand does a model belong to? "х4" without a brand should still be
	// BMW. Only unambiguous models are used for this.
	modelBrands := make(map[string]map[string]struct{})
	for i := range s.Parts {
		p := &s.Parts[i]
		if p.BrandKey == "" || p.Model == "" {
			continue
		}
		key := translitKey(p.Model)
		if key == "" {
			continue
		}
		if modelBrands[key] == nil {
			modelBrands[key] = make(map[string]struct{})
		}
		modelBrands[key][p.Brand] = struct{}{}
	}
	s.modelBrands = make(map[string][]string, len(modelBrands))
	for key, brands := range modelBrands {
		s.modelBrands[key] = sortedKeys(brands)
	}

	s.Stats.Rows = len(s.Parts)
	s.Stats.Parts = len(s.Names)
	s.Stats.Brands = len(s.Brands)
	s.Stats.Models = len(s.Models)
	s.Stats.WithFree = withFree
	if s.Stats.LoadedAt.IsZero() {
		s.Stats.LoadedAt = time.Now().UTC()
	}
}

func sortedKeys[T any](m map[string]T) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// parseYearRange extracts the first and last four-digit year from a value like
// "2019-2022" or "2021 - 2024". "2024 - н.в" is open-ended.
func parseYearRange(raw string) (int, int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0
	}
	var years []int
	for i := 0; i+4 <= len(raw); i++ {
		chunk := raw[i : i+4]
		if (strings.HasPrefix(chunk, "19") || strings.HasPrefix(chunk, "20")) &&
			isDigits(chunk[2:]) {
			n, err := strconv.Atoi(chunk)
			if err == nil {
				years = append(years, n)
				i += 3
			}
		}
	}
	if len(years) == 0 {
		return 0, 0
	}
	from, to := years[0], years[len(years)-1]
	if len(years) == 1 {
		to = from
		low := strings.ToLower(raw)
		if strings.Contains(low, "н.в") || strings.Contains(low, "н. в") ||
			strings.Contains(low, "наст") {
			to = 2100
		}
	}
	return from, to
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func normalizeSide(raw string) string {
	low := normalize(raw)
	switch {
	case strings.Contains(low, "лев"):
		return "left"
	case strings.Contains(low, "прав"):
		return "right"
	}
	return ""
}

func normalizePosition(raw string) string {
	low := normalize(raw)
	switch {
	case strings.Contains(low, "перед"):
		return "front"
	case strings.Contains(low, "зад"):
		return "rear"
	}
	return ""
}

// formatRub renders an integer price with space-separated thousands.
func formatRub(price int) string {
	if price <= 0 {
		return "цена по запросу"
	}
	s := strconv.Itoa(price)
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	parts = append([]string{s}, parts...)
	return strings.Join(parts, " ") + " ₽"
}
