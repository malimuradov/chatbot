package text

import (
	"bufio"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"

	"chatbot.local/bot/internal/testutil"
)

type tokenCase struct {
	Text   string   `json:"text"`
	Tokens []string `json:"tokens"`
	Lang   string   `json:"lang"`
}

func loadCases(t *testing.T) []tokenCase {
	t.Helper()
	f, err := os.Open(testutil.Path(t, "examples/fixtures/tokenizer_cases.jsonl"))
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	var cases []tokenCase
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var c tokenCase
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatalf("parse fixture line: %v", err)
		}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	if len(cases) == 0 {
		t.Fatal("empty tokenizer fixture")
	}
	return cases
}

func TestTokenizerParity(t *testing.T) {
	for _, c := range loadCases(t) {
		got := Tokenize(c.Text)
		// nil and [] both mean "no tokens"; JSON unmarshals [] as non-nil.
		if !slices.Equal(got, c.Tokens) {
			t.Errorf("Tokenize(%q)\n got: %#v\nwant: %#v", c.Text, got, c.Tokens)
		}
		if lang := DetectLanguage(c.Text, "en"); lang != c.Lang {
			t.Errorf("DetectLanguage(%q) = %q, want %q", c.Text, lang, c.Lang)
		}
	}
}

func TestTokenizeEdgeCases(t *testing.T) {
	if got := Tokenize(""); got != nil {
		t.Fatalf("empty input: got %#v", got)
	}
	if got := Tokenize("1234 5 6 a b"); !reflect.DeepEqual(got, []string{"1234", "5", "6"}) {
		t.Fatalf("digits: %#v", got)
	}
	if got := Stem("vpn"); got != "vpn" {
		t.Fatalf("short stem changed: %q", got)
	}
	if got := Stem("подключение"); got != "подключен" {
		t.Fatalf("russian stem: %q", got)
	}
}

func BenchmarkTokenize(b *testing.B) {
	s := "The VPN connection failed with error 789. Проверьте подключение и пароль."
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Tokenize(s)
	}
}
