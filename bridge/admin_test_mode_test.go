package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigAdminTestMode(t *testing.T) {
	setCleanConfigEnv(t)

	t.Setenv("ADMIN_TEST_MODE", "true")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig accepted ADMIN_TEST_MODE without ADMIN_DIALOG_ID")
	}

	t.Setenv("ADMIN_DIALOG_ID", "11")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig test mode: %v", err)
	}
	if !cfg.AdminTestMode || cfg.AdminDialogID != "11" {
		t.Fatalf("admin test config = %+v", cfg)
	}

	t.Setenv("ADMIN_TEST_MODE", "off")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig test mode off: %v", err)
	}
	if cfg.AdminTestMode {
		t.Fatal("ADMIN_TEST_MODE=off still enabled test mode")
	}

	t.Setenv("ADMIN_TEST_MODE", "maybe")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig accepted invalid ADMIN_TEST_MODE")
	}
}

func TestLoadConfigChatbotTimeout(t *testing.T) {
	setCleanConfigEnv(t)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if cfg.ChatbotTimeout != 150*time.Second {
		t.Fatalf("default ChatbotTimeout = %s, want 150s", cfg.ChatbotTimeout)
	}

	t.Setenv("CHATBOT_TIMEOUT_S", "240")
	cfg, err = LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig with CHATBOT_TIMEOUT_S: %v", err)
	}
	if cfg.ChatbotTimeout != 240*time.Second {
		t.Fatalf("ChatbotTimeout = %s, want 240s", cfg.ChatbotTimeout)
	}
	client, err := NewChatClientWithTimeout(cfg.ChatbotURL, cfg.ChatbotTimeout)
	if err != nil {
		t.Fatalf("NewChatClientWithTimeout: %v", err)
	}
	if client.http.Timeout != 240*time.Second {
		t.Fatalf("client timeout = %s, want 240s", client.http.Timeout)
	}

	for _, bad := range []string{"0", "-1", "4", "901", "abc"} {
		t.Setenv("CHATBOT_TIMEOUT_S", bad)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("LoadConfig accepted invalid CHATBOT_TIMEOUT_S=%q", bad)
		}
	}
}

func TestAdminTestModeFailsClosedWithoutAdminDialog(t *testing.T) {
	bot := &fakeBotAPI{}
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "answer"}}}
	b := newTestBridge(bot, chat)
	b.AdminTestMode = true

	if err := b.send(context.Background(), "chat-client", "answer"); err == nil {
		t.Fatal("send succeeded without ADMIN_DIALOG_ID in test mode")
	}
	if len(bot.sent) != 0 {
		t.Fatalf("test mode sent to client: %+v", bot.sent)
	}
}

func TestAdminTestModeForwardsIncomingAndReplyOnlyToAdmin(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay: time.Second,
		gap:   time.Second,
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "Фара в наличии."}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"

	const dialogID = "chat-client"
	h.handle(h.event(1, 501, dialogID, "Есть фара?"))

	if sent := media.Sent(); len(sent) != 0 {
		t.Fatalf("sent after incoming = %+v, want nothing until the combined reply", sent)
	}

	d := h.waitDraft(dialogID, 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("draft not ready: %+v", d)
	}

	h.clock.Advance(2 * time.Second)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent after reply = %+v, want one combined admin message", sent)
	}
	msg := sent[0]
	if msg.dialogID != "11" {
		t.Fatalf("combined admin message dialog = %q, want 11", msg.dialogID)
	}
	for _, want := range []string{
		"ТЕСТОВЫЙ РЕЖИМ", "Клиенту не отправлено", "Диалог: " + dialogID,
		"Вопрос клиента:", "Есть фара?",
		"Ответ бота:", "Фара в наличии.",
	} {
		if !strings.Contains(msg.text, want) {
			t.Fatalf("combined admin message missing %q:\n%s", want, msg.text)
		}
	}
	if strings.Contains(msg.text, "Копия входящего сообщения") {
		t.Fatalf("combined admin message still contains the separate incoming copy:\n%s", msg.text)
	}
	if msg.dialogID == dialogID {
		t.Fatalf("test mode sent to client dialog: %+v", msg)
	}
}

func TestAdminTestModeCombinedMessageIncludesListingContext(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay: time.Second,
		gap:   time.Second,
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "Фара на BMW X4 есть в наличии."}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"

	const dialogID = "chat-client"
	ev := h.event(1, 777, dialogID, "Есть фара на BMW X4?")
	ev.Data.Chat.Name = "Илья - Фара LED BMW X4 G02 - Центр продаж БУ запчастей (AVITO)"
	ev.Data.Chat.Type = "lines"
	ev.Data.User.Name = "Илья"
	ev.Data.Language = "ru"
	ev.RawData = json.RawMessage(`{
		"chat": {
			"name": "Илья - Фара LED BMW X4 G02 - Центр продаж БУ запчастей (AVITO)",
			"type": "lines",
			"description": "Объявление Avito, телефон +7 999 123-45-67",
			"entityType": "AVITO_ITEM",
			"entityId": 987654,
			"entityLink": {"id": 987654, "type": "AVITO_ITEM", "url": "https://www.avito.ru/item/987654"},
			"entityData1": "BMW X4 G02",
			"entityData2": "Фара LED",
			"entityData3": "артикул 63117419633"
		}
	}`)
	h.handle(ev)

	d := h.waitDraft(dialogID, 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("draft not ready: %+v", d)
	}
	h.clock.Advance(2 * time.Second)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "11" {
		t.Fatalf("sent = %+v, want one message in admin dialog 11", sent)
	}
	msg := sent[0].text
	for _, want := range []string{
		"Диалог: " + dialogID,
		"Пользователь: Илья (id 1)",
		"Канал: bitrix",
		"Чат/объявление: Илья - Фара LED BMW X4 G02 - Центр продаж БУ запчастей (AVITO)",
		"Тип чата: lines",
		"Описание чата: Объявление Avito, телефон ***67",
		"Сущность чата: type=AVITO_ITEM id=987654",
		"Ссылка сущности: type=AVITO_ITEM id=987654 https://www.avito.ru/item/987654",
		"Данные объявления: BMW X4 G02 | Фара LED | артикул ***33",
		"Источник ответа: chatbot",
		"Вопрос клиента:\nЕсть фара на BMW X4?",
		"Ответ бота:\nФара на BMW X4 есть в наличии.",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("combined admin message missing %q:\n%s", want, msg)
		}
	}
}

func TestAdminTestModeGroupChatCombinedNotificationAndDirectReply(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay: time.Second,
		gap:   time.Second,
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "Фара в наличии."}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "chat9001"

	const clientDialog = "chat-client"
	h.handle(h.event(1, 701, clientDialog, "Есть фара на BMW X4?"))
	d := h.waitDraft(clientDialog, 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("draft not ready: %+v", d)
	}
	h.clock.Advance(2 * time.Second)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "chat9001" {
		t.Fatalf("sent = %+v, want one combined message to admin group chat9001", sent)
	}
	for _, want := range []string{
		"ТЕСТОВЫЙ РЕЖИМ", "Клиенту не отправлено", "Диалог: " + clientDialog,
		"Вопрос клиента:\nЕсть фара на BMW X4?",
		"Ответ бота:\nФара в наличии.",
	} {
		if !strings.Contains(sent[0].text, want) {
			t.Fatalf("group combined message missing %q:\n%s", want, sent[0].text)
		}
	}

	// A message written in the admin group is answered directly in that group
	// without the test-mode wrapper.
	h.handle(h.event(2, 702, "chat9001", "Проверка связи"))
	d = h.waitDraft("chat9001", 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("admin group draft not ready: %+v", d)
	}
	h.clock.Advance(2 * time.Second)
	h.tick()
	sent = media.Sent()
	if len(sent) != 2 {
		t.Fatalf("sent after admin group request = %+v, want 2 total", sent)
	}
	reply := sent[1]
	if reply.dialogID != "chat9001" || reply.text != "Фара в наличии." {
		t.Fatalf("admin group reply = %+v, want direct plain reply in chat9001", reply)
	}
	if strings.Contains(reply.text, "ТЕСТОВЫЙ РЕЖИМ") || strings.Contains(reply.text, "Диалог:") {
		t.Fatalf("admin group reply has test-mode wrapper: %q", reply.text)
	}
}

func TestAdminTestModeGroupChatPhotosTargetGroup(t *testing.T) {
	photoSrv, _ := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "chat9001"
	journal, err := NewPhotoJournal(h.dir)
	if err != nil {
		t.Fatalf("NewPhotoJournal: %v", err)
	}
	h.bridge.PhotoJournal = journal

	const dialogID = "chat-client"
	urls := []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"}
	h.seedReadyDraft(dialogID, "user-7", urls)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "chat9001" {
		t.Fatalf("text not redirected to admin group: %+v", sent)
	}
	files := media.Files()
	if len(files) != 2 {
		t.Fatalf("uploaded files = %d, want 2", len(files))
	}
	for i, f := range files {
		if f.dialogID != "chat9001" {
			t.Fatalf("file %d dialog = %q, want admin group chat9001", i+1, f.dialogID)
		}
		if !strings.Contains(f.caption, dialogID) || !strings.Contains(f.caption, "Тестовый режим") {
			t.Fatalf("file %d caption = %q", i+1, f.caption)
		}
	}
	if !journal.HasURL(dialogID, normalizedPhotoURL(urls[0])) || !journal.HasURL(dialogID, normalizedPhotoURL(urls[1])) {
		t.Fatal("photo journal was not recorded under the client dialog")
	}
}

func TestAdminTestModeFailedCheckAlertGoesToGroupChat(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay:    time.Second,
		gap:      time.Second,
		botRules: mustBotRules(t, hardRuleBody),
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "Это запрещено отправлять клиенту."}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "chat9001"
	h.bridge.Admin = &LogAdminNotifier{
		Log: h.bridge.Log, API: media, BotID: h.bridge.BotID, DialogID: "chat9001",
	}

	const clientDialog = "chat-client"
	h.handle(h.event(1, 801, clientDialog, "Есть ли фара на BMW X4?"))

	waitFor(t, "failed-check admin alert in group chat", func() bool {
		return len(media.Sent()) >= 1
	})
	sent := media.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent = %+v, want exactly one failed-check alert", sent)
	}
	msg := sent[0]
	if msg.dialogID != "chat9001" {
		t.Fatalf("alert dialog = %q, want admin group chat9001", msg.dialogID)
	}
	for _, want := range []string{
		"Черновик заблокирован", "Диалог: " + clientDialog,
		"Вопрос клиента:\nЕсть ли фара на BMW X4?",
		"Черновик бота (не отправлен клиенту):\nЭто запрещено отправлять клиенту.",
		"[hard] r-forbidden", "forbidden_phrases",
		"Нельзя использовать запрещённую фразу",
	} {
		if !strings.Contains(msg.text, want) {
			t.Fatalf("group failed-check alert missing %q:\n%s", want, msg.text)
		}
	}
	for _, m := range sent {
		if m.dialogID == clientDialog {
			t.Fatalf("test mode sent failed draft to client dialog: %+v", m)
		}
	}
}

func TestAdminTestModeAdminDialogRequestAnsweredDirectly(t *testing.T) {
	h := newEngineHarness(t, harnessOpts{
		delay: time.Second,
		gap:   time.Second,
		chatFn: func(ctx context.Context, userID, text string) (ChatReply, error) {
			return ChatReply{Text: "Ответ на запрос администратора."}, nil
		},
	})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"

	const adminDialog = "11"
	h.handle(h.event(1, 601, adminDialog, "Есть ли фара на BMW X4?"))

	d := h.waitDraft(adminDialog, 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("draft not ready: %+v", d)
	}
	if sent := media.Sent(); len(sent) != 0 {
		t.Fatalf("admin request was echoed instead of answered: %+v", sent)
	}

	h.clock.Advance(2 * time.Second)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent after admin request = %+v, want one direct reply", sent)
	}
	reply := sent[0]
	if reply.dialogID != adminDialog || reply.text != "Ответ на запрос администратора." {
		t.Fatalf("admin reply = %+v, want plain answer in dialog %s", reply, adminDialog)
	}
	if strings.Contains(reply.text, "ТЕСТОВЫЙ РЕЖИМ") || strings.Contains(reply.text, "Диалог:") {
		t.Fatalf("admin reply has test-mode wrapper: %q", reply.text)
	}
}

func TestAdminTestModeAdminDialogPhotosHaveNoTestCaption(t *testing.T) {
	photoSrv, _ := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"
	journal, err := NewPhotoJournal(h.dir)
	if err != nil {
		t.Fatalf("NewPhotoJournal: %v", err)
	}
	h.bridge.PhotoJournal = journal

	urls := []string{photoSrv.URL + "/one.jpg"}
	h.seedReadyDraft("11", "11", urls)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "11" || sent[0].text != "Фара в наличии." {
		t.Fatalf("admin request reply = %+v, want plain text in dialog 11", sent)
	}
	files := media.Files()
	if len(files) != 1 || files[0].dialogID != "11" {
		t.Fatalf("admin request files = %+v, want one file in dialog 11", files)
	}
	if files[0].caption != "" {
		t.Fatalf("admin request photo caption = %q, want empty", files[0].caption)
	}
	if !journal.HasURL("11", normalizedPhotoURL(urls[0])) {
		t.Fatal("admin request photo was not recorded in dialog 11 journal")
	}
}

func TestAdminTestModePhotosGoToAdminAndJournalStaysPerClientDialog(t *testing.T) {
	photoSrv, _ := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)
	h.bridge.AdminTestMode = true
	h.bridge.AdminDialogID = "11"
	journal, err := NewPhotoJournal(h.dir)
	if err != nil {
		t.Fatalf("NewPhotoJournal: %v", err)
	}
	h.bridge.PhotoJournal = journal

	const dialogID = "chat-client"
	urls := []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"}
	h.seedReadyDraft(dialogID, "user-7", urls)
	h.tick()

	sent := media.Sent()
	if len(sent) != 1 || sent[0].dialogID != "11" {
		t.Fatalf("text not redirected to admin: %+v", sent)
	}
	if !strings.Contains(sent[0].text, "Диалог: "+dialogID) || !strings.Contains(sent[0].text, "Фара в наличии.") {
		t.Fatalf("admin text missing dialog context: %+v", sent[0])
	}

	files := media.Files()
	if len(files) != 2 {
		t.Fatalf("uploaded files = %d, want 2", len(files))
	}
	for i, f := range files {
		if f.dialogID != "11" {
			t.Fatalf("file %d dialog = %q, want admin 11", i+1, f.dialogID)
		}
		if !strings.Contains(f.caption, dialogID) || !strings.Contains(f.caption, "Тестовый режим") {
			t.Fatalf("file %d caption = %q", i+1, f.caption)
		}
	}
	if !bytes.Equal(files[0].content, testPhotoJPEG) || !bytes.Equal(files[1].content, testPhotoPNG) {
		t.Fatal("photo content changed")
	}
	if !journal.HasURL(dialogID, normalizedPhotoURL(urls[0])) || !journal.HasURL(dialogID, normalizedPhotoURL(urls[1])) {
		t.Fatal("photo journal was not recorded under the client dialog")
	}
	if journal.HasURL("11", normalizedPhotoURL(urls[0])) {
		t.Fatal("photo journal was recorded under the admin dialog")
	}
}
