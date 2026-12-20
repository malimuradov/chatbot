package bazon

import (
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var endpointLineRe = regexp.MustCompile(`^/(batch|(?:get|set|income|sale|add|is)[A-Za-z]+)$`)

func TestBotAPIDocMatchesPolicyAndBazonDocs(t *testing.T) {
	botAPIRaw, err := os.ReadFile("BOT_API.md")
	if err != nil {
		t.Fatalf("read BOT_API.md: %v", err)
	}
	docsRaw, err := os.ReadFile("../bazon.txt")
	if err != nil {
		t.Fatalf("read ../bazon.txt: %v", err)
	}
	botAPI := string(botAPIRaw)
	bazonDocs := string(docsRaw)

	// Documented endpoints and sections from bazon.txt (Swagger export).
	sectionHeadings := map[string]struct{}{
		"Справочники":       {},
		"Товары":            {},
		"Контрагенты":       {},
		"Документы":         {},
		"Платежи":           {},
		"Чеки":              {},
		"Служебные":         {},
		"Аналитика и аудит": {},
		"Сделки (операции)": {},
	}
	type docEndpoint struct {
		Verb    string
		Section string
	}
	docs := make(map[string]docEndpoint)
	var docSection string
	docLines := strings.Split(bazonDocs, "\n")
	for i, raw := range docLines {
		line := strings.TrimSpace(raw)
		if _, ok := sectionHeadings[line]; ok {
			// Skip a heading-like endpoint summary right after /method.
			if i > 0 && strings.HasPrefix(strings.TrimSpace(docLines[i-1]), "/") {
				continue
			}
			docSection = line
			continue
		}
		if m := endpointLineRe.FindStringSubmatch(line); m != nil {
			verb := ""
			if i > 0 {
				prev := strings.TrimSpace(docLines[i-1])
				if prev == "GET" || prev == "POST" {
					verb = prev
				}
			}
			if verb == "" {
				t.Fatalf("bazon.txt L%d: /%s has no GET/POST verb", i+1, m[1])
			}
			if _, dup := docs[m[1]]; dup {
				t.Fatalf("bazon.txt L%d: duplicate endpoint /%s", i+1, m[1])
			}
			docs[m[1]] = docEndpoint{Verb: verb, Section: docSection}
		}
	}

	// Endpoint headings in BOT_API.md: "### GET /method".
	headingRe := regexp.MustCompile(`^###\s+(GET|POST)\s+/([A-Za-z0-9]+)\s*$`)
	type botEndpoint struct {
		Verb    string
		Section string
	}
	bot := make(map[string]botEndpoint)
	var docSectionName string
	for i, raw := range strings.Split(botAPI, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "## ") && !strings.HasPrefix(line, "### ") {
			docSectionName = strings.TrimSpace(strings.TrimPrefix(line, "## "))
			continue
		}
		m := headingRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if _, dup := bot[m[2]]; dup {
			t.Fatalf("BOT_API.md L%d: duplicate endpoint /%s", i+1, m[2])
		}
		bot[m[2]] = botEndpoint{Verb: m[1], Section: docSectionName}
	}

	// Every policy method must be documented exactly with its wire verb.
	expected := make(map[string]string)
	for _, m := range ReadMethods() {
		v := "GET"
		if m == "batch" {
			v = "POST"
		}
		expected[m] = v
	}
	for _, m := range append(WriteMethods(), CriticalMethods()...) {
		expected[m] = "POST"
	}
	for method, verb := range expected {
		got, ok := bot[method]
		if !ok {
			t.Errorf("BOT_API.md missing connector endpoint /%s", method)
			continue
		}
		if got.Verb != verb {
			t.Errorf("BOT_API.md /%s verb = %s, want %s", method, got.Verb, verb)
		}
		doc, ok := docs[method]
		if !ok {
			t.Errorf("bazon.txt has no /%s documented", method)
			continue
		}
		if doc.Verb != got.Verb {
			t.Errorf("bazon.txt /%s verb = %s, BOT_API.md verb = %s", method, doc.Verb, got.Verb)
		}
		if doc.Section == "" || got.Section != doc.Section {
			t.Errorf("BOT_API.md /%s section = %q, bazon.txt section = %q", method, got.Section, doc.Section)
		}
	}
	for method := range bot {
		if _, ok := expected[method]; !ok {
			t.Errorf("BOT_API.md documents /%s which is not in the connector allowlist", method)
		}
	}

	var docMethods []string
	for m := range docs {
		docMethods = append(docMethods, m)
	}
	sort.Strings(docMethods)
	if len(docMethods) == 0 {
		t.Fatal("parsed no endpoints from bazon.txt")
	}

	// Photo fields and the explicitly absent host must stay documented.
	for _, want := range []string{
		"Authorization: Bearer <AT>",
		"pictures_urls",
		"pictures_thumbs_urls",
		"video_url",
		"в документации не описано",
		"https://triaparts.baz-on.ru/external-api/v2",
	} {
		if !strings.Contains(botAPI, want) {
			t.Errorf("BOT_API.md missing %q", want)
		}
	}
}
