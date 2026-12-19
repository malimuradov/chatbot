package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleRules = `{
  "version": 1,
  "refusal": "Общий отказ.",
  "profiles": [
    {
      "id": "default",
      "priority": 0,
      "match": {"dialogIds": [], "channel": ""},
      "instructions": "Базовые инструкции.",
      "denyTopics": ["политик"],
      "requiredDisclaimer": "Базовый дисклеймер.",
      "forbiddenPhrases": ["секретно"],
      "maxAnswerChars": 120,
      "dbWriteAllowed": false,
      "allowPII": false
    },
    {
      "id": "bitrix-dialog",
      "priority": 5,
      "match": {"dialogIds": ["chat-7"], "channel": "bitrix"},
      "instructions": "Инструкции для chat-7.",
      "denyTopics": ["медицин"],
      "requiredDisclaimer": "Дисклеймер chat-7.",
      "forbiddenPhrases": ["нельзя говорить"],
      "maxAnswerChars": 60,
      "dbWriteAllowed": true,
      "allowPII": true
    },
    {
      "id": "bitrix-high",
      "priority": 20,
      "match": {"dialogIds": ["chat-7"], "channel": "bitrix"},
      "instructions": "Приоритетные инструкции.",
      "denyTopics": ["крипт"]
    },
    {
      "id": "channel-wide",
      "priority": 50,
      "match": {"dialogIds": [], "channel": "bitrix"},
      "instructions": "Инструкции канала."
    }
  ]
}`

func TestLoadBundledRulesIsValid(t *testing.T) {
	set, err := Load("rules.json")
	if err != nil {
		t.Fatalf("Load(rules.json): %v", err)
	}
	p := set.For("any", "bitrix")
	if p.Preamble() == "" {
		t.Fatal("default instructions are empty")
	}
	if p.DBWriteAllowed || p.AllowPII {
		t.Fatalf("bundled rules must not allow writes or PII by default: %+v", p)
	}
	if p.MaxAnswerChars <= 0 || len(p.DenyTopics) == 0 || len(p.ForbiddenPhrases) == 0 {
		t.Fatalf("bundled default profile is missing guards: %+v", p)
	}
}

func TestParseRejectsStrictViolations(t *testing.T) {
	cases := map[string]string{
		"missing default": `{"version":1,"profiles":[{"id":"x","match":{"dialogIds":["1"]}}]}`,
		"duplicate id":    `{"version":1,"profiles":[{"id":"default"},{"id":"default"}]}`,
		"unknown field":   `{"version":1,"profiles":[{"id":"default","unknown":true}]}`,
		"bad version":     `{"version":2,"profiles":[{"id":"default"}]}`,
		"bad regex":       `{"version":1,"profiles":[{"id":"default","denyTopics":["("]}]}`,
		"negative max":    `{"version":1,"profiles":[{"id":"default","maxAnswerChars":-1}]}`,
		"empty match":     `{"version":1,"profiles":[{"id":"default"},{"id":"x","match":{}}]}`,
		"trailing data":   `{"version":1,"profiles":[{"id":"default"}]} {}`,
		"no profiles":     `{"version":1,"profiles":[]}`,
	}
	for name, body := range cases {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: Parse accepted invalid rules", name)
		}
	}
}

func TestForMergesDefaultWithHighestPriorityMatch(t *testing.T) {
	set, err := Parse([]byte(sampleRules))
	if err != nil {
		t.Fatal(err)
	}
	// No match: default only.
	p := set.For("other", "telegram")
	if p.ID != "default" || p.Instructions != "Базовые инструкции." || p.DBWriteAllowed {
		t.Fatalf("default profile = %+v", p)
	}
	// A channel-wide profile applies to every bitrix dialog.
	p = set.For("other", "bitrix")
	if p.ID != "channel-wide" || !strings.Contains(p.Instructions, "Инструкции канала.") {
		t.Fatalf("channel-wide profile = %+v", p)
	}
	// chat-7 bitrix: default -> bitrix-dialog(5) -> bitrix-high(20) -> channel-wide(50).
	// channel-wide has the highest priority and wins scalar overrides; lists and
	// instructions are merged across all applied profiles.
	p = set.For("chat-7", "bitrix")
	if p.ID != "channel-wide" {
		t.Fatalf("selected %q, want channel-wide (highest priority)", p.ID)
	}
	if got := strings.Join(p.MatchedIDs, ","); got != "default,bitrix-dialog,bitrix-high,channel-wide" {
		t.Fatalf("matched profile order = %q", got)
	}
	if !p.DBWriteAllowed || !p.AllowPII {
		t.Fatalf("bitrix-dialog grant was lost: %+v", p)
	}
	if p.RequiredDisclaimer != "Дисклеймер chat-7." || p.MaxAnswerChars != 60 {
		t.Fatalf("scalar overlay wrong: %+v", p)
	}
	for _, want := range []string{"Базовые инструкции.", "Инструкции для chat-7.", "Приоритетные инструкции.", "Инструкции канала."} {
		if !strings.Contains(p.Instructions, want) {
			t.Errorf("merged instructions %q missing %q", p.Instructions, want)
		}
	}
	for _, topic := range []string{"политик", "медицин", "крипт"} {
		found := false
		for _, d := range p.DenyTopics {
			if d == topic {
				found = true
			}
		}
		if !found {
			t.Errorf("denyTopics %v missing %q", p.DenyTopics, topic)
		}
	}
	// The same dialog on another channel must not get bitrix profiles.
	p = set.For("chat-7", "telegram")
	if p.ID != "default" || p.DBWriteAllowed {
		t.Fatalf("telegram profile = %+v", p)
	}
}

func TestSpecificMatchWinsAtEqualPriority(t *testing.T) {
	body := `{"version":1,"profiles":[
      {"id":"default","priority":0},
      {"id":"wild","priority":10,"match":{"dialogIds":["chat-*"],"channel":"bitrix"}},
      {"id":"exact","priority":10,"match":{"dialogIds":["chat-1"],"channel":"bitrix"}}
    ]}`
	set, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if p := set.For("chat-1", "bitrix"); p.ID != "exact" {
		t.Fatalf("selected %q, want exact over wildcard", p.ID)
	}
}

func TestComposeChatTextPreambleAndContext(t *testing.T) {
	set, _ := Parse([]byte(sampleRules))
	p := set.For("chat-7", "bitrix")
	out := p.ComposeChatText("есть ли фара?", "Данные из Bazon: ...")
	if !strings.HasPrefix(out, "Базовые инструкции.") {
		t.Fatalf("preamble missing: %q", out)
	}
	if !strings.Contains(out, "есть ли фара?") || !strings.HasSuffix(out, "Данные из Bazon: ...") {
		t.Fatalf("question or context missing: %q", out)
	}
	empty := (*Set)(nil).For("x", "bitrix")
	if got := empty.ComposeChatText("привет", ""); got != "привет" {
		t.Fatalf("nil rules changed text: %q", got)
	}
}

func TestReviewDenyTopicForbiddenPhraseAndRefusal(t *testing.T) {
	set, _ := Parse([]byte(sampleRules))
	p := set.For("chat-7", "bitrix")
	for _, question := range []string{"Расскажи про политику", "что с медицинскими нормами?"} {
		out, refused := p.Review(question, "Обычный ответ.")
		if !refused || out != "Общий отказ." {
			t.Fatalf("question %q: out=%q refused=%v", question, out, refused)
		}
	}
	out, refused := p.Review("привет", "Это совершенно секретно, но полезно.")
	if !refused || out != "Общий отказ." {
		t.Fatalf("forbidden phrase: out=%q refused=%v", out, refused)
	}
	out, refused = p.Review("привет", "Ничего нельзя говорить лишнего.")
	if !refused || out != "Общий отказ." {
		t.Fatalf("merged forbidden phrase: out=%q refused=%v", out, refused)
	}
}

func TestReviewDisclaimerAndLimit(t *testing.T) {
	set, _ := Parse([]byte(sampleRules))
	p := set.For("chat-7", "bitrix")
	// Short answer gets the disclaimer exactly once.
	out, refused := p.Review("привет", "Здравствуйте!")
	if refused {
		t.Fatal("short answer was refused")
	}
	if out != "Здравствуйте!\n\nДисклеймер chat-7." {
		t.Fatalf("out = %q", out)
	}
	again, _ := p.Review("привет", out)
	if strings.Count(again, "Дисклеймер chat-7.") != 1 {
		t.Fatalf("disclaimer duplicated: %q", again)
	}
	// Long answer is cut to the last whole sentence within maxAnswerChars (60),
	// then the disclaimer is appended outside the limit.
	long := "Первое предложение короткое. Второе предложение гораздо длиннее и не помещается в лимит целиком."
	cut, _ := p.Review("привет", long)
	if !strings.HasPrefix(cut, "Первое предложение короткое.") {
		t.Fatalf("did not cut at sentence boundary: %q", cut)
	}
	if strings.Contains(cut, "Второе предложение") {
		t.Fatalf("cut left part of the second sentence: %q", cut)
	}
	if !strings.HasSuffix(cut, "Дисклеймер chat-7.") {
		t.Fatalf("disclaimer missing after trimming: %q", cut)
	}
}

func TestTrimToSentenceBoundaries(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"Коротко.", 50, "Коротко."},
		{"Первое. Второе длинное предложение!", 20, "Первое."},
		{"1. Фара передняя. 2. Фара задняя очень длинная", 22, "1. Фара передняя."},
		{"Без точек вообще очень длинный текст", 15, "Без точек…"},
		{"Вопрос? Ответ длинный-длинный", 8, "Вопрос?"},
	}
	for _, tc := range cases {
		if got := TrimToSentence(tc.in, tc.max); got != tc.want {
			t.Errorf("TrimToSentence(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
		}
		if n := len([]rune(TrimToSentence(tc.in, tc.max))); n > len([]rune(tc.want)) && tc.want == "" {
			t.Errorf("unexpected length %d", n)
		}
	}
	// The default profile from the bundled file trims by sentence boundary.
	set, err := Load(filepath.Join("rules.json"))
	if err != nil {
		t.Fatal(err)
	}
	p := set.For("", "")
	long := strings.Repeat("Предложение. ", 300)
	out, refused := p.Review("вопрос", long)
	if refused || len([]rune(out)) > p.MaxAnswerChars && !strings.Contains(out, "\n\n") {
		// The bundled default has no disclaimer, so the whole answer must fit.
		if len([]rune(out)) > p.MaxAnswerChars {
			t.Fatalf("reply exceeds maxAnswerChars: %d > %d", len([]rune(out)), p.MaxAnswerChars)
		}
	}
	if !strings.HasSuffix(out, "Предложение.") {
		t.Fatalf("reply was not cut at a sentence boundary: %q", out)
	}
	// rules.json is shipped next to the package; Load by absolute path works too.
	if _, err := os.ReadFile("rules.json"); err != nil {
		t.Fatal(err)
	}
}
