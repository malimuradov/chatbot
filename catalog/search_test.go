package main

import (
	"os"
	"path/filepath"
	"testing"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	st := &Store{Parts: []Part{
		{ID: "1", Name: "Фара", Brand: "BMW", Model: "X1", Year: "2016-2022", YearFrom: 2016, YearTo: 2022,
			Side: "left", Position: "front", Price: 12000,
			Stock: Stock{Moscow: WarehouseStock{Free: 2}}},
		{ID: "2", Name: "Фара противотуманная", Brand: "BMW", Model: "X1", Year: "2016-2022", YearFrom: 2016, YearTo: 2022,
			Side: "right", Position: "front", Price: 0},
		{ID: "3", Name: "Панель передняя", Brand: "Toyota", Model: "Camry", Year: "2018-2024", YearFrom: 2018, YearTo: 2024,
			Price: 30000, Stock: Stock{Mka92: WarehouseStock{Free: 1}}},
		{ID: "4", Name: "Торпедо", Brand: "Toyota", Model: "Camry", Year: "2018-2024", YearFrom: 2018, YearTo: 2024,
			Price: 15000},
		{ID: "5", Name: "Стекло лобовое", Brand: "Toyota", Model: "Camry", Year: "2018-2024", YearFrom: 2018, YearTo: 2024,
			Price: 9000, Stock: Stock{Voskresensk: WarehouseStock{Free: 1, Reserved: 1}}},
		{ID: "6", Name: "Крыло", Brand: "Lada", Model: "Vesta", Year: "2015-2023", YearFrom: 2015, YearTo: 2023,
			Side: "left", Price: 5000},
		{ID: "7", Name: "Кулак поворотный", Brand: "Lada", Model: "Vesta", Year: "2015-2023", YearFrom: 2015, YearTo: 2023,
			Price: 4000, Stock: Stock{Moscow: WarehouseStock{Expected: 2}}},
	}}
	st.Dict = testDictionary(t)
	st.Finalize()
	return st
}

func testDictionary(t *testing.T) *Dictionary {
	t.Helper()
	path := filepath.Join(t.TempDir(), "dict.json")
	const body = `{
  "version": 1,
  "parts": [
    {"term": "фара", "canonical": ["фара"]},
    {"term": "противотуманка", "canonical": ["фара противотуманная"]},
    {"term": "телевизор", "canonical": ["панель передняя"]},
    {"term": "торпеда", "canonical": ["торпедо"]},
    {"term": "лобовуха", "canonical": ["стекло лобовое"]},
    {"term": "лопух", "canonical": ["крыло"]},
    {"term": "кулак", "canonical": ["кулак поворотный"]}
  ],
  "brands": [
    {"term": "бмв", "canonical": ["BMW"]},
    {"term": "тойота", "canonical": ["Toyota"]},
    {"term": "лада", "canonical": ["Lada"]}
  ],
  "models": [
    {"term": "камри", "model": "Camry", "brand": "Toyota"},
    {"term": "веста", "model": "Vesta", "brand": "Lada"}
  ]
}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write dictionary: %v", err)
	}
	d, err := LoadDictionary(path)
	if err != nil {
		t.Fatalf("LoadDictionary: %v", err)
	}
	return d
}

func TestNormalizeAndStem(t *testing.T) {
	cases := map[string]string{
		"ФАРА,":            "фара",
		"  Панель   передняя  ": "панель передняя",
		"Ёлка-палка":       "елка палка",
	}
	for in, want := range cases {
		if got := normalize(in); got != want {
			t.Errorf("normalize(%q) = %q, want %q", in, got, want)
		}
	}
	for _, pair := range [][2]string{
		{"фара", "фары"},
		{"фару", "фара"},
		{"крыло", "крылья"},
		{"подкрылок", "подкрылки"},
	} {
		if stem(pair[0]) != stem(pair[1]) {
			t.Errorf("stem(%q)=%q != stem(%q)=%q", pair[0], stem(pair[0]), pair[1], stem(pair[1]))
		}
	}
	if translitKey("Камри") != translitKey("Camry") {
		t.Errorf("translit mismatch: %q vs %q", translitKey("Камри"), translitKey("Camry"))
	}
	if translitKey("Икс 1") != translitKey("X1") {
		t.Errorf("translit mismatch: %q vs %q", translitKey("Икс 1"), translitKey("X1"))
	}
}

func TestParseColloquial(t *testing.T) {
	st := testStore(t)
	q := parseQuery("телевизор на камри есть?", st)
	if len(q.Parts) == 0 || q.Parts[0] != "панель передняя" {
		t.Fatalf("parts = %v, want панель передняя", q.Parts)
	}
	if q.Model != "Camry" {
		t.Errorf("model = %q, want Camry", q.Model)
	}
	if q.Brand != "Toyota" {
		t.Errorf("brand = %q, want Toyota", q.Brand)
	}
}

func TestLookupFindsAvailablePart(t *testing.T) {
	st := testStore(t)
	res := st.Lookup("есть ли фара на бмв х1 2019?", 5)
	if !res.Found {
		t.Fatalf("not found, reason=%q near=%v", res.Reason, res.Near)
	}
	if res.Query.Brand != "BMW" {
		t.Fatalf("brand = %q, want BMW", res.Query.Brand)
	}
	if res.Query.Model != "X1" {
		t.Fatalf("model = %q, want X1", res.Query.Model)
	}
	if res.Query.Year != 2019 {
		t.Fatalf("year = %d, want 2019", res.Query.Year)
	}
	if len(res.Items) == 0 || !res.Items[0].Available {
		t.Fatalf("items = %+v, want an available part first", res.Items)
	}
}

func TestLookupRelaxesYear(t *testing.T) {
	st := testStore(t)
	res := st.Lookup("фара бмв х1 2010", 5)
	if !res.Found {
		t.Fatalf("not found, reason=%q", res.Reason)
	}
	found := false
	for _, r := range res.Relaxed {
		if r == "year" {
			found = true
		}
	}
	if !found {
		t.Fatalf("relaxed = %v, want year", res.Relaxed)
	}
}

func TestLookupNoPart(t *testing.T) {
	st := testStore(t)
	res := st.Lookup("здравствуйте, вы работаете?", 5)
	if res.Found || res.Reason != "no_part" {
		t.Fatalf("got found=%v reason=%q, want no_part", res.Found, res.Reason)
	}
}

func TestLookupSideFilter(t *testing.T) {
	st := testStore(t)
	res := st.Lookup("левое крыло на весту", 5)
	if !res.Found {
		t.Fatalf("not found, reason=%q", res.Reason)
	}
	for _, it := range res.Items {
		if it.ID == "6" && it.Side != "left" {
			t.Fatalf("side = %q, want left", it.Side)
		}
	}
}

func TestParseSideDoesNotMatchLongWords(t *testing.T) {
	st := testStore(t)
	q := parseQuery("как правильно поставить фару", st)
	if q.Side != "" {
		t.Fatalf("side = %q, want none for \"правильно\"", q.Side)
	}
	if q := parseQuery("фара справа", st); q.Side != "right" {
		t.Fatalf("side = %q, want right", q.Side)
	}
}

func TestFormatRub(t *testing.T) {
	cases := map[int]string{0: "цена по запросу", 900: "900 ₽", 12345: "12 345 ₽"}
	for in, want := range cases {
		if got := formatRub(in); got != want {
			t.Errorf("formatRub(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestDictionaryRejectsDuplicates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dict.json")
	body := `{"parts":[{"term":"фара","canonical":["фара"]},{"term":"Фара","canonical":["фара"]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDictionary(path); err == nil {
		t.Fatal("expected duplicate term error")
	}
}

func TestDictionaryRejectsEmptyCanonical(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dict.json")
	body := `{"parts":[{"term":"фара","canonical":[]}]}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDictionary(path); err == nil {
		t.Fatal("expected empty canonical error")
	}
}

func TestParseYearRange(t *testing.T) {
	cases := []struct {
		in       string
		from, to int
	}{
		{"2019", 2019, 2019},
		{"2019-2022", 2019, 2022},
		{"2021 - 2024", 2021, 2024},
		{"2015 - н.в.", 2015, 2100},
		{"", 0, 0},
	}
	for _, c := range cases {
		from, to := parseYearRange(c.in)
		if from != c.from || to != c.to {
			t.Errorf("parseYearRange(%q) = %d,%d, want %d,%d", c.in, from, to, c.from, c.to)
		}
	}
}
