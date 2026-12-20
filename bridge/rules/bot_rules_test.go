package rules

import (
	"strings"
	"testing"
)

func mustBotSet(t *testing.T, body string) *BotSet {
	t.Helper()
	set, err := ParseBot([]byte(body))
	if err != nil {
		t.Fatalf("ParseBot: %v", err)
	}
	return set
}

func hasRuleViolation(vs []Violation, id string, sev BotSeverity) bool {
	for _, v := range vs {
		if v.RuleID == id && v.Severity == sev {
			return true
		}
	}
	return false
}

func TestBundledBotRulesLoadAndAreSafeChecks(t *testing.T) {
	set, err := LoadBot("bot_rules.json")
	if err != nil {
		t.Fatalf("LoadBot(bot_rules.json): %v", err)
	}
	if got := set.Len(); got != 4 {
		t.Fatalf("bundled bot rules count = %d, want 4", got)
	}
	// Global hard checks: guarantees/exaggerations, generous max length,
	// Russian language. All bundled rules are enabled.
	all := append([]botRule{}, set.global...)
	for _, cs := range set.chats {
		all = append(all, cs.rules...)
	}
	for _, r := range all {
		if !r.enabled {
			t.Errorf("bundled rule %q must be enabled", r.id)
		}
	}
	vs, err := set.Check(BotContext{DialogID: "chat-1", Channel: "bitrix"}, "Здравствуйте! Уточните, пожалуйста, деталь и автомобиль.")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 0 {
		t.Fatalf("safe Russian reply produced violations: %v", vs)
	}
	vs, err = set.Check(BotContext{DialogID: "chat-1", Channel: "bitrix"}, "Эта деталь 100% подходит и гарантирую совместимость.")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "no-fitment-guarantees", BotSeverityHard) {
		t.Fatalf("guarantee phrase did not trigger hard rule: %v", vs)
	}
	vs, err = set.Check(BotContext{DialogID: "chat-1", Channel: "bitrix"}, "This answer is in English only.")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "answer-language-ru", BotSeverityHard) {
		t.Fatalf("English reply did not trigger language rule: %v", vs)
	}
	// The Avito off-platform payment/contact rule applies to the avito channel
	// only and is hard.
	avitoDraft := "Оплатите переводом на карту, напишите в WhatsApp для связи."
	vs, err = set.Check(BotContext{DialogID: "chat-1", Channel: "avito"}, avitoDraft)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "avito-no-offplatform-payment-contact", BotSeverityHard) {
		t.Fatalf("avito rule did not trigger: %v", vs)
	}
	vs, err = set.Check(BotContext{DialogID: "chat-1", Channel: "bitrix"}, avitoDraft)
	if err != nil {
		t.Fatal(err)
	}
	if hasRuleViolation(vs, "avito-no-offplatform-payment-contact", BotSeverityHard) {
		t.Fatalf("avito rule must not apply to bitrix channel: %v", vs)
	}
	if _, err := LoadBot("does-not-exist.json"); err == nil {
		t.Fatal("missing bot rules file must fail")
	}
	bom := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"version":1,"globalRules":[],"chatRules":[]}`)...)
	if _, err := ParseBot(bom); err != nil {
		t.Fatalf("UTF-8 BOM rules file rejected: %v", err)
	}
}

func TestBotRulesCheckTypes(t *testing.T) {
	body := `{
	  "version": 1,
	  "globalRules": [
	    {"id":"fp","enabled":true,"severity":"hard","type":"forbidden_phrases","phrases":["Нельзя говорить"],"explanation":"запрещённая фраза"},
	    {"id":"req","enabled":true,"severity":"review","type":"required_elements","elements":["Дисклеймер"],"explanation":"нужен дисклеймер"},
	    {"id":"max","enabled":true,"severity":"hard","type":"max_length","maxLength":10,"explanation":"слишком длинно"},
	    {"id":"ru","enabled":true,"severity":"hard","type":"language","language":"ru","explanation":"только русский"},
	    {"id":"kw","enabled":true,"severity":"review","type":"escalate_keywords","keywords":["оператор"],"explanation":"нужен оператор"}
	  ]
	}`
	set := mustBotSet(t, body)

	// "привет" is 6 runes, fits max_length (10) but lacks the required element;
	// the Cyrillic text is detected as Russian.
	vs, err := set.Check(BotContext{}, "привет")
	if err != nil {
		t.Fatal(err)
	}
	if hasRuleViolation(vs, "max", BotSeverityHard) {
		t.Errorf("short draft wrongly flagged max_length: %v", vs)
	}
	if !hasRuleViolation(vs, "req", BotSeverityReview) {
		t.Errorf("required_elements violation missing: %v", vs)
	}
	if hasRuleViolation(vs, "ru", BotSeverityHard) {
		t.Errorf("Russian text wrongly flagged as non-Russian: %v", vs)
	}
	// 11 characters exceed maxLength=10.
	vs, err = set.Check(BotContext{}, "Дисклеймер!")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "max", BotSeverityHard) {
		t.Errorf("max_length violation missing: %v", vs)
	}

	// forbidden phrase is case/space/ё-insensitive; keyword and language check.
	vs, err = set.Check(BotContext{}, "нельзя   ГОВОРИТЬ это Оператору")
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "fp", BotSeverityHard) {
		t.Errorf("forbidden phrase not found: %v", vs)
	}
	if !hasRuleViolation(vs, "kw", BotSeverityReview) {
		t.Errorf("escalate keyword not found: %v", vs)
	}
	if !hasRuleViolation(vs, "max", BotSeverityHard) {
		t.Errorf("max_length not reported: %v", vs)
	}
	if hasRuleViolation(vs, "ru", BotSeverityHard) {
		t.Errorf("Russian draft wrongly flagged language: %v", vs)
	}

	// Language check: Latin text violates ru; pure digits cannot be detected.
	for _, draft := range []string{"hello world", "12345"} {
		vs, err = set.Check(BotContext{}, draft)
		if err != nil {
			t.Fatal(err)
		}
		if !hasRuleViolation(vs, "ru", BotSeverityHard) {
			t.Errorf("draft %q must violate language ru: %v", draft, vs)
		}
	}

	// A compliant draft has no violations.
	vs, err = set.Check(BotContext{}, "Дисклеймер")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 0 {
		t.Fatalf("compliant draft produced violations: %v", vs)
	}

	// English rule accepts Latin only.
	en := mustBotSet(t, `{"version":1,"globalRules":[
		{"id":"en","enabled":true,"severity":"hard","type":"language","language":"en","explanation":"english only"}
	]}`)
	if vs, err := en.Check(BotContext{}, "hello"); err != nil || len(vs) != 0 {
		t.Fatalf("English draft: vs=%v err=%v", vs, err)
	}
	if vs, err := en.Check(BotContext{}, "привет"); err != nil || !hasRuleViolation(vs, "en", BotSeverityHard) {
		t.Fatalf("Russian draft must violate en: vs=%v err=%v", vs, err)
	}
}

func TestBotRulesDisabledAndDetails(t *testing.T) {
	set := mustBotSet(t, `{"version":1,"globalRules":[
		{"id":"off","enabled":false,"severity":"hard","type":"forbidden_phrases","phrases":["запрет"],"explanation":"не работает"},
		{"id":"on","enabled":true,"severity":"hard","type":"forbidden_phrases","phrases":["запрет"],"explanation":"работает"}
	]}`)
	vs, err := set.Check(BotContext{}, "тут запрет")
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 1 || vs[0].RuleID != "on" || vs[0].Explanation != "работает" {
		t.Fatalf("violations = %+v", vs)
	}
	if !strings.Contains(vs[0].Detail, "запрет") || !strings.Contains(vs[0].String(), "on") {
		t.Fatalf("violation detail = %+v", vs[0])
	}
}

func TestBotRulesPerChatMatching(t *testing.T) {
	body := `{
	  "version": 1,
	  "chatRules": [
	    {"id":"by-dialog","match":{"dialogIds":["chat-1"]},"rules":[
	      {"id":"r-dialog","enabled":true,"severity":"hard","type":"escalate_keywords","keywords":["dialogkw"],"explanation":"dialog"}
	    ]},
	    {"id":"by-channel","match":{"channel":"telegram"},"rules":[
	      {"id":"r-channel","enabled":true,"severity":"hard","type":"escalate_keywords","keywords":["channelkw"],"explanation":"channel"}
	    ]},
	    {"id":"by-label","match":{"labels":["vip"]},"rules":[
	      {"id":"r-label","enabled":true,"severity":"hard","type":"escalate_keywords","keywords":["labelkw"],"explanation":"label"}
	    ]},
	    {"id":"all-criteria","match":{"dialogIds":["chat-2"],"channel":"bitrix","labels":["vip"]},"rules":[
	      {"id":"r-all","enabled":true,"severity":"hard","type":"escalate_keywords","keywords":["allkw"],"explanation":"all"}
	    ]}
	  ]
	}`
	set := mustBotSet(t, body)
	const draft = "dialogkw channelkw labelkw allkw"

	// Only dialog matches: dialog rule fires, others do not.
	vs, err := set.Check(BotContext{DialogID: "chat-1", Channel: "bitrix"}, draft)
	if err != nil {
		t.Fatal(err)
	}
	if !hasRuleViolation(vs, "r-dialog", BotSeverityHard) {
		t.Errorf("dialog match missing: %v", vs)
	}
	for _, id := range []string{"r-channel", "r-label", "r-all"} {
		if hasRuleViolation(vs, id, BotSeverityHard) {
			t.Errorf("rule %s fired without its match: %v", id, vs)
		}
	}

	// Channel wildcard dialog matches by channel.
	vs, _ = set.Check(BotContext{DialogID: "other", Channel: "telegram"}, draft)
	if !hasRuleViolation(vs, "r-channel", BotSeverityHard) || hasRuleViolation(vs, "r-dialog", BotSeverityHard) {
		t.Errorf("channel match wrong: %v", vs)
	}

	// Label match is case/space/ё-insensitive.
	vs, _ = set.Check(BotContext{DialogID: "other", Channel: "bitrix", Labels: []string{"  VIP "}}, draft)
	if !hasRuleViolation(vs, "r-label", BotSeverityHard) {
		t.Errorf("label match missing: %v", vs)
	}

	// All criteria block requires all three; missing one disables it.
	vs, _ = set.Check(BotContext{DialogID: "chat-2", Channel: "bitrix", Labels: []string{"vip"}}, draft)
	if !hasRuleViolation(vs, "r-all", BotSeverityHard) {
		t.Errorf("all-criteria rule did not fire: %v", vs)
	}
	vs, _ = set.Check(BotContext{DialogID: "chat-2", Channel: "bitrix"}, draft)
	if hasRuleViolation(vs, "r-all", BotSeverityHard) {
		t.Errorf("all-criteria rule fired without label: %v", vs)
	}

	// Glob dialog pattern.
	glob := mustBotSet(t, `{"version":1,"chatRules":[
		{"id":"glob","match":{"dialogIds":["chat-*"]},"rules":[
			{"id":"r-glob","enabled":true,"severity":"hard","type":"max_length","maxLength":3,"explanation":"limit"}
		]}
	]}`)
	vs, _ = glob.Check(BotContext{DialogID: "chat-99"}, "длинный текст")
	if !hasRuleViolation(vs, "r-glob", BotSeverityHard) {
		t.Errorf("glob dialog match failed: %v", vs)
	}
	if vs, _ = glob.Check(BotContext{DialogID: "other"}, "длинный текст"); len(vs) != 0 {
		t.Errorf("glob matched unrelated dialog: %v", vs)
	}
}

func TestBotRulesValidationRejectsInvalidFiles(t *testing.T) {
	cases := map[string]string{
		"bad version":         `{"version":2}`,
		"unknown field":       `{"version":1,"unknown":true}`,
		"trailing data":       `{"version":1} {}`,
		"missing enabled":     `{"version":1,"globalRules":[{"id":"r","severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}`,
		"empty id":            `{"version":1,"globalRules":[{"id":"","enabled":true,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}`,
		"id whitespace":       `{"version":1,"globalRules":[{"id":"a b","enabled":true,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}`,
		"bad severity":        `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"soft","type":"max_length","maxLength":10,"explanation":"e"}]}`,
		"bad type":            `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"unknown","explanation":"e"}]}`,
		"missing explanation": `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"max_length","maxLength":10}]}`,
		"empty phrases":       `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"forbidden_phrases","phrases":[],"explanation":"e"}]}`,
		"empty elements":      `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"required_elements","elements":[],"explanation":"e"}]}`,
		"empty keywords":      `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"escalate_keywords","keywords":[],"explanation":"e"}]}`,
		"zero maxLength":      `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"max_length","maxLength":0,"explanation":"e"}]}`,
		"negative maxLength":  `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"max_length","maxLength":-1,"explanation":"e"}]}`,
		"bad language":        `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"language","language":"de","explanation":"e"}]}`,
		"wrong param":         `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"forbidden_phrases","phrases":["x"],"maxLength":10,"explanation":"e"}]}`,
		"unknown rule field":  `{"version":1,"globalRules":[{"id":"r","enabled":true,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e","extra":1}]}`,
		"duplicate id":        `{"version":1,"globalRules":[{"id":"r","enabled":false,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}],"chatRules":[{"match":{"dialogIds":["d"]},"rules":[{"id":"r","enabled":false,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}]}`,
		"empty chat match":    `{"version":1,"chatRules":[{"rules":[{"id":"r","enabled":false,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}]}`,
		"empty chat rules":    `{"version":1,"chatRules":[{"match":{"dialogIds":["d"]},"rules":[]}]}`,
		"bad glob":            `{"version":1,"chatRules":[{"match":{"dialogIds":[""]},"rules":[{"id":"r","enabled":false,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}]}]}`,
	}
	for name, body := range cases {
		if _, err := ParseBot([]byte(body)); err == nil {
			t.Errorf("%s: ParseBot accepted invalid rules", name)
		}
	}
}

func TestBotRulesFailClosedOnCheckErrors(t *testing.T) {
	var nilSet *BotSet
	if _, err := nilSet.Check(BotContext{}, "text"); err == nil {
		t.Fatal("nil BotSet must fail closed")
	}
	set := mustBotSet(t, `{"version":1,"globalRules":[
		{"id":"r","enabled":true,"severity":"hard","type":"max_length","maxLength":10,"explanation":"e"}
	]}`)
	if _, err := set.Check(BotContext{}, string([]byte{0xff, 0xfe})); err == nil {
		t.Fatal("invalid UTF-8 draft must fail closed")
	}
}
