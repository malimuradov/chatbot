package main

import (
	"bytes"
	"context"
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

	sent := media.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent after incoming = %+v, want one admin copy", sent)
	}
	incoming := sent[0]
	if incoming.dialogID != "11" || !strings.Contains(incoming.text, "Копия входящего сообщения клиента") ||
		!strings.Contains(incoming.text, "Диалог: "+dialogID) || !strings.Contains(incoming.text, "Есть фара?") {
		t.Fatalf("admin incoming copy = %+v", incoming)
	}

	d := h.waitDraft(dialogID, 1, 1)
	if d.State != StateReady || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("draft not ready: %+v", d)
	}

	h.clock.Advance(2 * time.Second)
	h.tick()

	sent = media.Sent()
	if len(sent) != 2 {
		t.Fatalf("sent after reply = %+v, want incoming copy and admin reply", sent)
	}
	reply := sent[1]
	if reply.dialogID != "11" || !strings.Contains(reply.text, "Ответ бота") ||
		!strings.Contains(reply.text, "Диалог: "+dialogID) || !strings.Contains(reply.text, "Фара в наличии.") {
		t.Fatalf("admin reply = %+v", reply)
	}
	for _, m := range sent {
		if m.dialogID == dialogID {
			t.Fatalf("test mode sent to client dialog: %+v", m)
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
