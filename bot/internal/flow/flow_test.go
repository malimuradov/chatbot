package flow_test

import (
	"context"
	"testing"

	"chatbot.local/bot/internal/bundle"
	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/flow"
)

func testBundle() *bundle.Bundle {
	return &bundle.Bundle{Manifest: &bundle.Manifest{
		Languages:       []string{"en", "ru"},
		DefaultLanguage: "en",
		FlowRouting: bundle.FlowRoutingConfig{
			Enabled:   true,
			Strategy:  "hybrid",
			Threshold: 0.55,
		},
		Flows: []bundle.Flow{
			{
				ID:    "password-reset",
				Start: "q1",
				Title: map[string]string{"en": "Password reset", "ru": "Сброс пароля"},
				Triggers: bundle.FlowTrigger{
					Keywords: map[string][]string{
						"en": {"password", "reset"},
						"ru": {"пароль", "сброс"},
					},
					Phrases: map[string][]string{
						"en": {"forgot my password"},
						"ru": {"забыл пароль"},
					},
					EmbeddingQuery: map[string]string{"en": "forgot my password"},
				},
				Nodes: []bundle.FlowNode{
					{
						ID:        "q1",
						Type:      "question",
						Text:      map[string]string{"en": "Which path?", "ru": "Какой путь?"},
						FreeText:  "kb",
						AllowBack: true,
						Options: []bundle.FlowOption{
							{
								ID:    "forgot",
								Label: map[string]string{"en": "I forgot my password", "ru": "Я забыл пароль"},
								Next:  "done",
							},
							{
								ID:    "change",
								Label: map[string]string{"en": "Change password", "ru": "Сменить пароль"},
								Next:  "done",
							},
						},
					},
					{ID: "done", Type: "end", Text: map[string]string{"en": "Done.", "ru": "Готово."}},
				},
			},
			{
				ID:    "vpn",
				Start: "q1",
				Title: map[string]string{"en": "VPN", "ru": "VPN"},
				Triggers: bundle.FlowTrigger{
					Keywords: map[string][]string{"en": {"vpn", "tunnel"}},
				},
				Nodes: []bundle.FlowNode{
					{ID: "q1", Type: "question", Text: map[string]string{"en": "VPN?"}},
				},
			},
		},
	}}
}

func TestRouterKeywordAndPhrase(t *testing.T) {
	b := testBundle()
	r := flow.NewRouter(b, nil)
	if !r.Enabled() {
		t.Fatal("router disabled")
	}
	match, ok := r.Route(context.Background(), "I forgot my password", "en", nil)
	if !ok {
		t.Fatal("expected password flow")
	}
	if match.Flow.ID != "password-reset" || match.Score < 0.55 {
		t.Fatalf("match = %+v", match)
	}
	if match.Signals.Phrase != 1 {
		t.Fatalf("phrase signal = %f", match.Signals.Phrase)
	}
	if _, ok := r.Route(context.Background(), "holiday schedule", "en", nil); ok {
		t.Fatal("unrelated message routed")
	}
}

func TestRouterRussianKeywords(t *testing.T) {
	b := testBundle()
	r := flow.NewRouter(b, nil)
	match, ok := r.Route(context.Background(), "забыл пароль от аккаунта", "ru", nil)
	if !ok || match.Flow.ID != "password-reset" {
		t.Fatalf("match = %+v ok = %v", match, ok)
	}
}

func TestRouterEmbeddingLeg(t *testing.T) {
	b := testBundle()
	b.Manifest.FlowRouting.Threshold = 0.4
	b.Manifest.FlowRouting.Strategy = "embedding"
	emb := &embed.Mock{Dim: 384}
	r := flow.NewRouter(b, emb)
	vec, err := emb.Embed(context.Background(), "forgot my password")
	if err != nil {
		t.Fatal(err)
	}
	match, ok := r.Route(context.Background(), "forgot my password", "en", vec)
	if !ok {
		t.Fatalf("embedding route failed: %+v", match)
	}
	if match.Signals.Embedding < 0.99 {
		t.Fatalf("embedding signal = %f", match.Signals.Embedding)
	}
	if match.Flow.ID != "password-reset" {
		t.Fatalf("flow = %s", match.Flow.ID)
	}
}

func TestRouterDisabledAndEmpty(t *testing.T) {
	b := testBundle()
	b.Manifest.FlowRouting.Enabled = false
	if flow.NewRouter(b, nil).Enabled() {
		t.Fatal("disabled router reports enabled")
	}
	if _, ok := flow.NewRouter(b, nil).Route(context.Background(), "password", "en", nil); ok {
		t.Fatal("disabled router matched")
	}
	var nilRouter *flow.Router
	if nilRouter.Enabled() {
		t.Fatal("nil router reports enabled")
	}
	empty := &bundle.Bundle{Manifest: &bundle.Manifest{FlowRouting: bundle.FlowRoutingConfig{Enabled: true}}}
	if flow.NewRouter(empty, nil).Enabled() {
		t.Fatal("router without flows reports enabled")
	}
}

func TestMachineNodeLookup(t *testing.T) {
	m := flow.NewMachine(&testBundle().Manifest.Flows[0])
	start, ok := m.Start()
	if !ok || start.ID != "q1" {
		t.Fatalf("start = %+v", start)
	}
	if _, ok := m.Node("missing"); ok {
		t.Fatal("unknown node found")
	}
}

func TestMatchOptionByNumberIDAndLabel(t *testing.T) {
	f := testBundle().Manifest.Flows[0]
	m := flow.NewMachine(&f)
	node, _ := m.Node("q1")
	cases := []struct {
		input string
		lang  string
		want  string
	}{
		{"1", "en", "forgot"},
		{"2", "en", "change"},
		{"forgot", "en", "forgot"},
		{"I forgot my password", "en", "forgot"},
		{"Change password", "en", "change"},
		{"Я забыл пароль", "ru", "forgot"},
		{"Сменить пароль", "ru", "change"},
		{"i forgot my password please", "en", "forgot"},
	}
	for _, tc := range cases {
		opt, ok := m.MatchOption(node, tc.input, tc.lang, "en")
		if !ok || opt.ID != tc.want {
			t.Fatalf("input %q lang %s = %+v ok=%v, want %s", tc.input, tc.lang, opt, ok, tc.want)
		}
	}
	if _, ok := m.MatchOption(node, "something else entirely", "en", "en"); ok {
		t.Fatal("unrelated input matched an option")
	}
	if _, ok := m.MatchOption(node, "3", "en", "en"); ok {
		t.Fatal("out-of-range number matched")
	}
	if _, ok := m.MatchOption(node, "", "en", "en"); ok {
		t.Fatal("empty input matched")
	}
}

func TestMatchCommandLanguagesAndLabels(t *testing.T) {
	cases := []struct {
		input string
		want  flow.Command
	}{
		{"back", flow.CommandBack},
		{" Back! ", flow.CommandBack},
		{"назад", flow.CommandBack},
		{"0", flow.CommandBack},
		{"Вернуться", flow.CommandBack},
		{"restart", flow.CommandRestart},
		{"start over", flow.CommandRestart},
		{"заново", flow.CommandRestart},
		{"Начать сначала", flow.CommandRestart},
		{"menu", flow.CommandMenu},
		{"Меню", flow.CommandMenu},
		{"Главное меню", flow.CommandMenu},
		{"password", flow.CommandNone},
		{"", flow.CommandNone},
	}
	for _, tc := range cases {
		got := flow.MatchCommand(tc.input, "Вернуться", "Начать сначала", "Главное меню")
		if got != tc.want {
			t.Fatalf("input %q = %v, want %v", tc.input, got, tc.want)
		}
	}
}
