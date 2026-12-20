package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestVibeSendFileUploadsBase64JSON(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotKey    string
		gotCT     string
		gotBody   map[string]any
	)
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-Api-Key")
		gotCT = r.Header.Get("Content-Type")
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		_, _ = io.WriteString(w, `{"success":true,"data":{"id":1502}}`)
	})

	content := []byte{0x00, 0xFF, 0x10, 0x20, 'J', 'P', 'G'}
	if err := c.SendFile(context.Background(), 42, "chat87", "part-photo-1.jpg", content, "Фото детали"); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/bots/42/files" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if gotKey != testKey {
		t.Fatalf("X-Api-Key = %q", gotKey)
	}
	if gotCT != "application/json" {
		t.Fatalf("Content-Type = %q", gotCT)
	}
	if gotBody["dialogId"] != "chat87" || gotBody["message"] != "Фото детали" {
		t.Fatalf("body = %+v", gotBody)
	}
	file, ok := gotBody["file"].(map[string]any)
	if !ok || file["name"] != "part-photo-1.jpg" {
		t.Fatalf("file = %+v", gotBody["file"])
	}
	encoded, _ := file["content"].(string)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("content is not standard base64: %v", err)
	}
	if !bytes.Equal(decoded, content) {
		t.Fatalf("decoded content = %v, want %v", decoded, content)
	}
}

func TestVibeSendFileOmitsEmptyCaption(t *testing.T) {
	var gotBody map[string]any
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
	})
	if err := c.SendFile(context.Background(), 7, "dialog-1", "photo.png", []byte{1, 2, 3}, "   "); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if _, present := gotBody["message"]; present {
		t.Fatalf("empty caption was serialized: %+v", gotBody)
	}
}

func TestVibeSendFileValidationAndAPIError(t *testing.T) {
	var hits atomic.Int32
	c, _ := newTestVibe(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"success":false,"error":{"code":"INTERNAL_ERROR","message":"upload failed"}}`)
	})

	bad := []struct {
		name     string
		botID    int64
		dialogID string
		fileName string
		content  []byte
	}{
		{"empty file name", 42, "chat", "", []byte{1}},
		{"slash in file name", 42, "chat", "dir/photo.jpg", []byte{1}},
		{"backslash in file name", 42, "chat", `dir\photo.jpg`, []byte{1}},
		{"newline in file name", 42, "chat", "photo.jpg\nx", []byte{1}},
		{"empty content", 42, "chat", "photo.jpg", nil},
		{"oversized content", 42, "chat", "photo.jpg", make([]byte, 30<<20+1)},
		{"empty dialog", 42, "", "photo.jpg", []byte{1}},
		{"blank dialog", 42, "   ", "photo.jpg", []byte{1}},
	}
	for _, tc := range bad {
		if err := c.SendFile(context.Background(), tc.botID, tc.dialogID, tc.fileName, tc.content, ""); err == nil {
			t.Errorf("%s: SendFile succeeded, want validation error", tc.name)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("validation failures reached server %d times", hits.Load())
	}

	if err := c.SendFile(context.Background(), 42, "chat", "photo.jpg", []byte{1}, ""); err == nil {
		t.Fatal("server error was not returned")
	} else if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1", hits.Load())
	}
}
