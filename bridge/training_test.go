package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConvertBitrixHistoryCleansAndFilters(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "messages.json")
	out := filepath.Join(dir, "curated.jsonl")

	messages := []map[string]any{
		{"sessionId": 1, "chatId": 10, "clientUserCode": "c1", "direction": "system", "text": "system message", "messageDate": "2026-12-20T10:00:00+03:00"},
		{"sessionId": 1, "chatId": 10, "clientUserCode": "c1", "direction": "client", "text": `Добрый день.\nЕсть фара?`, "messageDate": "2026-12-20T10:00:01+03:00"},
		{"sessionId": 1, "chatId": 10, "clientUserCode": "c1", "direction": "operator", "text": `Добрый день!\nФара есть в наличии.`, "messageDate": "2026-12-20T10:00:02+03:00"},
		{"sessionId": 2, "chatId": 20, "clientUserCode": "c2", "direction": "client", "text": "Покупатель выбрал Фара за 1 000₽", "messageDate": "2026-12-20T11:00:01+03:00"},
		{"sessionId": 2, "chatId": 20, "clientUserCode": "c2", "direction": "operator", "text": "Добрый день, деталь в наличии.", "messageDate": "2026-12-20T11:00:02+03:00"},
		{"sessionId": 3, "chatId": 30, "clientUserCode": "c3", "direction": "client", "text": "Когда доставка?", "messageDate": "2026-12-20T12:00:01+03:00"},
		{"sessionId": 3, "chatId": 30, "clientUserCode": "c3", "direction": "operator", "text": "Отслеживайте тут https://example.com/order", "messageDate": "2026-12-20T12:00:02+03:00"},
		{"sessionId": 4, "chatId": 40, "clientUserCode": "c4", "direction": "client", "text": "Есть доставка в Москву?", "messageDate": "2026-12-20T13:00:01+03:00"},
		{"sessionId": 4, "chatId": 40, "clientUserCode": "c4", "direction": "operator", "text": "Да, доставка в Москву есть.", "messageDate": "2026-12-20T13:00:02+03:00"},
		{"sessionId": 5, "chatId": 50, "clientUserCode": "c5", "direction": "client", "text": "Есть доставка в Москву?", "messageDate": "2026-12-20T14:00:01+03:00"},
		{"sessionId": 5, "chatId": 50, "clientUserCode": "c5", "direction": "operator", "text": "Да, доставка в Москву есть.", "messageDate": "2026-12-20T14:00:02+03:00"},
	}
	data, err := json.Marshal(messages)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(input, data, 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	// Input before flags is the documented CLI order.
	if code := runTrainCommand([]string{"convert-bitrix", input, "-out", out, "-report", filepath.Join(dir, "report.json")}, &stdout, &stderr); code != 0 {
		t.Fatalf("runTrainCommand code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "converted 2 pairs") {
		t.Fatalf("stdout = %s", stdout.String())
	}

	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("curated lines = %d, want 2: %s", len(lines), raw)
	}
	var pairs []TrainingPair
	for _, line := range lines {
		var p TrainingPair
		if err := json.Unmarshal([]byte(line), &p); err != nil {
			t.Fatalf("unmarshal pair: %v", err)
		}
		pairs = append(pairs, p)
	}
	if pairs[0].Question != "Добрый день. Есть фара?" || pairs[0].Answer != "Добрый день! Фара есть в наличии." {
		t.Fatalf("cleaned pair = %+v", pairs[0])
	}
	if pairs[0].Source != "bitrix-history" || pairs[0].DialogID != "1" {
		t.Fatalf("pair metadata = %+v", pairs[0])
	}
	for _, p := range pairs {
		if strings.Contains(p.Question, `\n`) || strings.Contains(p.Answer, `\n`) {
			t.Fatalf("literal escape left in pair: %+v", p)
		}
		if strings.Contains(p.Question, "Покупатель выбрал") {
			t.Fatalf("auto notification kept as question: %+v", p)
		}
	}

	reportRaw, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	var report TrainStats
	if err := json.Unmarshal(reportRaw, &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Pairs != 2 || report.Filtered["question_auto"] == 0 || report.Filtered["answer_contact"] == 0 || report.Duplicates != 1 {
		t.Fatalf("report = %+v", report)
	}
}

func TestLearnerLoadsCuratedAndTrainingFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "training"), 0o755); err != nil {
		t.Fatal(err)
	}
	curated := `{"question":"Есть ли доставка в Москву?","answer":"Да, доставка по Москве в день заказа.","source":"training"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "curated.jsonl"), []byte(curated), 0o644); err != nil {
		t.Fatal(err)
	}
	extra := strings.Join([]string{
		`{"question":"Можно вернуть деталь?","answer":"Да, возврат возможен в течение 14 дней."}`,
		`{"role":"user","text":"Есть ли фара на BMW X4?","dialog_id":"d2"}`,
		`{"role":"assistant","text":"Фара на BMW X4 есть в наличии.","dialog_id":"d2"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "training", "extra.jsonl"), []byte(extra), 0o644); err != nil {
		t.Fatal(err)
	}

	learner, err := NewLearner(dir, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewLearner: %v", err)
	}
	if turns, _ := learner.Stats(); turns != 3 {
		t.Fatalf("learned pairs = %d, want 3", turns)
	}
	for query, want := range map[string]string{
		"есть ли доставка в москву": "Да, доставка по Москве в день заказа.",
		"можно вернуть деталь":      "Да, возврат возможен в течение 14 дней.",
		"есть ли фара на bmw x4":    "Фара на BMW X4 есть в наличии.",
	} {
		got, ok := learner.Recall(query)
		if !ok || got != want {
			t.Fatalf("Recall(%q) = %q, %v; want %q, true", query, got, ok, want)
		}
	}
	if got, ok := learner.Recall("совершенно другой вопрос про сцепление"); ok {
		t.Fatalf("Recall for unrelated question = %q, want miss", got)
	}
}
