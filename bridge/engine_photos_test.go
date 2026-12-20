package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chatbot/bazon"
	"chatbot/bridge/rules"
)

var (
	testPhotoJPEG = []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}
	testPhotoPNG  = []byte("\x89PNG\r\n\x1a\nrest-of-png")
)

// newPhotoTestServer serves valid images over HTTPS on /one.jpg, /two.png,
// /ok*.jpg and /uniq/* (each /uniq path has distinct bytes for journal hash
// tests); every other path is a 404 so a test can exercise fetch failures.
func newPhotoTestServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case r.URL.Path == "/one.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testPhotoJPEG)
		case r.URL.Path == "/two.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(testPhotoPNG)
		case strings.HasPrefix(r.URL.Path, "/ok"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(testPhotoJPEG)
		case strings.HasPrefix(r.URL.Path, "/uniq/"):
			w.Header().Set("Content-Type", "image/jpeg")
			data := append(append([]byte(nil), testPhotoJPEG...), []byte(r.URL.Path)...)
			_, _ = w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// testPhotoFetcher configures the strict HTTPS fetcher for the local TLS test
// server by injecting only the test hooks (loopback + server trust).
func testPhotoFetcher(t *testing.T, srv *httptest.Server) *PhotoFetcher {
	t.Helper()
	f := NewPhotoFetcherConfigured(1<<20, []string{"127.0.0.1"}, nil)
	f.allowLoopback = true
	if srv != nil {
		if tr, ok := srv.Client().Transport.(*http.Transport); ok && tr.TLSClientConfig != nil {
			f.testTLSConfig = tr.TLSClientConfig.Clone()
		}
	}
	f.rebuildClient()
	return f
}

type uploadedFile struct {
	botID    int64
	dialogID string
	name     string
	content  []byte
	caption  string
}

type mediaEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *mediaEventLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *mediaEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// engineMediaBot adds the optional FileBotAPI surface to engineBot and records
// the order of successful text and file calls, so tests can assert that the
// text reply always goes out before any photo.
type engineMediaBot struct {
	*engineBot
	log *mediaEventLog

	mu       sync.Mutex
	files    []uploadedFile
	failOn   map[int]error
	fileCall int
	onFile   func(index int)
}

func newEngineMediaBot() *engineMediaBot {
	return &engineMediaBot{engineBot: &engineBot{}, log: &mediaEventLog{}}
}

func (b *engineMediaBot) SendMessage(ctx context.Context, botID int64, dialogID, text string) error {
	if err := b.engineBot.SendMessage(ctx, botID, dialogID, text); err != nil {
		return err
	}
	b.log.add("text:" + text)
	return nil
}

func (b *engineMediaBot) SendFile(ctx context.Context, botID int64, dialogID, name string, content []byte, caption string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	index := b.fileCall
	b.fileCall++
	var failErr error
	if b.failOn != nil {
		failErr = b.failOn[index]
	}
	onFile := b.onFile
	b.mu.Unlock()

	if onFile != nil {
		onFile(index)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if failErr != nil {
		return failErr
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.files = append(b.files, uploadedFile{
		botID: botID, dialogID: dialogID, name: name,
		content: append([]byte(nil), content...), caption: caption,
	})
	b.log.add("file:" + name)
	return nil
}

func (b *engineMediaBot) Files() []uploadedFile {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]uploadedFile(nil), b.files...)
}

func (b *engineMediaBot) FileCalls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.fileCall
}

func (b *engineMediaBot) setFailures(m map[int]error) {
	b.mu.Lock()
	b.failOn = m
	b.mu.Unlock()
}

// seedReadyDraft inserts one due ready draft with a matching unanswered client
// message directly into the engine, bypassing Bazon/chatbot so the test targets
// only the send/photo pipeline.
func (h *engineHarness) seedReadyDraft(dialogID, userID string, photos []string) {
	h.t.Helper()
	now := h.clock.Now()
	msgID := "seed-msg-" + dialogID
	if _, _, err := h.engine.history.AddClient(dialogID, HistoryEntry{
		ID: msgID, Text: "Есть фара?", Time: now.Add(-20 * time.Second),
	}); err != nil {
		h.t.Fatalf("AddClient: %v", err)
	}
	sess := &DialogSession{
		DialogID: dialogID,
		UserID:   userID,
		State:    StateReady,
		Pending:  []PendingMessage{{ID: msgID, Text: "Есть фара?", Time: now.Add(-20 * time.Second)}},
		Draft: &Draft{
			ID: "draft-1", CreatedAt: now.Add(-5 * time.Second), RulesChecked: true,
			Parts: []DraftPart{{
				ID: "part-1", Index: 1, Question: "Есть фара?", Text: "Фара в наличии.",
				Source: "bazon", Photos: append([]string(nil), photos...),
				Status: PartPending, Covers: []string{msgID},
			}},
		},
		Deadline:      now.Add(-time.Second),
		LastMessageAt: now.Add(-15 * time.Second),
		Generation:    1,
	}
	h.engine.mu.Lock()
	h.engine.dialogs[dialogID] = sess
	h.engine.mu.Unlock()
}

func (h *engineHarness) historyFor(dialogID string) []HistoryEntry {
	return h.engine.history.List(dialogID)
}

// wireBazonParts connects the harness bridge to a mock Bazon server whose left
// product carries the supplied photo URLs and a strict TLS photo fetcher.
func wireBazonParts(t *testing.T, h *engineHarness, photoSrv *httptest.Server, photos []string) {
	t.Helper()
	right := photoSrv.URL + "/one.jpg"
	bazonSrv := newPartsBazonServer(t, photos, right)
	client := newBridgeBazonClient(t, bazonSrv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	h.bridge.Bazon = bazon.NewService(client, nil)
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)
}

func TestEngineSendsTextThenPhotosInOrder(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	const dialogID = "chat-photos"
	h.seedReadyDraft(dialogID, "user-1", []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"})
	h.tick()

	if sent := media.Sent(); len(sent) != 1 || sent[0].dialogID != dialogID || sent[0].text != "Фара в наличии." {
		t.Fatalf("sent = %+v, want one text reply", sent)
	}
	events := media.log.snapshot()
	wantEvents := []string{"text:Фара в наличии.", "file:part-photo-1.jpg", "file:part-photo-2.png"}
	if len(events) != len(wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	for i := range wantEvents {
		if events[i] != wantEvents[i] {
			t.Fatalf("events = %v, want %v", events, wantEvents)
		}
	}

	files := media.Files()
	if len(files) != 2 {
		t.Fatalf("uploaded files = %d, want 2", len(files))
	}
	if files[0].botID != 42 || files[0].dialogID != dialogID || files[0].caption != "" || !bytes.Equal(files[0].content, testPhotoJPEG) {
		t.Fatalf("first file = %+v", files[0])
	}
	if files[1].name != "part-photo-2.png" || files[1].caption != "" || !bytes.Equal(files[1].content, testPhotoPNG) {
		t.Fatalf("second file = %+v", files[1])
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("photo requests = %d, want 2", got)
	}

	d, ok := h.dialog(dialogID)
	if !ok || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("dialog view missing draft: %+v", d)
	}
	if d.State != StateIdle || d.Draft.Parts[0].Status != PartSent {
		t.Fatalf("state=%s part=%s, want idle/sent", d.State, d.Draft.Parts[0].Status)
	}
	if len(d.Pending) != 0 {
		t.Fatalf("answered message still pending: %+v", d.Pending)
	}

	var clientAnswered, botReplies int
	for _, entry := range h.historyFor(dialogID) {
		switch {
		case entry.Role == historyRoleClient && entry.Status == historyStatusAnswered:
			clientAnswered++
		case entry.Role == historyRoleBot && entry.Status == historyStatusAnswered && entry.Text == "Фара в наличии.":
			botReplies++
		case entry.Role == historyRoleClient:
			t.Fatalf("client history not answered: %+v", entry)
		}
	}
	if clientAnswered != 1 || botReplies != 1 {
		t.Fatalf("history clientAnswered=%d botReplies=%d, want 1/1: %+v", clientAnswered, botReplies, h.historyFor(dialogID))
	}
}

func TestEnginePhotosWithoutFileBotAPISkipWithoutFetch(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	// Plain engineBot has no SendFile, so the optional FileBotAPI is absent.
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	const dialogID = "chat-nofile"
	h.seedReadyDraft(dialogID, "user-1", []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"})
	h.tick()

	if got := len(h.bot.Sent()); got != 1 {
		t.Fatalf("text replies = %d, want 1", got)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("photo fetches = %d, want 0 when the bot API cannot upload files", got)
	}
	d, ok := h.dialog(dialogID)
	if !ok || d.Draft == nil || d.Draft.Parts[0].Status != PartSent {
		t.Fatalf("part not marked sent: %+v", d)
	}
	hist := h.historyFor(dialogID)
	if len(hist) != 2 || hist[0].Status != historyStatusAnswered || hist[1].Status != historyStatusAnswered {
		t.Fatalf("history = %+v, want answered client + reply", hist)
	}
}

// Part 3: generators split photos into visible draft parts of PHOTO_BATCH_SIZE,
// photo-only parts do not count toward MaxParts, and each extra batch is sent
// as a separate message after SEND_GAP_S.
func TestEngineGeneratesVisiblePhotoBatchPartsAndSendsWithGap(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{photoBatch: 2, maxParts: 1})
	media := newEngineMediaBot()
	h.bridge.API = media
	photos := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		photos = append(photos, fmt.Sprintf("%s/uniq/photo-%d.jpg", photoSrv.URL, i))
	}
	wireBazonParts(t, h, photoSrv, photos)

	const dialogID = "chat-batches"
	h.handle(h.event(1, 701, dialogID, "покажи все фото: нужна фара левая на донор 1001"))
	d := h.waitDraft(dialogID, 1, 3)

	if d.State != StateReady || d.Draft.AutoSendBlocked {
		t.Fatalf("draft state=%s blocked=%v reason=%s, want ready/unblocked", d.State, d.Draft.AutoSendBlocked, d.Draft.BlockReason)
	}
	if got := len(d.Draft.Parts); got != 3 {
		t.Fatalf("parts = %d, want 3 (text + 2 extra photo batches)", got)
	}
	if d.Draft.Parts[0].DisplayText == "" || !strings.Contains(d.Draft.Parts[0].Text, "Фара левая") {
		t.Fatalf("text part = %+v", d.Draft.Parts[0])
	}
	if len(d.Draft.Parts[0].Photos) != 2 || len(d.Draft.Parts[1].Photos) != 2 || len(d.Draft.Parts[2].Photos) != 1 {
		t.Fatalf("batch photo counts = %d/%d/%d, want 2/2/1",
			len(d.Draft.Parts[0].Photos), len(d.Draft.Parts[1].Photos), len(d.Draft.Parts[2].Photos))
	}
	for i := 1; i < 3; i++ {
		p := d.Draft.Parts[i]
		if strings.TrimSpace(p.DisplayText) != "" || strings.TrimSpace(p.Text) != "" {
			t.Fatalf("photo-only part %d has text %q", i, p.Text)
		}
		if p.Source != d.Draft.Parts[0].Source || len(p.Covers) != len(d.Draft.Parts[0].Covers) {
			t.Fatalf("photo-only part %d source/covers = %q/%v, want copied from text part", i, p.Source, p.Covers)
		}
		if p.Status != PartPending {
			t.Fatalf("photo-only part %d status = %s, want pending", i, p.Status)
		}
	}
	for i, p := range d.Draft.Parts {
		if p.Index != i+1 {
			t.Fatalf("part %d index = %d, want %d", i, p.Index, i+1)
		}
	}

	if got := len(media.Sent()); got != 0 {
		t.Fatalf("sent before timer expiry = %d, want 0", got)
	}
	h.clock.Advance(15 * time.Second)
	h.tick()
	if got := len(media.Sent()); got != 1 || media.Sent()[0].text != d.Draft.Parts[0].Text {
		t.Fatalf("after first tick sent=%+v, want one text reply", media.Sent())
	}
	if got := len(media.Files()); got != 2 {
		t.Fatalf("files after first batch = %d, want 2", got)
	}
	d, _ = h.dialog(dialogID)
	if d.State != StateSending || d.Draft.Parts[0].Status != PartSent ||
		d.Draft.Parts[1].Status != PartPending || d.Draft.Parts[2].Status != PartPending {
		t.Fatalf("after first batch state=%s parts=%s/%s/%s", d.State,
			d.Draft.Parts[0].Status, d.Draft.Parts[1].Status, d.Draft.Parts[2].Status)
	}
	if !d.NextSendAt.Equal(h.clock.Now().Add(2 * time.Second)) {
		t.Fatalf("next send at = %s, want gap 2s after %s", d.NextSendAt, h.clock.Now())
	}

	// Inside the gap nothing is sent, and no extra text message is produced
	// for the photo-only batch.
	h.clock.Advance(time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 2 {
		t.Fatalf("sent inside gap: texts=%d files=%d", len(media.Sent()), len(media.Files()))
	}
	h.clock.Advance(time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 4 {
		t.Fatalf("after second batch texts=%d files=%d, want 1/4", len(media.Sent()), len(media.Files()))
	}
	h.clock.Advance(2 * time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 5 {
		t.Fatalf("after third batch texts=%d files=%d, want 1/5", len(media.Sent()), len(media.Files()))
	}
	if got := hits.Load(); got != 5 {
		t.Fatalf("photo fetches = %d, want 5", got)
	}
	events := media.log.snapshot()
	textEvents := 0
	for _, ev := range events {
		if strings.HasPrefix(ev, "text:") {
			textEvents++
		}
	}
	if textEvents != 1 {
		t.Fatalf("text events = %d, want 1: %v", textEvents, events)
	}
	d, _ = h.dialog(dialogID)
	if d.State != StateIdle || len(d.Pending) != 0 {
		t.Fatalf("final state=%s pending=%d, want idle/0", d.State, len(d.Pending))
	}
	for i, p := range d.Draft.Parts {
		if p.Status != PartSent {
			t.Fatalf("part %d status = %s, want sent", i, p.Status)
		}
	}
}

func TestEngineDefaultPhotoBatchIsNineNoSixCap(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	urls := make([]string, 0, 11)
	for i := 1; i <= 11; i++ {
		urls = append(urls, fmt.Sprintf("%s/ok%d.jpg", photoSrv.URL, i))
	}
	const dialogID = "chat-default-batch"
	h.seedReadyDraft(dialogID, "user-1", urls)
	// Generation batching is tested above; seedReadyDraft bypasses it, so split
	// the seeded single part here with the engine's configured default via
	// photoBatches and verify the configured size is 9.
	batches := h.engine.photoBatches(urls, false)
	if len(batches) != 2 || len(batches[0]) != 9 || len(batches[1]) != 2 {
		t.Fatalf("default batches = %d (%d/%d), want 9+2", len(batches), len(batches[0]), len(batches[len(batches)-1]))
	}
	// sendPhotos itself has no six-photo cap: all 11 URLs upload in order.
	h.engine.mu.Lock()
	h.engine.dialogs[dialogID].Draft.Parts = []DraftPart{{
		ID: "part-1", Index: 1, Question: "Есть фара?", Text: "Фара в наличии.",
		Source: "bazon", Photos: urls, Status: PartPending, Covers: []string{"seed-msg-" + dialogID},
	}}
	h.engine.mu.Unlock()
	h.tick()
	if got := len(media.Files()); got != 11 {
		t.Fatalf("uploaded files = %d, want 11 (no old cap of 6)", got)
	}
	if got := hits.Load(); got != 11 {
		t.Fatalf("photo fetches = %d, want 11", got)
	}
	d, _ := h.dialog(dialogID)
	if d.State != StateIdle || d.Draft.Parts[0].Status != PartSent {
		t.Fatalf("state=%s part=%s, want idle/sent", d.State, d.Draft.Parts[0].Status)
	}
}

func TestEngineSendFailurePreventsPhotos(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	media.sendErr = &APIError{StatusCode: http.StatusBadRequest, Code: "BAD_REQUEST", Message: "rejected"}
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	// More photos than one batch: no batch may be fetched or sent when the text
	// reply failed.
	urls := make([]string, 0, 10)
	for i := 1; i <= 10; i++ {
		urls = append(urls, fmt.Sprintf("%s/ok%d.jpg", photoSrv.URL, i))
	}
	const dialogID = "chat-sendfail"
	h.seedReadyDraft(dialogID, "user-1", urls)
	h.tick()

	if got := len(media.Sent()); got != 0 {
		t.Fatalf("sent = %d, want 0 on text failure", got)
	}
	if got := media.FileCalls(); got != 0 {
		t.Fatalf("photo uploads = %d, want 0 when text was not delivered", got)
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("photo fetches = %d, want 0 when text was not delivered", got)
	}
	d, ok := h.dialog(dialogID)
	if !ok || d.Draft == nil || len(d.Draft.Parts) != 1 {
		t.Fatalf("dialog view = %+v", d)
	}
	if d.State != StateHeld || d.HoldReason != BlockSendFailed || d.Draft.Parts[0].Status != PartFailed {
		t.Fatalf("state=%s reason=%s part=%s, want held/%s/failed", d.State, d.HoldReason, d.Draft.Parts[0].Status, BlockSendFailed)
	}
	hist := h.historyFor(dialogID)
	if len(hist) != 1 || hist[0].Role != historyRoleClient || hist[0].Status != historyStatusUnanswered {
		t.Fatalf("history after failed send = %+v, want one unanswered client message", hist)
	}
}

func TestEngineHeldDraftDoesNotFetchOrSendPhotos(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	const dialogID = "chat-held"
	h.seedReadyDraft(dialogID, "user-1", []string{photoSrv.URL + "/one.jpg"})
	h.engine.mu.Lock()
	sess := h.engine.dialogs[dialogID]
	sess.State = StateHeld
	sess.Held = true
	sess.HoldReason = "admin_hold"
	h.engine.mu.Unlock()

	h.clock.Advance(60 * time.Second)
	h.tick()

	if len(media.Sent()) != 0 || media.FileCalls() != 0 || hits.Load() != 0 {
		t.Fatalf("held dialog produced sends=%d files=%d fetches=%d, want 0/0/0",
			len(media.Sent()), media.FileCalls(), hits.Load())
	}
	hist := h.historyFor(dialogID)
	if len(hist) != 1 || hist[0].Status != historyStatusUnanswered {
		t.Fatalf("history after held tick = %+v", hist)
	}
}

func TestEngineHoldDuringPhotoUploadStopsRemainingPhotos(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)

	const dialogID = "chat-cancel-photo"
	var holdErr error
	media.onFile = func(index int) {
		if index == 0 {
			holdErr = h.engine.Hold(dialogID)
		}
	}
	h.seedReadyDraft(dialogID, "user-1", []string{
		photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png", photoSrv.URL + "/ok3.jpg",
	})
	h.tick()
	if holdErr != nil {
		t.Fatalf("Hold: %v", holdErr)
	}

	// The text was delivered, so the part is reconciled as sent and the client
	// message answered; the in-flight photo was interrupted and the remaining
	// photos were never fetched or uploaded.
	if sent := media.Sent(); len(sent) != 1 {
		t.Fatalf("sent = %+v, want one text reply", sent)
	}
	if got := media.FileCalls(); got != 1 {
		t.Fatalf("photo upload attempts = %d, want 1 (remaining photos cancelled)", got)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("photo fetches = %d, want 1 (second/third photos must not be fetched)", got)
	}
	if got := len(media.Files()); got != 0 {
		t.Fatalf("completed uploads = %d, want 0 for the interrupted upload", got)
	}
	d, ok := h.dialog(dialogID)
	if !ok || d.Draft == nil {
		t.Fatalf("dialog view = %+v", d)
	}
	if d.State != StateHeld || d.HoldReason != "admin_hold" {
		t.Fatalf("state=%s reason=%s, want held/admin_hold", d.State, d.HoldReason)
	}
	if d.Draft.Parts[0].Status != PartSent {
		t.Fatalf("part status = %s, want sent for the delivered text", d.Draft.Parts[0].Status)
	}
	var answered int
	for _, entry := range h.historyFor(dialogID) {
		if entry.Role == historyRoleClient && entry.Status == historyStatusAnswered {
			answered++
		}
	}
	if answered != 1 {
		t.Fatalf("answered client messages = %d, want 1: %+v", answered, h.historyFor(dialogID))
	}

	// Later ticks while held must not resend the text or retry photos.
	h.clock.Advance(time.Minute)
	h.tick()
	h.tick()
	if got := len(media.Sent()); got != 1 {
		t.Fatalf("sent after later ticks = %d, want 1", got)
	}
	if media.FileCalls() != 1 || hits.Load() != 1 {
		t.Fatalf("later ticks repeated photo work: uploads=%d fetches=%d", media.FileCalls(), hits.Load())
	}
}

// Part 3: Hold during a photo-only batch cancels all remaining batch parts;
// Resume re-sends only unsent batches and the durable journal prevents the
// already uploaded photo from being fetched or uploaded again.
func TestEngineHoldDuringBatchCancelsRemainingBatchesAndResumeUsesJournal(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{photoBatch: 2, maxParts: 1})
	media := newEngineMediaBot()
	h.bridge.API = media
	photos := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		photos = append(photos, fmt.Sprintf("%s/uniq/batch-%d.jpg", photoSrv.URL, i))
	}
	wireBazonParts(t, h, photoSrv, photos)
	journal, err := NewPhotoJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h.bridge.PhotoJournal = journal

	const dialogID = "chat-batch-hold"
	h.handle(h.event(1, 711, dialogID, "покажи все фото: нужна фара левая на донор 1001"))
	h.waitDraft(dialogID, 1, 3)

	// First batch (text + 2 photos) is sent normally.
	h.clock.Advance(15 * time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 2 {
		t.Fatalf("after first batch texts=%d files=%d, want 1/2", len(media.Sent()), len(media.Files()))
	}

	// Second batch starts after the gap. Hold is triggered before the upload of
	// its second photo (global file call index 3): the first photo of the batch
	// was already uploaded and journaled.
	var holdErr error
	media.mu.Lock()
	media.onFile = func(index int) {
		if index == 3 {
			holdErr = h.engine.Hold(dialogID)
		}
	}
	media.mu.Unlock()
	h.clock.Advance(2 * time.Second)
	h.tick()
	if holdErr != nil {
		t.Fatalf("Hold: %v", holdErr)
	}
	if got := len(media.Files()); got != 3 {
		t.Fatalf("files after interrupted batch = %d, want 3", got)
	}
	if got := hits.Load(); got != 4 {
		t.Fatalf("photo fetches before cancel = %d, want 4", got)
	}
	d, ok := h.dialog(dialogID)
	if !ok || d.Draft == nil {
		t.Fatalf("dialog view missing: %+v", d)
	}
	if d.State != StateHeld || d.HoldReason != "admin_hold" || !d.Draft.Interrupted || !d.Draft.AutoSendBlocked {
		t.Fatalf("state=%s reason=%s interrupted=%v blocked=%v, want held/admin_hold/true/true",
			d.State, d.HoldReason, d.Draft.Interrupted, d.Draft.AutoSendBlocked)
	}
	wantStatuses := []string{PartSent, PartCancelled, PartCancelled}
	for i, want := range wantStatuses {
		if got := d.Draft.Parts[i].Status; got != want {
			t.Fatalf("part %d status = %s, want %s", i, got, want)
		}
	}
	if len(media.Sent()) != 1 {
		t.Fatalf("hold sent extra text messages: %d", len(media.Sent()))
	}

	// Held ticks never continue the remaining batches.
	h.clock.Advance(time.Minute)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 3 {
		t.Fatalf("held ticks repeated work: texts=%d files=%d", len(media.Sent()), len(media.Files()))
	}

	// Resume clears the interrupted state and sends only the cancelled batches;
	// the already sent text part stays sent and the journaled photo is skipped.
	if err := h.engine.Resume(dialogID); err != nil {
		t.Fatal(err)
	}
	h.tick()
	if len(media.Sent()) != 1 {
		t.Fatalf("resume resent text: texts=%d", len(media.Sent()))
	}
	if len(media.Files()) != 4 {
		t.Fatalf("files after resumed batch 2 = %d, want 4", len(media.Files()))
	}
	if hits.Load() != 5 {
		t.Fatalf("hits after resumed batch 2 = %d, want 5 (journaled photo skipped)", hits.Load())
	}
	h.clock.Advance(2 * time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 5 {
		t.Fatalf("after resumed batch 3 texts=%d files=%d, want 1/5", len(media.Sent()), len(media.Files()))
	}
	if hits.Load() != 6 {
		t.Fatalf("final photo fetches = %d, want 6 (5 unique + one interrupted fetch, no journaled refetch)", hits.Load())
	}
	d, _ = h.dialog(dialogID)
	if d.State != StateIdle || len(d.Pending) != 0 {
		t.Fatalf("final state=%s pending=%d, want idle/0", d.State, len(d.Pending))
	}
	for i, p := range d.Draft.Parts {
		if p.Status != PartSent {
			t.Fatalf("final part %d status = %s, want sent", i, p.Status)
		}
	}
	// 5 distinct photo paths were uploaded exactly once.
	seen := make(map[string]int)
	for _, f := range media.Files() {
		sum := photoContentHash(f.content)
		seen[sum]++
		if seen[sum] > 1 {
			t.Fatalf("photo content uploaded more than once: %x", sum)
		}
	}
}

func TestEngineRestartMidPhotoBatchesNoResend(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{photoBatch: 2, maxParts: 1})
	media := newEngineMediaBot()
	h.bridge.API = media
	photos := make([]string, 0, 5)
	for i := 1; i <= 5; i++ {
		photos = append(photos, fmt.Sprintf("%s/uniq/restart-%d.jpg", photoSrv.URL, i))
	}
	wireBazonParts(t, h, photoSrv, photos)
	journalDir := h.dir
	journal, err := NewPhotoJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	h.bridge.PhotoJournal = journal

	const dialogID = "chat-restart-batch"
	h.handle(h.event(1, 721, dialogID, "покажи все фото: нужна фара левая на донор 1001"))
	h.waitDraft(dialogID, 1, 3)
	h.clock.Advance(15 * time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 2 {
		t.Fatalf("before restart texts=%d files=%d, want 1/2", len(media.Sent()), len(media.Files()))
	}

	// New process: reopen the session store/data dir and the durable journal.
	h.engine.Close()
	journal2, err := NewPhotoJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	if !journal2.HasURL(dialogID, normalizedPhotoURL(photos[0])) || !journal2.HasURL(dialogID, normalizedPhotoURL(photos[1])) {
		t.Fatal("journaled photos missing after restart")
	}
	logger := log.New(io.Discard, "", 0)
	hub2 := NewHub(NewMasker(), logger, 20)
	bridge2 := &Bridge{
		BotID: 42, API: media, Chat: h.chat, BotRules: testEmptyBotRules,
		Seen: newDeduper(time.Hour, 100), Photos: testPhotoFetcher(t, photoSrv),
		PhotoJournal: journal2, Log: logger,
	}
	e2, err := NewEngine(EngineConfig{
		DefaultDelay: 15 * time.Second, SendGap: 2 * time.Second, MaxParts: 1,
		PhotoBatchSize: 2, DataDir: journalDir, TickInterval: 5 * time.Millisecond,
	}, EngineDeps{Bridge: bridge2, Hub: hub2, Clock: h.clock, Log: logger, Masker: hub2.Masker})
	if err != nil {
		t.Fatalf("NewEngine after restart: %v", err)
	}
	t.Cleanup(func() { e2.Close() })
	bridge2.Engine = e2
	h.engine = e2
	h.bridge = bridge2

	// The interrupted sending session resumes pending photo-only batches only;
	// the sent text part is never repeated and no photo is uploaded twice.
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 4 {
		t.Fatalf("after restart batch 2 texts=%d files=%d, want 1/4", len(media.Sent()), len(media.Files()))
	}
	h.clock.Advance(2 * time.Second)
	h.tick()
	if len(media.Sent()) != 1 || len(media.Files()) != 5 {
		t.Fatalf("after restart final texts=%d files=%d, want 1/5", len(media.Sent()), len(media.Files()))
	}
	if got := hits.Load(); got != 5 {
		t.Fatalf("photo fetches after restart = %d, want 5", got)
	}
	d, _ := h.dialog(dialogID)
	if d.State != StateIdle || len(d.Pending) != 0 {
		t.Fatalf("final state=%s pending=%d, want idle/0", d.State, len(d.Pending))
	}
}

func TestEngineRegenerationDropsPhotos(t *testing.T) {
	profile := rules.Profile{ID: "default", Refusal: "Не могу помочь с этим запросом.", MaxAnswerChars: 2500}

	t.Run("clean regeneration sends new text without old photos", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{
			botRules: mustBotRules(t, hardRuleBody),
			chatFn: func(_ context.Context, _, _ string) (ChatReply, error) {
				return ChatReply{Text: "Чистый ответ без нарушения."}, nil
			},
		})
		part := DraftPart{
			ID: "part-1", Index: 1, Question: "Есть фара?",
			Text: "Фара запрещено отправлять.", Source: "bazon",
			Photos: []string{"https://cdn.example.test/photo1.jpg"},
		}
		h.engine.applyRulesToPart(context.Background(), "chat-reg", "user-1", profile, &part, "убери запрещённую фразу")

		if len(h.chat.Texts()) != 1 {
			t.Fatalf("chat calls = %d, want 1 regeneration", len(h.chat.Texts()))
		}
		if !strings.Contains(h.chat.Texts()[0], "Фара запрещено отправлять.") {
			t.Fatalf("regeneration prompt missing original draft: %q", h.chat.Texts()[0])
		}
		if part.Text != "Чистый ответ без нарушения." {
			t.Fatalf("regenerated text = %q", part.Text)
		}
		if len(part.Photos) != 0 {
			t.Fatalf("regenerated part kept stale photos: %v", part.Photos)
		}
		if part.AutoBlocked || len(part.Violations) != 0 {
			t.Fatalf("clean regeneration still blocked: blocked=%v violations=%+v", part.AutoBlocked, part.Violations)
		}
		batches := h.engine.photoBatches(part.Photos, part.AutoBlocked)
		if len(batches) != 0 {
			t.Fatalf("regenerated part produced photo batches: %v", batches)
		}
	})

	t.Run("regeneration that still violates rules stays blocked and drops photos", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{
			botRules: mustBotRules(t, hardRuleBody),
			chatFn: func(_ context.Context, _, _ string) (ChatReply, error) {
				return ChatReply{Text: "Всё ещё запрещено."}, nil
			},
		})
		part := DraftPart{
			ID: "part-1", Index: 1, Question: "Есть фара?",
			Text: "Фара запрещено отправлять.", Source: "bazon",
			Photos: []string{"https://cdn.example.test/photo1.jpg"},
		}
		h.engine.applyRulesToPart(context.Background(), "chat-reg2", "user-1", profile, &part, "")

		if len(h.chat.Texts()) != 1 {
			t.Fatalf("chat calls = %d, want 1 regeneration", len(h.chat.Texts()))
		}
		if len(part.Photos) != 0 {
			t.Fatalf("blocked regenerated part kept photos: %v", part.Photos)
		}
		if !part.AutoBlocked || len(part.Violations) == 0 {
			t.Fatalf("still-violating part not blocked: blocked=%v violations=%+v", part.AutoBlocked, part.Violations)
		}
	})

	t.Run("failed regeneration blocks the part and drops photos", func(t *testing.T) {
		h := newEngineHarness(t, harnessOpts{
			botRules: mustBotRules(t, hardRuleBody),
			chatFn: func(_ context.Context, _, _ string) (ChatReply, error) {
				return ChatReply{}, errors.New("chat unavailable")
			},
		})
		part := DraftPart{
			ID: "part-1", Index: 1, Question: "Есть фара?",
			Text: "Фара запрещено отправлять.", Source: "bazon",
			Photos: []string{"https://cdn.example.test/photo1.jpg"},
		}
		h.engine.applyRulesToPart(context.Background(), "chat-reg3", "user-1", profile, &part, "")

		if !part.AutoBlocked || len(part.Violations) == 0 {
			t.Fatalf("failed regeneration not blocked: blocked=%v violations=%+v", part.AutoBlocked, part.Violations)
		}
		if len(part.Photos) != 0 {
			t.Fatalf("failed regeneration kept photos: %v", part.Photos)
		}
		if batches := h.engine.photoBatches(part.Photos, part.AutoBlocked); len(batches) != 0 {
			t.Fatalf("blocked part produced photo batches: %v", batches)
		}
	})
}

// Part 3: an unidentified Bazon card hands the whole draft to an administrator
// with no photos sent, guessed or fetched, and the draft stays held.
func TestEngineNeedsAdminHandoffForUnidentifiedBazonCard(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	h := newEngineHarness(t, harnessOpts{})
	media := newEngineMediaBot()
	h.bridge.API = media
	h.bridge.Photos = testPhotoFetcher(t, photoSrv)
	admin := &fakeAdmin{}
	h.bridge.Admin = admin

	bazonSrv := newUnidentifiedCardBazonServer(t, photoSrv.URL+"/one.jpg", photoSrv.URL+"/two.png")
	client := newBridgeBazonClient(t, bazonSrv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	h.bridge.Bazon = bazon.NewService(client, nil)

	const dialogID = "chat-needs-admin"
	h.handle(h.event(1, 731, dialogID, "нужна фара левая на донор 1001"))
	d := h.waitDraft(dialogID, 1, 1)
	if d.State != StateHeld || d.HoldReason != BlockNeedsAdmin || !d.Draft.AutoSendBlocked {
		t.Fatalf("state=%s reason=%s blocked=%v, want held/%s/true", d.State, d.HoldReason, d.Draft.AutoSendBlocked, BlockNeedsAdmin)
	}
	if len(d.Draft.Parts) != 1 || len(d.Draft.Parts[0].Photos) != 0 {
		t.Fatalf("draft parts = %+v, want one part without photos", d.Draft.Parts)
	}
	if strings.Contains(d.Draft.Parts[0].Text, "Фото прикрепляю") {
		t.Fatalf("unidentified card reply promises photos: %q", d.Draft.Parts[0].Text)
	}
	if len(admin.alerts) == 0 || admin.alerts[len(admin.alerts)-1].Kind != "needs_admin" {
		t.Fatalf("admin alerts = %+v, want needs_admin", admin.alerts)
	}
	foundStep := false
	for _, ev := range h.hub.Recent() {
		if ev.DialogID == dialogID && ev.Step == "needs_admin" {
			foundStep = true
		}
	}
	if !foundStep {
		t.Fatal("needs_admin step was not emitted to the admin stream")
	}

	h.clock.Advance(time.Hour)
	h.tick()
	if len(media.Sent()) != 0 || media.FileCalls() != 0 || hits.Load() != 0 {
		t.Fatalf("held needs_admin draft sent/fetched: texts=%d uploads=%d fetches=%d",
			len(media.Sent()), media.FileCalls(), hits.Load())
	}
}

func TestSendPhotosCountsFailuresAndMasksURLs(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	var logs bytes.Buffer
	media := newEngineMediaBot()
	media.failOn = map[int]error{1: errors.New("upload rejected")}
	b := &Bridge{
		BotID: 42, API: media, Photos: testPhotoFetcher(t, photoSrv),
		Log: log.New(&logs, "", 0),
	}
	urls := []string{
		photoSrv.URL + "/ok1.jpg",
		photoSrv.URL + "/missing.jpg?token=supersecret",
		photoSrv.URL + "/ok2.jpg", // fetched, upload fails
		photoSrv.URL + "/ok3.jpg",
	}
	sent, failed := b.sendPhotos(context.Background(), "dialog-1", urls)
	if sent != 2 || failed != 2 {
		t.Fatalf("sendPhotos = (%d, %d), want (2, 2)", sent, failed)
	}
	if got := hits.Load(); got != 4 {
		t.Fatalf("photo requests = %d, want 4", got)
	}
	if files := media.Files(); len(files) != 2 || files[0].name != "part-photo-1.jpg" || files[1].name != "part-photo-4.jpg" {
		t.Fatalf("uploaded files = %+v, want names from successful attempts 1 and 4", files)
	}
	if strings.Contains(logs.String(), "supersecret") || strings.Contains(logs.String(), photoSrv.URL) || strings.Contains(logs.String(), "127.0.0.1") {
		t.Fatalf("photo logs leaked raw URL: %q", logs.String())
	}
	if !strings.Contains(logs.String(), "upload rejected") {
		t.Fatalf("upload failure was not logged: %q", logs.String())
	}
}

func TestSendPhotosDeduplicatesBazonListAndQuerySignatures(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	var logs bytes.Buffer
	media := newEngineMediaBot()
	journal, err := NewPhotoJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{
		BotID: 42, API: media, Photos: testPhotoFetcher(t, photoSrv),
		PhotoJournal: journal, Log: log.New(&logs, "", 0),
	}
	urls := []string{
		photoSrv.URL + "/uniq/a.jpg?token=secretA&sig=1",
		photoSrv.URL + "/uniq/a.jpg?token=secretB&sig=2", // same normalized URL
		photoSrv.URL + "/uniq/b.jpg?token=secretC",
		photoSrv.URL + "/uniq/b.jpg",
	}
	sent, failed := b.sendPhotos(context.Background(), "dialog-dedup", urls)
	if sent != 2 || failed != 0 {
		t.Fatalf("sendPhotos = (%d, %d), want (2, 0)", sent, failed)
	}
	if hits.Load() != 2 {
		t.Fatalf("photo requests = %d, want 2 (Bazon duplicates collapse before fetch)", hits.Load())
	}
	if len(media.Files()) != 2 {
		t.Fatalf("files = %d, want 2", len(media.Files()))
	}
	if !journal.HasURL("dialog-dedup", normalizedPhotoURL(urls[0])) || !journal.HasURL("dialog-dedup", normalizedPhotoURL(urls[2])) {
		t.Fatal("uploaded photo not recorded in journal")
	}
	for _, secret := range []string{"secretA", "secretB", "secretC", "token=", photoSrv.URL} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("logs leaked %q: %q", secret, logs.String())
		}
	}

	// Same normalized URLs with fresh query signatures are skipped before any
	// fetch (durable URL journal entry, not just in-memory).
	sent, failed = b.sendPhotos(context.Background(), "dialog-dedup", []string{
		photoSrv.URL + "/uniq/a.jpg?token=secretD",
		photoSrv.URL + "/uniq/b.jpg?token=secretE",
	})
	if sent != 0 || failed != 0 || hits.Load() != 2 || len(media.Files()) != 2 {
		t.Fatalf("repeat send = (%d,%d) hits=%d files=%d, want 0/0/2/2", sent, failed, hits.Load(), len(media.Files()))
	}
	if strings.Contains(logs.String(), "secretD") || strings.Contains(logs.String(), "secretE") {
		t.Fatalf("repeat logs leaked query signature: %q", logs.String())
	}
}

func TestSendPhotosDedupesByContentHashAndRetriesFailedUpload(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)
	var logs bytes.Buffer
	media := newEngineMediaBot()
	journal, err := NewPhotoJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{
		BotID: 42, API: media, Photos: testPhotoFetcher(t, photoSrv),
		PhotoJournal: journal, Log: log.New(&logs, "", 0),
	}
	// /ok1.jpg and /ok2.jpg serve identical bytes.
	first := photoSrv.URL + "/ok1.jpg"
	second := photoSrv.URL + "/ok2.jpg"
	if sent, failed := b.sendPhotos(context.Background(), "dialog-hash", []string{first}); sent != 1 || failed != 0 {
		t.Fatalf("first send = (%d,%d), want 1/0", sent, failed)
	}
	if sent, failed := b.sendPhotos(context.Background(), "dialog-hash", []string{second}); sent != 0 || failed != 0 {
		t.Fatalf("same-content different URL send = (%d,%d), want 0/0", sent, failed)
	}
	if hits.Load() != 2 || len(media.Files()) != 1 {
		t.Fatalf("content hash dedupe hits=%d files=%d, want 2/1", hits.Load(), len(media.Files()))
	}
	if journal.HasURL("dialog-hash", normalizedPhotoURL(second)) {
		t.Fatal("different URL was recorded as uploaded even though its upload was skipped by content hash")
	}

	// A failed upload must not be journaled and must be retried on the next call.
	failURL := photoSrv.URL + "/uniq/fail.jpg"
	media.setFailures(map[int]error{1: errors.New("upload rejected")})
	if sent, failed := b.sendPhotos(context.Background(), "dialog-fail", []string{failURL}); sent != 0 || failed != 1 {
		t.Fatalf("failed upload send = (%d,%d), want 0/1", sent, failed)
	}
	if journal.Has("dialog-fail", normalizedPhotoURL(failURL), "") || journal.HasURL("dialog-fail", normalizedPhotoURL(failURL)) {
		t.Fatal("failed upload was recorded in the journal")
	}
	media.setFailures(nil)
	if sent, failed := b.sendPhotos(context.Background(), "dialog-fail", []string{failURL}); sent != 1 || failed != 0 {
		t.Fatalf("retry send = (%d,%d), want 1/0", sent, failed)
	}
	if len(media.Files()) != 2 {
		t.Fatalf("files total = %d, want 2 (one hash-deduped + one retried)", len(media.Files()))
	}
	if !journal.HasURL("dialog-fail", normalizedPhotoURL(failURL)) {
		t.Fatal("successful retry was not journaled")
	}
	if strings.Contains(logs.String(), photoSrv.URL) || strings.Contains(logs.String(), "uniq/fail") {
		t.Fatalf("logs leaked raw URL: %q", logs.String())
	}
}

func TestSendPhotosSkipsWithoutFetcherOrUploadSupport(t *testing.T) {
	photoSrv, hits := newPhotoTestServer(t)

	t.Run("no file upload support", func(t *testing.T) {
		b := &Bridge{BotID: 42, API: &engineBot{}, Photos: testPhotoFetcher(t, photoSrv)}
		sent, failed := b.sendPhotos(context.Background(), "d", []string{photoSrv.URL + "/one.jpg"})
		if sent != 0 || failed != 1 || hits.Load() != 0 {
			t.Fatalf("sendPhotos = (%d, %d) hits=%d, want (0, 1) and no fetch", sent, failed, hits.Load())
		}
	})

	t.Run("no fetcher", func(t *testing.T) {
		media := newEngineMediaBot()
		b := &Bridge{BotID: 42, API: media}
		sent, failed := b.sendPhotos(context.Background(), "d", []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"})
		if sent != 0 || failed != 2 || media.FileCalls() != 0 {
			t.Fatalf("sendPhotos = (%d, %d) uploads=%d, want (0, 2) and no upload", sent, failed, media.FileCalls())
		}
	})

	t.Run("empty list", func(t *testing.T) {
		media := newEngineMediaBot()
		b := &Bridge{BotID: 42, API: media, Photos: testPhotoFetcher(t, photoSrv)}
		if sent, failed := b.sendPhotos(context.Background(), "d", nil); sent != 0 || failed != 0 || media.FileCalls() != 0 {
			t.Fatalf("empty sendPhotos = (%d, %d) uploads=%d, want 0/0/0", sent, failed, media.FileCalls())
		}
	})

	t.Run("cancelled context stops before fetch", func(t *testing.T) {
		media := newEngineMediaBot()
		b := &Bridge{BotID: 42, API: media, Photos: testPhotoFetcher(t, photoSrv)}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		sent, failed := b.sendPhotos(ctx, "d", []string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/two.png"})
		if sent != 0 || failed != 2 || hits.Load() != 0 || media.FileCalls() != 0 {
			t.Fatalf("cancelled sendPhotos = (%d, %d) hits=%d uploads=%d, want 0/2/0/0", sent, failed, hits.Load(), media.FileCalls())
		}
	})
}

// ---- Legacy Bridge.Handle photo flow (Bazon Outcome.Photos) ----

type fixedAvitoResolver struct {
	link  string
	calls int
	query bazon.AvitoQuery
}

func (r *fixedAvitoResolver) FindItemLink(ctx context.Context, q bazon.AvitoQuery) (string, error) {
	r.calls++
	r.query = q
	return r.link, nil
}

func quoteJSON(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func photoJSONList(urls []string) string {
	parts := make([]string, 0, len(urls))
	for _, u := range urls {
		parts = append(parts, quoteJSON(u))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// newPartsBazonServer serves the documented donor/parts read methods used by
// the Bazon parts flow. leftPhotos belong to the left headlight product and
// rightPhoto to the right headlight product.
func newPartsBazonServer(t *testing.T, leftPhotos []string, rightPhoto string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			_, _ = io.WriteString(w, `{"offset":0,"limit":500,"found":3,"partnames":[
				{"id":1,"name":"Фара левая","ethalon_name":"Фара"},
				{"id":2,"name":"Фара правая","ethalon_name":"Фара"},
				{"id":3,"name":"Бампер передний","ethalon_name":"Бампер"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			_, _ = io.WriteString(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012","status":"active"}}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrcs"):
			_, _ = io.WriteString(w, `{"found":1,"carsrcs":[
				{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			_, _ = fmt.Fprintf(w, `{"found":3,"products":[
				{"id":11,"name":"Фара левая Toyota Camry 2012","price":8500,"amount":1,"reserved":0,
				 "pictures_urls":%s,
				 "chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":1,"partname_name":"Фара левая","carsrc":"1001","front_back":"front","left_right":"left","mfrnumber":"81110-33A70","manufacturer":"Toyota"}}},
				{"id":12,"name":"Фара правая Toyota Camry 2012","price":9000,"amount":2,"reserved":0,
				 "pictures_urls":%s,
				 "chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":2,"partname_name":"Фара правая","carsrc":"1001","front_back":"front","left_right":"right","mfrnumber":"81150-33A70","manufacturer":"Toyota"}}},
				{"id":13,"name":"Бампер передний Toyota Camry 2012","price":12000,"amount":1,"reserved":0,
				 "chars":{"chars_part":{"partname_id":3,"partname_name":"Бампер передний","front_back":"front","mfrnumber":"52119-33908"}}}
			]}`, photoJSONList(leftPhotos), photoJSONList([]string{rightPhoto}))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newUnidentifiedCardBazonServer returns a left headlight product card with no
// product id but real picture URLs, which Bazon must not treat as identified.
func newUnidentifiedCardBazonServer(t *testing.T, photos ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getPartnames"):
			_, _ = io.WriteString(w, `{"offset":0,"limit":500,"found":1,"partnames":[
				{"id":1,"name":"Фара левая","ethalon_name":"Фара"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/getCarsrc"):
			_, _ = io.WriteString(w, `{"carsrc":{"id":5,"number":"1001","mark":"Toyota","model":"Camry","year":"2012","status":"active"}}`)
		case strings.HasSuffix(r.URL.Path, "/getProducts"):
			_, _ = fmt.Fprintf(w, `{"found":1,"products":[
				{"name":"Фара левая Toyota Camry 2012","price":8500,"amount":1,"reserved":0,
				 "pictures_urls":%s,
				 "chars":{"condition":"Б/у, оригинал","chars_part":{"partname_id":1,"partname_name":"Фара левая","carsrc":"1001","front_back":"front","left_right":"left","mfrnumber":"81110-33A70","manufacturer":"Toyota"}}}
			]}`, photoJSONList(photos))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"not found"}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newLegacyPartsBridge(t *testing.T, bazonSrv *httptest.Server, resolver bazon.AvitoResolver, media *engineMediaBot, chat *fakeChatAPI, botRules *rules.BotSet, photos *PhotoFetcher, journal *PhotoJournal) *Bridge {
	t.Helper()
	client := newBridgeBazonClient(t, bazonSrv, bazon.Config{Mode: bazon.ModeReadOnly}, nil)
	svc := bazon.NewService(client, nil)
	if resolver != nil {
		svc.SetAvitoResolver(resolver)
	}
	return &Bridge{
		BotID: 42, API: media, Chat: chat,
		BotRules: botRules, Seen: newDeduper(time.Hour, 100),
		Bazon: svc, Photos: photos, PhotoJournal: journal,
		AvitoDialogs: []string{"avito-*"},
		Log:          log.New(io.Discard, "", 0),
	}
}

func TestLegacyBazonPartsSendsPhotosAfterTextAndAvitoLinkOnApproval(t *testing.T) {
	photoSrv, photoHits := newPhotoTestServer(t)
	bazonSrv := newPartsBazonServer(t,
		[]string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/ok2.jpg"},
		photoSrv.URL+"/ok3.jpg",
	)
	resolver := &fixedAvitoResolver{link: "https://www.avito.ru/moskva/zapchasti_i_aksessuary/fara_81110_12345"}
	media := newEngineMediaBot()
	chat := &fakeChatAPI{}
	b := newLegacyPartsBridge(t, bazonSrv, resolver, media, chat, testEmptyBotRules, testPhotoFetcher(t, photoSrv), nil)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 901, "avito-1", "нужна фара левая на донор 1001", false)); err != nil {
		t.Fatalf("Handle left part: %v", err)
	}
	sent := media.Sent()
	if len(sent) != 1 {
		t.Fatalf("sent = %+v, want one text reply", sent)
	}
	if !strings.Contains(sent[0].text, "Фара левая") || strings.Contains(sent[0].text, "Фара правая") {
		t.Fatalf("left reply = %q", sent[0].text)
	}
	if strings.Contains(sent[0].text, "http") || strings.Contains(sent[0].text, photoSrv.URL) {
		t.Fatalf("photo/link URL leaked into reply text: %q", sent[0].text)
	}

	events := media.log.snapshot()
	wantEvents := []string{"text:" + sent[0].text, "file:part-photo-1.jpg", "file:part-photo-2.jpg"}
	if len(events) != len(wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	for i := range wantEvents {
		if events[i] != wantEvents[i] {
			t.Fatalf("events = %v, want %v", events, wantEvents)
		}
	}
	files := media.Files()
	if len(files) != 2 || files[0].dialogID != "avito-1" || files[0].botID != 42 ||
		!bytes.Equal(files[0].content, testPhotoJPEG) || !bytes.Equal(files[1].content, testPhotoJPEG) {
		t.Fatalf("uploaded files = %+v", files)
	}
	if got := photoHits.Load(); got != 2 {
		t.Fatalf("photo fetches = %d, want 2 (right part photo must not be fetched)", got)
	}

	// Approval resolves the Avito listing link by the original part number and
	// sends no photos.
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 902, "avito-1", "да", false)); err != nil {
		t.Fatalf("Handle approval: %v", err)
	}
	sent = media.Sent()
	if len(sent) != 2 || !strings.Contains(sent[1].text, resolver.link) {
		t.Fatalf("approval sent = %+v, want Avito link %q", sent, resolver.link)
	}
	if resolver.calls != 1 || resolver.query.PartNumber != "81110-33A70" {
		t.Fatalf("resolver calls=%d query=%+v, want one call for 81110-33A70", resolver.calls, resolver.query)
	}
	if len(media.Files()) != 2 || photoHits.Load() != 2 {
		t.Fatalf("approval re-sent photos: files=%d fetches=%d", len(media.Files()), photoHits.Load())
	}
}

func TestLegacyBazonPhotoContinuationResumesAndExhaustedReplyIsHonest(t *testing.T) {
	photoSrv, photoHits := newPhotoTestServer(t)
	photos := make([]string, 0, 4)
	for i := 1; i <= 4; i++ {
		photos = append(photos, fmt.Sprintf("%s/uniq/legacy-%d.jpg", photoSrv.URL, i))
	}
	bazonSrv := newPartsBazonServer(t, photos, photoSrv.URL+"/one.jpg")
	media := newEngineMediaBot()
	chat := &fakeChatAPI{}
	journalDir := t.TempDir()
	journal, err := NewPhotoJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	b := newLegacyPartsBridge(t, bazonSrv, nil, media, chat, testEmptyBotRules, testPhotoFetcher(t, photoSrv), journal)

	// Preview on the options listing sends only two photos per option.
	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 911, "avito-1", "нужна фара левая на донор 1001", false)); err != nil {
		t.Fatalf("Handle preview: %v", err)
	}
	if len(media.Sent()) != 1 || len(media.Files()) != 2 || photoHits.Load() != 2 {
		t.Fatalf("preview texts=%d files=%d hits=%d, want 1/2/2", len(media.Sent()), len(media.Files()), photoHits.Load())
	}
	if !strings.Contains(media.Sent()[0].text, "Фото прикрепляю к сообщению.") {
		t.Fatalf("preview reply = %q", media.Sent()[0].text)
	}

	// "ещё фото" resumes from the already identified card and sends only the
	// remaining two photos (journal filters the already sent preview).
	if err := b.Handle(context.Background(), newTestEvent(2, 42, 7, 912, "avito-1", "ещё фото", false)); err != nil {
		t.Fatalf("Handle more: %v", err)
	}
	if len(media.Sent()) != 2 || len(media.Files()) != 4 || photoHits.Load() != 4 {
		t.Fatalf("more texts=%d files=%d hits=%d, want 2/4/4", len(media.Sent()), len(media.Files()), photoHits.Load())
	}
	if !strings.Contains(media.Sent()[1].text, "Дополнительные фото прикрепляю к сообщению.") {
		t.Fatalf("more reply = %q", media.Sent()[1].text)
	}
	for _, s := range media.Sent() {
		if strings.Contains(s.text, "http") || strings.Contains(s.text, photoSrv.URL) {
			t.Fatalf("photo URL leaked into reply: %q", s.text)
		}
	}

	// Now every available photo is journaled: repeating "все фото" must reply
	// honestly with no more photos and fetch/upload nothing.
	if err := b.Handle(context.Background(), newTestEvent(3, 42, 7, 913, "avito-1", "все фото", false)); err != nil {
		t.Fatalf("Handle all exhausted: %v", err)
	}
	if len(media.Sent()) != 3 || len(media.Files()) != 4 || photoHits.Load() != 4 {
		t.Fatalf("exhausted texts=%d files=%d hits=%d, want 3/4/4", len(media.Sent()), len(media.Files()), photoHits.Load())
	}
	exhausted := media.Sent()[2].text
	if !strings.Contains(exhausted, "больше нет") || strings.Contains(exhausted, "http") {
		t.Fatalf("exhausted reply = %q, want honest no-more-photos reply without URLs", exhausted)
	}

	// Restart: reopen the durable journal and repeat "все фото" again.
	journal2, err := NewPhotoJournal(journalDir)
	if err != nil {
		t.Fatal(err)
	}
	b.PhotoJournal = journal2
	if err := b.Handle(context.Background(), newTestEvent(4, 42, 7, 914, "avito-1", "покажи все фото", false)); err != nil {
		t.Fatalf("Handle all after restart: %v", err)
	}
	if len(media.Sent()) != 4 || len(media.Files()) != 4 || photoHits.Load() != 4 {
		t.Fatalf("restart repeat texts=%d files=%d hits=%d, want 4/4/4", len(media.Sent()), len(media.Files()), photoHits.Load())
	}
	if !strings.Contains(media.Sent()[3].text, "больше нет") {
		t.Fatalf("restart exhausted reply = %q", media.Sent()[3].text)
	}
}

func TestLegacyBazonNeedsAdminHandsDraftWithoutSendingOrFetching(t *testing.T) {
	photoSrv, photoHits := newPhotoTestServer(t)
	bazonSrv := newUnidentifiedCardBazonServer(t, photoSrv.URL+"/one.jpg", photoSrv.URL+"/two.png")
	media := newEngineMediaBot()
	chat := &fakeChatAPI{}
	admin := &fakeAdmin{}
	b := newLegacyPartsBridge(t, bazonSrv, nil, media, chat, testEmptyBotRules, testPhotoFetcher(t, photoSrv), nil)
	b.Admin = admin

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 921, "avito-1", "нужна фара левая на донор 1001", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if len(media.Sent()) != 0 || media.FileCalls() != 0 || photoHits.Load() != 0 {
		t.Fatalf("needs_admin produced sends=%d uploads=%d fetches=%d, want 0/0/0",
			len(media.Sent()), media.FileCalls(), photoHits.Load())
	}
	if len(admin.alerts) != 1 || admin.alerts[0].Kind != "needs_admin" {
		t.Fatalf("admin alerts = %+v, want one needs_admin alert", admin.alerts)
	}
}

func TestLegacyBazonRegeneratedReplyDropsPhotos(t *testing.T) {
	photoSrv, photoHits := newPhotoTestServer(t)
	bazonSrv := newPartsBazonServer(t,
		[]string{photoSrv.URL + "/one.jpg", photoSrv.URL + "/ok2.jpg"},
		photoSrv.URL+"/ok3.jpg",
	)
	media := newEngineMediaBot()
	chat := &fakeChatAPI{replies: []ChatReply{{Text: "Уточните, пожалуйста, деталь автомобиля."}}}
	// The original Bazon reply contains the formatted price "8 500"; the rule
	// forces one regeneration, so the finalized text differs from the original
	// reply and the old product photos must not be attached.
	botRules := mustBotRules(t, `{"version":1,"globalRules":[
		{"id":"r-price","enabled":true,"severity":"hard","type":"forbidden_phrases",
		 "phrases":["8 500"],"explanation":"Не называть цену в черновике"}
	]}`)
	b := newLegacyPartsBridge(t, bazonSrv, nil, media, chat, botRules, testPhotoFetcher(t, photoSrv), nil)

	if err := b.Handle(context.Background(), newTestEvent(1, 42, 7, 911, "avito-1", "нужна фара левая на донор 1001", false)); err != nil {
		t.Fatalf("Handle: %v", err)
	}
	sent := media.Sent()
	if len(sent) != 1 || sent[0].text != "Уточните, пожалуйста, деталь автомобиля." {
		t.Fatalf("sent = %+v, want regenerated reply", sent)
	}
	if len(chat.texts) != 1 || !strings.Contains(chat.texts[0], "8 500") {
		t.Fatalf("chat prompts = %v, want one regeneration prompt with original draft", chat.texts)
	}
	if media.FileCalls() != 0 || len(media.Files()) != 0 {
		t.Fatalf("photos uploaded for regenerated reply: calls=%d files=%d", media.FileCalls(), len(media.Files()))
	}
	if got := photoHits.Load(); got != 0 {
		t.Fatalf("photo fetches = %d, want 0 for regenerated reply", got)
	}
}
