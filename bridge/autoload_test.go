package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"chatbot/bazon"
)

type syncAdmin struct {
	mu     sync.Mutex
	alerts []AdminAlert
}

func (s *syncAdmin) Notify(_ context.Context, alert AdminAlert) error {
	s.mu.Lock()
	s.alerts = append(s.alerts, alert)
	s.mu.Unlock()
	return nil
}

func (s *syncAdmin) snapshot() []AdminAlert {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]AdminAlert(nil), s.alerts...)
}

type fakeBridgeAdResolver struct {
	productID int
	found     bool
	err       error
	calls     []string
}

func (f *fakeBridgeAdResolver) ResolveProductID(_ context.Context, autoloadID string) (int, bool, error) {
	f.calls = append(f.calls, autoloadID)
	return f.productID, f.found, f.err
}

func TestExtractAutoloadID(t *testing.T) {
	cases := []struct {
		name string
		desc string
		want string
	}{
		{"real numeric label", "ID товара из Автозагрузки: 517112973", "517112973"},
		{"in surrounding text", "Объявление Авито\nID товара из Автозагрузки: 475081238\nЦена: 1000", "475081238"},
		{"case and whitespace", "id   товара\tиз\nавтозагрузки : \n 521019233", "521019233"},
		{"trailing punctuation", "ID товара из Автозагрузки: 42.", "42"},
		{"same value twice", "ID товара из Автозагрузки: 111; ID товара из Автозагрузки: 111", "111"},
		{"alphanumeric bz ignored", "ID товара из Автозагрузки: bz2085", ""},
		{"alphanumeric with digits ignored", "ID товара из Автозагрузки: bz517112973", ""},
		{"digits followed by letter ignored", "ID товара из Автозагрузки: 123abc", ""},
		{"empty value", "ID товара из Автозагрузки: ", ""},
		{"missing label", "Объявление без номера автозагрузки", ""},
		{"conflicting duplicates ambiguous", "ID товара из Автозагрузки: 111\nID товара из Автозагрузки: 222", ""},
		{"label inside longer text without colon", "ID товара из Автозагрузки 123", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractAutoloadID(tc.desc); got != tc.want {
				t.Fatalf("extractAutoloadID(%q) = %q, want %q", tc.desc, got, tc.want)
			}
		})
	}
}

func TestExtractRawChatContextAutoloadID(t *testing.T) {
	masker := NewMasker("secret-token-value")
	ev := newTestEvent(7, 42, 1, 77, "chat-ad", "Есть фара?", false)
	ev.RawData = json.RawMessage(`{
		"chat": {
			"name": "Фара BMW X4",
			"description": "Объявление Avito, телефон +7 999 123-45-67\nID товара из Автозагрузки: 517112973",
			"entityType": "AVITO_ITEM"
		}
	}`)
	ctx := extractRequestContextFor(ev, masker, channelBitrix)
	if got, _ := ctx["autoload_id"].(string); got != "517112973" {
		t.Fatalf("autoload_id = %q, want 517112973 (context=%v)", got, ctx)
	}
	if desc, _ := ctx["chat_description"].(string); !strings.Contains(desc, "ID товара из Автозагрузки: 517112973") || strings.Contains(desc, "123-45-67") {
		t.Fatalf("chat_description not masked or missing label: %q", desc)
	}
	norm := normalizedEventForLog(ev, masker)
	if got, _ := norm["autoload_id"].(string); got != "517112973" {
		t.Fatalf("normalized event autoload_id = %q", got)
	}

	// Non-numeric bz... values are not extracted and do not invent a field.
	ev.RawData = json.RawMessage(`{"chat":{"description":"ID товара из Автозагрузки: bz2085"}}`)
	ctx = extractRequestContextFor(ev, nil, channelBitrix)
	if _, ok := ctx["autoload_id"]; ok {
		t.Fatalf("bz value extracted as autoload_id: %v", ctx["autoload_id"])
	}
	ev.RawData = json.RawMessage(`{"chat":{"name":"no description"}}`)
	ctx = extractRequestContextFor(ev, nil, channelBitrix)
	if _, ok := ctx["autoload_id"]; ok {
		t.Fatalf("autoload_id invented without label: %v", ctx["autoload_id"])
	}
}

func TestFormatAdminCombinedShowsAutoloadID(t *testing.T) {
	b := &Bridge{AdminTestMode: true, AdminDialogID: "chat9001"}
	ev := newTestEvent(1, 42, 7, 900, "chat-ad", "Есть фара?", false)
	ev.RawData = json.RawMessage(`{"chat":{"description":"ID товара из Автозагрузки: 517112973"}}`)
	ctx := extractRequestContextFor(ev, nil, channelBitrix)
	b.rememberAdminIncoming("chat-ad", "7", "Есть фара?", ctx)
	out := b.formatAdminCombined("chat-ad", "Ответ.", adminSendMeta{})
	for _, want := range []string{
		"ID товара из Автозагрузки: 517112973",
		"Описание чата: ID товара из Автозагрузки: 517112973",
		"Вопрос клиента:\nЕсть фара?",
		"Ответ бота:\nОтвет.",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("combined admin message missing %q:\n%s", want, out)
		}
	}
}

func TestBridgeAutoloadNoneHandsOffToAdminWithoutDraft(t *testing.T) {
	mock := newBazonMock(t, func(w http.ResponseWriter, _ map[string]any) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	client := newBridgeBazonClient(t, mock.srv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{}
	b := newTestBridge(bot, chat)
	b.Bazon = bazon.NewService(client, nil)
	admin := &syncAdmin{}
	b.Admin = admin

	ev := newTestEvent(1, 42, 7, 900, "chat-ad", "Есть фара?", false)
	ev.RawData = json.RawMessage(`{"chat":{"description":"ID товара из Автозагрузки: 517112973"}}`)
	if err := b.Handle(context.Background(), ev); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(bot.sent) != 0 || len(chat.texts) != 0 {
		t.Fatalf("unresolved autoload produced a client reply: sent=%+v chat=%+v", bot.sent, chat.texts)
	}
	alerts := admin.snapshot()
	if len(alerts) != 1 {
		t.Fatalf("admin alerts = %d, want 1: %+v", len(alerts), alerts)
	}
	alert := alerts[0]
	if alert.Kind != "needs_admin" || alert.DialogID != "chat-ad" || alert.Question != "Есть фара?" ||
		alert.Err != bazon.AdminReasonAutoloadUndetermined || strings.TrimSpace(alert.Draft) != "" {
		t.Fatalf("admin alert = %+v", alert)
	}
	text := formatAdminAlert(alert)
	if !strings.Contains(text, "Причина: "+bazon.AdminReasonAutoloadUndetermined) || strings.Contains(text, "Черновик бота") {
		t.Fatalf("admin alert text = %q", text)
	}
	if mock.count() != 0 {
		t.Fatalf("unresolved autoload hit network: %d", mock.count())
	}
}

func TestEngineAutoloadNoneHoldsWithoutDraftAndAlertsAdmin(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay: time.Second,
		gap:   time.Second,
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "не должно вызываться"}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"
	admin := &syncAdmin{}
	h.bridge.Admin = admin
	mock := newBazonMock(t, func(w http.ResponseWriter, _ map[string]any) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	client := newBridgeBazonClient(t, mock.srv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	h.bridge.Bazon = bazon.NewService(client, nil)

	const dialogID = "chat-ad-none"
	ev := h.event(1, 777, dialogID, "Есть фара?")
	ev.RawData = json.RawMessage(`{"chat":{"description":"ID товара из Автозагрузки: 517112973"}}`)
	h.handle(ev)

	var d DialogView
	waitFor(t, "held dialog without draft and admin alert", func() bool {
		got, ok := h.dialog(dialogID)
		if !ok || got.State != StateHeld || got.Draft != nil {
			return false
		}
		if len(admin.snapshot()) != 1 {
			return false
		}
		d = got
		return true
	})
	if d.AutoloadID != "517112973" {
		t.Fatalf("session autoload_id = %q, want 517112973", d.AutoloadID)
	}
	if d.HoldReason != BlockNeedsAdmin || d.LastError != bazon.AdminReasonAutoloadUndetermined {
		t.Fatalf("held dialog reason = %q / %q", d.HoldReason, d.LastError)
	}
	alerts := admin.snapshot()
	alert := alerts[0]
	if alert.Kind != "needs_admin" || alert.Err != bazon.AdminReasonAutoloadUndetermined || strings.TrimSpace(alert.Draft) != "" ||
		alert.Question != "Есть фара?" || alert.DialogID != dialogID {
		t.Fatalf("admin alert = %+v", alert)
	}
	if !strings.Contains(formatAdminAlert(alert), "Причина: "+bazon.AdminReasonAutoloadUndetermined) {
		t.Fatalf("alert text missing reason: %q", formatAdminAlert(alert))
	}
	if len(media.Sent()) != 0 || len(media.Files()) != 0 || len(h.chat.texts) != 0 {
		t.Fatalf("unexpected send: sent=%+v files=%+v chat=%+v", media.Sent(), media.Files(), h.chat.texts)
	}
	if mock.count() != 0 {
		t.Fatalf("unresolved autoload hit network: %d", mock.count())
	}
	h.clock.Advance(5 * time.Second)
	h.tick()
	if len(media.Sent()) != 0 || len(media.Files()) != 0 {
		t.Fatalf("held dialog sent something after tick: sent=%+v files=%+v", media.Sent(), media.Files())
	}
}

func TestEngineAutoloadResolvedProductBuildsDraftWithPhotos(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{delay: time.Second, gap: time.Second})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "chat9001"
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	productJSON := fmt.Sprintf(`{"product":{"id":162326,"name":"Фара левая","price":9500,"amount":3,"reserved":1,"in_storages":"Основной","by_storages":[{"storage_id":50,"amount":2,"reserved":1}],"pictures_urls":[%q,%q],"chars":{"condition":"Б/у, оригинал"}}}`,
		photoSrv.URL+"/one.jpg", photoSrv.URL+"/two.png")
	mock := newBazonMock(t, func(w http.ResponseWriter, _ map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(productJSON))
	})
	client := newBridgeBazonClient(t, mock.srv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	svc := bazon.NewService(client, nil)
	resolver := &fakeBridgeAdResolver{productID: 162326, found: true}
	svc.SetAdResolver(resolver)
	h.bridge.Bazon = svc

	const dialogID = "chat-ad-resolved"
	ev := h.event(1, 801, dialogID, "Есть фара?")
	ev.RawData = json.RawMessage(`{"chat":{"description":"ID товара из Автозагрузки: 517112973"}}`)
	h.handle(ev)

	d := h.waitDraft(dialogID, 1, 1)
	if d.State != StateReady || d.Draft == nil || d.Draft.AutoSendBlocked {
		t.Fatalf("draft not ready: %+v", d)
	}
	if d.AutoloadID != "517112973" {
		t.Fatalf("session autoload_id = %q", d.AutoloadID)
	}
	part := d.Draft.Parts[0]
	for _, want := range []string{
		"Фара левая",
		"Цена: 9 500 ₽.",
		"В наличии: 3 шт. (свободно 2 шт.).",
		"склад #50 — свободно 1 шт.",
		"Склады: Основной.",
		"Фото прикрепляю к сообщению.",
	} {
		if !strings.Contains(part.Text, want) {
			t.Errorf("draft part missing %q:\n%s", want, part.Text)
		}
	}
	if len(part.Photos) != 2 {
		t.Fatalf("draft photos = %v, want 2 preview URLs", part.Photos)
	}
	if len(resolver.calls) != 1 || resolver.calls[0] != "517112973" {
		t.Fatalf("resolver calls = %v", resolver.calls)
	}
	if mock.count() != 1 {
		t.Fatalf("bazon calls = %d, want 1", mock.count())
	}
	last := mock.last()
	if last.Method != http.MethodGet || !strings.HasSuffix(last.Path, "/getProduct") ||
		!strings.Contains(last.Query, "id=162326") || !strings.Contains(last.Query, "with=chars") {
		t.Fatalf("bazon request = %+v, want GET /getProduct?id=162326&with=chars", last)
	}

	h.clock.Advance(2 * time.Second)
	h.tick()
	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "chat9001" {
		t.Fatalf("sent = %+v, want one combined test-mode message to admin chat9001", sent)
	}
	for _, want := range []string{
		"[ТЕСТОВЫЙ РЕЖИМ]", "Клиенту не отправлено",
		"ID товара из Автозагрузки: 517112973",
		"Диалог: " + dialogID,
		"Фара левая", "Цена: 9 500 ₽.",
	} {
		if !strings.Contains(sent[0].text, want) {
			t.Fatalf("admin combined message missing %q:\n%s", want, sent[0].text)
		}
	}
	if len(media.Files()) != 2 || hits.Load() != 2 {
		t.Fatalf("uploaded files=%d fetched=%d, want 2/2", len(media.Files()), hits.Load())
	}
	for _, f := range media.Files() {
		if f.dialogID == dialogID {
			t.Fatalf("test mode uploaded photo to client dialog %s: %+v", dialogID, f)
		}
	}
}
