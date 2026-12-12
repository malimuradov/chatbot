// Command mockllm is a deterministic OpenAI-compatible server for demos and
// offline integration tests. It implements /v1/chat/completions (including
// SSE streaming), /v1/embeddings, and /healthz.
//
// It never calls a real provider and needs no credentials. The chat behavior is
// the same deterministic mock used by the bot's in-process provider, so the
// demo exercises the real HTTP client path without network access.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"chatbot.local/bot/internal/embed"
	"chatbot.local/bot/internal/llm"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8099", "listen address")
	dim := flag.Int("dim", 384, "embedding dimension")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("/v1/embeddings", embeddings(*dim))
	mux.HandleFunc("/v1/chat/completions", chat)
	server := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("mockllm listening on %s", *addr)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Stream      bool          `json:"stream"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
}

func chat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in chatRequest
	body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || json.Unmarshal(body, &in) != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	model := in.Model
	if model == "" {
		model = "mock-chat-small"
	}
	messages := make([]llm.Message, 0, len(in.Messages))
	system := ""
	for _, m := range in.Messages {
		messages = append(messages, llm.Message{Role: m.Role, Content: m.Content})
		if m.Role == "system" && system == "" {
			system = m.Content
		}
	}

	if isTranslation(system) {
		text := translate(lastUser(messages))
		if in.Stream {
			streamText(w, model, text, 0)
			return
		}
		writeCompletion(w, model, text, 0)
		return
	}

	mock := &llm.Mock{Model: model}
	req := llm.Request{
		Messages:    messages,
		Temperature: in.Temperature,
		MaxTokens:   in.MaxTokens,
		Stream:      in.Stream,
	}
	if in.Stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		req.OnDelta = func(delta, _ string) error {
			payload := map[string]any{
				"id":      "chatcmpl-mock",
				"object":  "chat.completion.chunk",
				"model":   model,
				"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": delta}, "finish_reason": nil}},
			}
			if err := writeSSE(w, payload); err != nil {
				return err
			}
			flusher.Flush()
			return nil
		}
		resp, err := mock.Chat(r.Context(), req)
		if err != nil {
			return
		}
		_ = writeSSE(w, map[string]any{
			"id":      "chatcmpl-mock",
			"object":  "chat.completion.chunk",
			"model":   model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   usageMap(resp.Usage),
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	resp, err := mock.Chat(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "mock failure"})
		return
	}
	writeCompletion(w, model, resp.Text, resp.Usage.PromptTokens)
}

func lastUser(messages []llm.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

func isTranslation(system string) bool {
	return strings.Contains(strings.ToLower(system), "translation engine")
}

// translate maps a fixed vocabulary to English. Unknown words are preserved;
// this is enough to exercise cross-lingual BM25 in the demo without a model.
var glossary = map[string]string{
	"vpn": "vpn", "ошибка": "error", "туннель": "tunnel", "пароль": "password",
	"сброс": "reset", "сменить": "change", "забыл": "forgot", "вход": "login",
	"подключение": "connection", "соединение": "connection", "документ": "document",
	"возврат": "refund", "деньги": "money", "покупка": "purchase", "проблема": "problem",
	"настройка": "setup", "настроить": "configure", "почта": "email", "доступ": "access",
	"аккаунт": "account", "инструкция": "guide", "инструкции": "guide", "windows": "windows",
	"макос": "macos", "телефон": "phone", "поддержка": "support",
}

func translate(text string) string {
	words := strings.Fields(strings.ToLower(text))
	for i, word := range words {
		trimmed := strings.Trim(word, ".,!?;:\"'()[]")
		if mapped, ok := glossary[trimmed]; ok {
			words[i] = mapped
		}
	}
	return strings.Join(words, " ")
}

func streamText(w http.ResponseWriter, model, text string, promptTokens int) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	runes := []rune(text)
	for i := 0; i < len(runes); i += 12 {
		end := i + 12
		if end > len(runes) {
			end = len(runes)
		}
		_ = writeSSE(w, map[string]any{
			"id":      "chatcmpl-mock",
			"object":  "chat.completion.chunk",
			"model":   model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": string(runes[i:end])}, "finish_reason": nil}},
		})
		flusher.Flush()
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	flusher.Flush()
}

func writeCompletion(w http.ResponseWriter, model, text string, promptTokens int) {
	usage := llm.Usage{PromptTokens: promptTokens, CompletionTokens: llm.EstimateTokens(text)}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-mock",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]string{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": usageMap(usage),
	})
}

func usageMap(u llm.Usage) map[string]int {
	return map[string]int{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.Total(),
	}
}

func embeddings(dim int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var in struct {
			Model string `json:"model"`
			Input any    `json:"input"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
			return
		}
		inputs := []string{}
		switch v := in.Input.(type) {
		case string:
			inputs = append(inputs, v)
		case []any:
			for _, item := range v {
				if s, ok := item.(string); ok {
					inputs = append(inputs, s)
				}
			}
		}
		if len(inputs) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "input must be a string or string array"})
			return
		}
		data := make([]any, 0, len(inputs))
		tokens := 0
		for i, s := range inputs {
			tokens += llm.EstimateTokens(s)
			data = append(data, map[string]any{
				"object":    "embedding",
				"index":     i,
				"embedding": embed.MockEmbed(s, dim),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data":   data,
			"model":  in.Model,
			"usage":  map[string]int{"prompt_tokens": tokens, "total_tokens": tokens},
		})
	}
}

func writeSSE(w io.Writer, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", data)
	return err
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
