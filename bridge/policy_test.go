package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestAvitoLinkPolicyRejectsOffPlatformLinksAndAcceptsAvito(t *testing.T) {
	allowed := []string{
		"Цена 68 900 ₽. Доставка по правилам Авито.",
		"Original: 81150-33A70; Delivery: today",
		"Цена 2.0 тыс. руб.",
		"Ссылка: https://www.avito.ru/moskva/zapchasti_i_aksessuary/fara_123",
		"Ссылка: http://avito.ru/123",
		"Ссылка: https://m.avito.ru/123?from=chat#top",
		"Объявление: https://avito.ru/123.",
		"Сайт: www.avito.ru/123",
		"Просто avito.ru",
	}
	for _, text := range allowed {
		got, blocked := enforceChannelPolicy(channelAvito, text)
		if blocked || got != text {
			t.Errorf("avito text %q blocked=%v got=%q, want allowed unchanged", text, blocked, got)
		}
	}

	blocked := []string{
		"Ссылка: https://evil.example/item",
		"Ссылка: http://www.example.com/item",
		"Ссылка: https://avito.ru.evil.example/item",
		"Ссылка: https://evilavito.ru/item",
		"Ссылка: https://avito.ru@evil.example/item",
		"Ссылка: https://user:pass@avito.ru/item",
		"Ссылка: ftp://avito.ru/item",
		"Почта: mailto:support@avito.ru",
		"Мессенджер: tg://resolve?domain=shop",
		"Напишите: whatsapp:+79990000000",
		"Телефон: tel:+79990000000",
		"Скрипт: javascript:alert(1)",
		"Сайт: www.example.com/item",
		"Домен: example.ru",
		"Почта: support@example.com",
		"Файл: file:///C:/secret.txt",
		"Маркдаун: [ссылка](https://evil.example/item)",
	}
	for _, text := range blocked {
		got, wasBlocked := enforceChannelPolicy(channelAvito, text)
		if !wasBlocked {
			t.Errorf("avito text %q was not blocked", text)
			continue
		}
		if got != avitoPolicyRefusal {
			t.Errorf("avito text %q replacement = %q, want policy refusal", text, got)
		}
		if strings.Contains(got, "evil") || strings.Contains(got, "example") {
			t.Errorf("refusal leaks blocked text: %q", got)
		}
	}
}

func TestAvitoLinkPolicyOnlyAppliesToAvitoChannel(t *testing.T) {
	text := "Наш сайт: https://example.com/item и почта support@example.com"
	got, blocked := enforceChannelPolicy(channelBitrix, text)
	if blocked || got != text {
		t.Fatalf("bitrix text blocked=%v got=%q, want unchanged", blocked, got)
	}
	got, blocked = enforceChannelPolicy("", text)
	if blocked || got != text {
		t.Fatalf("empty channel blocked=%v got=%q, want unchanged", blocked, got)
	}
}

func TestValidAvitoLinkAndHost(t *testing.T) {
	valid := []string{
		"https://avito.ru",
		"http://avito.ru/",
		"https://www.avito.ru/moskva/items/123",
		"https://m.avito.ru/123?a=b",
		"  https://avito.ru/123  ",
	}
	for _, raw := range valid {
		if !validAvitoLink(raw) {
			t.Errorf("validAvitoLink(%q) = false, want true", raw)
		}
	}
	invalid := []string{
		"",
		"avito.ru/123",
		"ftp://avito.ru/123",
		"https://avito.ru.evil.example/123",
		"https://evilavito.ru/123",
		"https://avito.ru@evil.example/123",
		"https://user:pass@avito.ru/123",
		"https://avito.ru/123 with spaces",
		"https://avito.ru/\"123\"",
	}
	for _, raw := range invalid {
		if validAvitoLink(raw) {
			t.Errorf("validAvitoLink(%q) = true, want false", raw)
		}
	}
	for _, host := range []string{"avito.ru", "www.avito.ru", "M.AVITO.RU.", "m.avito.ru"} {
		if !isAvitoHost(host) {
			t.Errorf("isAvitoHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "avito.ru.evil.example", "evilavito.ru", "avito.ru.example", "example.ru"} {
		if isAvitoHost(host) {
			t.Errorf("isAvitoHost(%q) = true, want false", host)
		}
	}
}

func TestChannelAnswerDropsPhotosWhenBlocked(t *testing.T) {
	b := &Bridge{}
	photos := []string{"https://cdn.example/part.jpg"}

	blocked := b.channelAnswer("avito-1", channelAvito, "bazon", "Подробнее: https://evil.example/part", nil, photos)
	if blocked.Text != avitoPolicyRefusal {
		t.Fatalf("blocked text = %q", blocked.Text)
	}
	if len(blocked.Photos) != 0 {
		t.Fatalf("blocked answer kept photos: %v", blocked.Photos)
	}

	kept := b.channelAnswer("avito-1", channelAvito, "bazon", "Фото прикрепляю. https://avito.ru/123", nil, photos)
	if kept.Text != "Фото прикрепляю. https://avito.ru/123" {
		t.Fatalf("kept text = %q", kept.Text)
	}
	if len(kept.Photos) != 1 || kept.Photos[0] != photos[0] {
		t.Fatalf("kept photos = %v", kept.Photos)
	}
	kept.Photos[0] = "mutated"
	if photos[0] != "https://cdn.example/part.jpg" {
		t.Fatal("channelAnswer aliased the caller's photo slice")
	}

	bitrix := b.channelAnswer("chat-1", channelBitrix, "bazon", "Ссылка: https://example.com/part", nil, photos)
	if bitrix.Text != "Ссылка: https://example.com/part" || len(bitrix.Photos) != 1 {
		t.Fatalf("bitrix answer = %+v", bitrix)
	}
}

func TestDialogChannelRouting(t *testing.T) {
	b := &Bridge{AvitoDialogs: []string{"avito-exact", "avito-*"}}
	cases := map[string]string{
		"avito-exact":  channelAvito,
		"avito-123":    channelAvito,
		"avito-":       channelAvito,
		"avito":        channelBitrix,
		"chat-avito-1": channelBitrix,
		"":             channelBitrix,
	}
	for dialogID, want := range cases {
		if got := b.dialogChannel(dialogID); got != want {
			t.Errorf("dialogChannel(%q) = %q, want %q", dialogID, got, want)
		}
	}
	// "*" matches every dialog only as the complete pattern.
	all := &Bridge{AvitoDialogs: []string{"*"}}
	if got := all.dialogChannel("any-dialog"); got != channelAvito {
		t.Errorf("wildcard dialogChannel = %q, want avito", got)
	}
}

func TestParseDialogPatterns(t *testing.T) {
	got, err := parseDialogPatterns("avito-1, avito-*  avito-1\nchat*")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"avito-1", "avito-*", "chat*"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("patterns = %v, want %v", got, want)
	}
	if empty, err := parseDialogPatterns("  , \t\n"); err != nil || len(empty) != 0 {
		t.Fatalf("empty patterns = %v err=%v", empty, err)
	}
	for _, bad := range []string{"*avito", "avito-*x", "a*b", "**", "bad***", strings.Repeat("a", 101)} {
		if _, err := parseDialogPatterns(bad); err == nil {
			t.Errorf("parseDialogPatterns(%q) accepted invalid pattern", bad)
		}
	}
}

func TestAvitoPolicyAppliedInAnswerPathAndChatChannel(t *testing.T) {
	// The direct answer path selects the avito profile, passes channel=avito
	// to the chatbot, and then blocks a non-Avito link from its reply.
	profileSet := mustRules(t, `{"version":1,"profiles":[
		{"id":"default","instructions":"DEFAULT"},
		{"id":"avito-parts","priority":20,"match":{"dialogIds":[],"channel":"avito"},"instructions":"AVITO-ONLY"}
	]}`)
	chat := &fakeChatAPI{replies: []ChatReply{
		{Text: "Ссылка: https://evil.example/item"},
		{Text: "Ссылка: https://avito.ru/123"},
	}}
	bot := &fakeBotAPI{}
	b := &Bridge{
		BotID: 42, API: bot, Chat: chat, BotRules: testEmptyBotRules,
		Rules: profileSet, AvitoDialogs: []string{"avito-*"}, Seen: newDeduper(time.Hour, 10),
	}
	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 1001, "avito-1", "привет", false)); err != nil {
		t.Fatal(err)
	}
	if len(bot.sent) != 1 || bot.sent[0].text != avitoPolicyRefusal {
		t.Fatalf("first avito reply sent = %+v, want policy refusal", bot.sent)
	}
	// fakeChatAPI does not implement ChannelChatAPI; the prompt still carries
	// the avito profile instructions.
	if len(chat.texts) != 1 || !strings.Contains(chat.texts[0], "AVITO-ONLY") {
		t.Fatalf("avito profile instructions not used: %v", chat.texts)
	}
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 1002, "avito-1", "ещё", false)); err != nil {
		t.Fatal(err)
	}
	if len(bot.sent) != 2 || !strings.Contains(bot.sent[1].text, "https://avito.ru/123") {
		t.Fatalf("second avito reply sent = %+v, want avito link allowed", bot.sent)
	}
}
