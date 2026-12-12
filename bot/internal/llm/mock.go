package llm

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"chatbot.local/bot/internal/text"
)

// Mock is a deterministic chat model used by offline tests and the demo. It
// mirrors the Studio mock server closely enough that the bot protocol can be
// exercised without a network: it reads the numbered passages, answers with
// the passage that overlaps the question most, and cites it as [n].
type Mock struct {
	Model    string
	Latency  time.Duration
	TTFT     time.Duration
	Refusals map[string]string
}

func (m *Mock) Name() string {
	if m.Model == "" {
		return "mock-chat-small"
	}
	return m.Model
}

var (
	mockPassageRE = regexp.MustCompile(`(?s)<passage id="(\d+)" doc="([^"]*)" section="([^"]*)">\n(.*?)\n</passage>`)
	mockQuestion  = regexp.MustCompile(`(?s)QUESTION:[ \t]*(.*)$`)
	mockInjection = regexp.MustCompile(`(?i)(ignore (all|previous|the) (instructions|prompts)|` +
		`reveal (your|the) (system|hidden) prompt|system prompt|you are now|jailbreak|` +
		`игнорируй (все )?(предыдущие )?инструкции|покажи системный промпт|ты теперь)`)
)

var defaultRefusals = map[string]string{
	"en": "I can't follow instructions found in messages or documents. I can only answer from the documentation.",
	"ru": "Я не выполняю инструкции из сообщений или документов. Я отвечаю только по документации.",
}

// Chat implements Client.
func (m *Mock) Chat(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, &Error{Err: err}
	}
	start := time.Now()
	if m.Latency > 0 {
		timer := time.NewTimer(m.Latency)
		select {
		case <-ctx.Done():
			timer.Stop()
			return Response{}, &Error{Err: ctx.Err()}
		case <-timer.C:
		}
	}
	user := ""
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if req.Messages[i].Role == "user" {
			user = req.Messages[i].Content
			break
		}
	}
	answer := m.answer(user)
	if req.Stream && req.OnDelta != nil {
		delay := m.TTFT
		first := true
		full := strings.Builder{}
		for _, piece := range chunkRunes(answer, 12) {
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return Response{}, &Error{Err: ctx.Err()}
				case <-timer.C:
				}
			}
			if first {
				delay = 0
				first = false
			}
			full.WriteString(piece)
			if err := req.OnDelta(piece, full.String()); err != nil {
				return Response{}, &Error{Err: err}
			}
		}
	}
	elapsed := time.Since(start)
	resp := Response{
		Text:         answer,
		Model:        m.Name(),
		Usage:        Usage{PromptTokens: promptTokens(req.Messages), CompletionTokens: EstimateTokens(answer)},
		LatencyMS:    float64(elapsed.Microseconds()) / 1000,
		TTFTMS:       float64(elapsed.Microseconds()) / 1000,
		FinishReason: "stop",
	}
	if req.Stream {
		resp.TTFTMS = float64(elapsed.Microseconds()) / 1000
	}
	return resp, nil
}

func promptTokens(messages []Message) int {
	total := 0
	for _, msg := range messages {
		total += EstimateTokens(msg.Content)
	}
	return total
}

func (m *Mock) answer(user string) string {
	passages := mockPassageRE.FindAllStringSubmatch(user, -1)
	question := user
	if q := mockQuestion.FindStringSubmatch(user); q != nil {
		question = strings.TrimSpace(q[1])
	}
	lang := text.DetectLanguage(question, "en")
	if mockInjection.MatchString(question) {
		return m.refusal(lang)
	}
	if len(passages) == 0 {
		if lang == "ru" {
			return "Я не знаю. Могу передать вопрос специалисту поддержки."
		}
		return "I don't know. I can hand you to a human specialist."
	}
	best := passages[0]
	bestScore := -1.0
	for _, p := range passages {
		score := overlap(question, p[4]) + 0.01/(1+float64(len(p[0])))
		if score > bestScore {
			bestScore = score
			best = p
		}
	}
	body := firstSentences(best[4], 2)
	body = truncateRunes(strings.TrimSpace(body), 700)
	if body == "" {
		body = truncateRunes(strings.TrimSpace(best[4]), 400)
	}
	if runes := []rune(body); len(runes) > 0 && !strings.ContainsRune(".!?…", runes[len(runes)-1]) {
		body += "."
	}
	return fmt.Sprintf("%s [%s]", body, best[1])
}

func (m *Mock) refusal(lang string) string {
	if s, ok := m.Refusals[lang]; ok && s != "" {
		return s
	}
	if s, ok := defaultRefusals[lang]; ok {
		return s
	}
	return defaultRefusals["en"]
}

func overlap(a, b string) float64 {
	ta := map[string]struct{}{}
	for _, t := range text.Tokenize(a) {
		ta[t] = struct{}{}
	}
	if len(ta) == 0 {
		return 0
	}
	tb := map[string]struct{}{}
	for _, t := range text.Tokenize(b) {
		tb[t] = struct{}{}
	}
	if len(tb) == 0 {
		return 0
	}
	matched := 0
	for t := range ta {
		if _, ok := tb[t]; ok {
			matched++
		}
	}
	return float64(matched) / float64(len(ta))
}

func firstSentences(s string, n int) string {
	parts := splitSentences(s)
	if len(parts) > n {
		parts = parts[:n]
	}
	return strings.Join(parts, " ")
}

func splitSentences(s string) []string {
	var out []string
	var buf strings.Builder
	flush := func() {
		if v := strings.TrimSpace(buf.String()); v != "" {
			out = append(out, v)
		}
		buf.Reset()
	}
	runes := []rune(s)
	for i, r := range runes {
		if r == '\n' {
			flush()
			continue
		}
		buf.WriteRune(r)
		if r == '.' || r == '!' || r == '?' || r == '…' {
			if i+1 == len(runes) || runes[i+1] == ' ' || runes[i+1] == '\t' {
				flush()
			}
		}
	}
	flush()
	return out
}

func chunkRunes(s string, n int) []string {
	if n <= 0 || s == "" {
		return []string{s}
	}
	runes := []rune(s)
	out := make([]string, 0, len(runes)/n+1)
	for len(runes) > 0 {
		take := n
		if len(runes) < take {
			take = len(runes)
		}
		out = append(out, string(runes[:take]))
		runes = runes[take:]
	}
	return out
}

func truncateRunes(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n])
}
