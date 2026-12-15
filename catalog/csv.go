package main

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// LoadCSV parses the CP1251 semicolon-separated catalog export into memory.
// The preview image column is skipped: it is the largest field and is not used
// by any answer.
func LoadCSV(path string) (*Store, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open csv: %w", err)
	}
	defer f.Close()

	started := time.Now()
	r := csv.NewReader(f)
	r.Comma = ';'
	r.FieldsPerRecord = -1
	r.LazyQuotes = true

	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read csv header: %w", err)
	}
	idx := make(map[string]int, len(header))
	for i, raw := range header {
		name := strings.TrimSpace(decodeCP1251([]byte(raw)))
		name = strings.TrimPrefix(name, "\ufeff")
		idx[name] = i
	}
	need := []string{
		"Номер товара", "Запчасть", "Марка", "Модель", "Кузов", "Год выпуска",
		"Передний / Задний", "Левый / Правый", "Номер донора", "Цена",
		"Производитель", "Номер производителя", "Кросс-номера",
		"Москва (свободно)", "Москва (резерв)", "Москва (ожидается)",
		"92км МКАД (свободно)", "92км МКАД (резерв)", "92км МКАД (ожидается)",
		"Воскресенск (свободно)", "Воскресенск (резерв)", "Воскресенск (ожидается)",
	}
	for _, name := range need {
		if _, ok := idx[name]; !ok {
			return nil, fmt.Errorf("csv has no column %q", name)
		}
	}

	st := &Store{Parts: make([]Part, 0, 100000)}
	field := func(rec []string, name string) string {
		i := idx[name]
		if i >= len(rec) {
			return ""
		}
		return trimField(decodeCP1251([]byte(rec[i])))
	}
	atoi := func(rec []string, name string) int {
		return parseIntLoose(field(rec, name))
	}

	for line := 2; ; line++ {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read csv line %d: %w", line, err)
		}
		name := field(rec, "Запчасть")
		if name == "" {
			continue
		}
		yearRaw := field(rec, "Год выпуска")
		from, to := parseYearRange(yearRaw)
		p := Part{
			ID:           field(rec, "Номер товара"),
			Name:         name,
			Brand:        field(rec, "Марка"),
			Model:        field(rec, "Модель"),
			Body:         field(rec, "Кузов"),
			Year:         yearRaw,
			YearFrom:     from,
			YearTo:       to,
			Side:         normalizeSide(field(rec, "Левый / Правый")),
			Position:     normalizePosition(field(rec, "Передний / Задний")),
			Donor:        field(rec, "Номер донора"),
			Price:        atoi(rec, "Цена"),
			Manufacturer: field(rec, "Производитель"),
			OEM:          field(rec, "Номер производителя"),
			Cross:        field(rec, "Кросс-номера"),
			Image:        firstURL(field(rec, "Превью")),
			Stock: Stock{
				Moscow: WarehouseStock{
					Free:     atoi(rec, "Москва (свободно)"),
					Reserved: atoi(rec, "Москва (резерв)"),
					Expected: atoi(rec, "Москва (ожидается)"),
				},
				Mka92: WarehouseStock{
					Free:     atoi(rec, "92км МКАД (свободно)"),
					Reserved: atoi(rec, "92км МКАД (резерв)"),
					Expected: atoi(rec, "92км МКАД (ожидается)"),
				},
				Voskresensk: WarehouseStock{
					Free:     atoi(rec, "Воскресенск (свободно)"),
					Reserved: atoi(rec, "Воскресенск (резерв)"),
					Expected: atoi(rec, "Воскресенск (ожидается)"),
				},
			},
		}
		st.Parts = append(st.Parts, p)
	}
	if len(st.Parts) == 0 {
		return nil, fmt.Errorf("csv %s contains no usable rows", path)
	}
	st.Stats.CSVPath = path
	st.Stats.LoadedAt = time.Now().UTC()
	st.Finalize()
	st.Stats.LoadMillis = time.Since(started).Milliseconds()
	return st, nil
}

func trimField(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return r == '\u00a0' || unicode.IsSpace(r)
	})
}

// firstURL returns the first public image URL of a row. The preview column
// holds a comma-separated list; only the first link is kept, so the row stays
// small and an answer can offer a photo without loading the whole gallery.
func firstURL(raw string) string {
	for _, part := range strings.Split(raw, ",") {
		u := strings.TrimSpace(part)
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			return u
		}
	}
	return ""
}

func parseIntLoose(s string) int {	var digits strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	if digits.Len() == 0 {
		return 0
	}
	n, err := strconv.Atoi(digits.String())
	if err != nil {
		return 0
	}
	return n
}
