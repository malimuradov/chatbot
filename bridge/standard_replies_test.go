package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestLoadBundledStandardRepliesMatchesTypicalFAQ(t *testing.T) {
	set, err := LoadStandardReplies("rules/standard_replies.json")
	if err != nil {
		t.Fatalf("LoadStandardReplies: %v", err)
	}
	if set.Len() != 13 {
		t.Fatalf("bundled standard replies = %d, want 13", set.Len())
	}
	cases := map[string]string{
		"Здравствуйте!":                    "greeting",
		"Какая у вас доставка?":            "delivery",
		"Можно вернуть деталь?":            "returns",
		"Сколько стоит фара?":              "price",
		"Подойдет ли фара на камри?":       "compatibility",
		"Есть ли в наличии?":               "stock",
		"Как оплатить заказ?":              "payment-avito",
		"Работаете по VIN?":                "vin-search",
		"Пришлите фото детали":             "photos",
		"Можно купить оптом?":              "wholesale",
		"Какое состояние у детали?":        "condition",
		"Нужно подобрать запчасть":         "part-selection",
		"Дайте ссылку на сайт или телефон": "links-policy",
	}
	for text, wantID := range cases {
		id, reply, ok := set.Match(text)
		if !ok {
			t.Errorf("Match(%q) did not match", text)
			continue
		}
		if id != wantID {
			t.Errorf("Match(%q) id = %q, want %q", text, id, wantID)
		}
		if strings.TrimSpace(reply) == "" {
			t.Errorf("Match(%q) returned empty reply", text)
		}
	}
	// No FAQ reply may contain a non-Avito link or domain; the link policy
	// enforces this too, but bundled data is checked directly here.
	for _, text := range []string{"доставка", "оплата", "ссылка", "фото", "вин"} {
		if id, reply, ok := set.Match(text); ok {
			if out, blocked := enforceChannelPolicy(channelAvito, reply); blocked || out != reply {
				t.Errorf("standard reply %q violates Avito link policy", id)
			}
		}
	}
}

func TestParseStandardRepliesStrictAndPriority(t *testing.T) {
	valid := `{"version":1,"replies":[
		{"id":"low","enabled":true,"priority":1,"keywords":["привет"],"reply":"Низкий приоритет"},
		{"id":"high","enabled":true,"priority":5,"keywords":["привет"],"reply":"Высокий приоритет"},
		{"id":"off","enabled":false,"priority":100,"keywords":["привет"],"reply":"Выключен"}
	]}`
	set, err := ParseStandardReplies([]byte(valid))
	if err != nil {
		t.Fatalf("ParseStandardReplies: %v", err)
	}
	if got := set.Len(); got != 3 {
		t.Fatalf("Len = %d, want 3 (disabled ones are counted)", got)
	}
	id, reply, ok := set.Match("Привет!")
	if !ok || id != "high" || reply != "Высокий приоритет" {
		t.Fatalf("Match = %q %q %v, want high priority enabled reply", id, reply, ok)
	}
	// Disabled-only set never matches.
	onlyOff, err := ParseStandardReplies([]byte(`{"version":1,"replies":[{"id":"off","enabled":false,"keywords":["привет"],"reply":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := onlyOff.Match("привет"); ok {
		t.Fatal("disabled reply matched")
	}
	// Prefix matching requires at least 4 shared letters; short tokens are exact.
	if id, _, ok := onlyOff.Match("винт"); ok {
		t.Fatalf("unexpected short-token match: %q", id)
	}

	bad := map[string]string{
		"unknown field":   `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":["x"],"reply":"y","extra":1}]}`,
		"missing enabled": `{"version":1,"replies":[{"id":"a","keywords":["x"],"reply":"y"}]}`,
		"bad version":     `{"version":2,"replies":[{"id":"a","enabled":true,"keywords":["x"],"reply":"y"}]}`,
		"empty replies":   `{"version":1,"replies":[]}`,
		"duplicate id":    `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":["x"],"reply":"y"},{"id":"a","enabled":true,"keywords":["z"],"reply":"w"}]}`,
		"empty reply":     `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":["x"],"reply":"  "}]}`,
		"empty keywords":  `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":[],"reply":"y"}]}`,
		"no letters":      `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":["!!!"],"reply":"y"}]}`,
		"trailing data":   `{"version":1,"replies":[{"id":"a","enabled":true,"keywords":["x"],"reply":"y"}]} {}`,
	}
	for name, body := range bad {
		if _, err := ParseStandardReplies([]byte(body)); err == nil {
			t.Errorf("%s: invalid document accepted", name)
		}
	}
}

func TestAnswerOrderingStandardRepliesAfterDataBeforeChatbot(t *testing.T) {
	standard, err := ParseStandardReplies([]byte(`{"version":1,"replies":[
		{"id":"greet","enabled":true,"priority":10,"keywords":["здравствуйте","привет"],"reply":"Здравствуйте! Укажите деталь и автомобиль."}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	t.Run("standard reply beats chatbot", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Ответ нейросети"}}}
		b := newTestBridge(bot, chat)
		b.StandardReplies = standard
		profile := b.Rules.For("chat-1", channelBitrix)
		ans, err := b.answerWith(ctx, nil, "1", "chat-1", channelBitrix, profile, "Здравствуйте!")
		if err != nil {
			t.Fatal(err)
		}
		if ans.Source != "standard:greet" || !strings.Contains(ans.Text, "Укажите деталь") {
			t.Fatalf("answer = %+v", ans)
		}
		if len(chat.users) != 0 {
			t.Fatalf("chatbot was called for a standard reply: %v", chat.texts)
		}
	})

	t.Run("catalog stays before standard replies", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{}
		b := newTestBridge(bot, chat)
		b.StandardReplies = standard
		b.Catalog = &fakeCatalog{result: sampleCatalogResult()}
		profile := b.Rules.For("chat-1", channelBitrix)
		ans, err := b.answerWith(ctx, nil, "1", "chat-1", channelBitrix, profile, "Здравствуйте!")
		if err != nil {
			t.Fatal(err)
		}
		if ans.Source != "catalog" {
			t.Fatalf("source = %q, want catalog (catalog precedes standard replies)", ans.Source)
		}
		if len(chat.users) != 0 {
			t.Fatalf("chatbot called: %v", chat.texts)
		}
	})

	t.Run("history stays before standard replies", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{}
		b := newTestBridge(bot, chat)
		b.StandardReplies = standard
		b.Catalog = &fakeCatalog{result: CatalogResult{Reason: "no_match"}}
		learner := newTestLearner(t)
		learner.Record(Turn{
			UserID: "1", DialogID: "chat-1", Text: "Можно вернуть деталь?", Reply: "Ответ из выученной истории", Source: "chatbot", Time: time.Now(),
		})
		b.Learn = learner
		profile := b.Rules.For("chat-1", channelBitrix)
		ans, err := b.answerWith(ctx, nil, "1", "chat-1", channelBitrix, profile, "Можно вернуть деталь?")
		if err != nil {
			t.Fatal(err)
		}
		if ans.Source != "history" || !strings.Contains(ans.Text, "выученной истории") {
			t.Fatalf("answer = %+v, want history before standard replies", ans)
		}
		if len(chat.users) != 0 {
			t.Fatalf("chatbot called: %v", chat.texts)
		}
	})

	t.Run("unknown question falls through to chatbot with channel", func(t *testing.T) {
		bot := &fakeBotAPI{}
		chat := &fakeChatAPI{replies: []ChatReply{{Text: "Ответ нейросети"}}}
		b := newTestBridge(bot, chat)
		b.StandardReplies = standard
		profile := b.Rules.For("chat-1", channelBitrix)
		ans, err := b.answerWith(ctx, nil, "1", "chat-1", channelBitrix, profile, "расскажите про доставку на луну")
		if err != nil {
			t.Fatal(err)
		}
		if ans.Source != "chatbot" || ans.Text != "Ответ нейросети" {
			t.Fatalf("answer = %+v", ans)
		}
		if len(chat.texts) != 1 {
			t.Fatalf("chat calls = %d, want 1", len(chat.texts))
		}
	})
}
