package main

import (
	"strings"
	"unicode"
)

// QuestionUnit is one deterministic piece of a combined unanswered batch.
// Covers lists every client history message that contributed bytes to it.
type QuestionUnit struct {
	Text   string
	Covers []string
}

type messageSpan struct {
	id    string
	start int // byte offset in combined text, inclusive
	end   int // byte offset, exclusive
}

// splitCombinedQuestions joins unanswered client messages with a single space,
// then splits the combined text after every '?' (or run of '?'/'!') and at
// every line break. Trimming removes surrounding whitespace without changing
// the question text; punctuation-only leftovers are dropped.
//
// Joining with a space (not a newline) is deliberate: two ordinary messages
// without a question mark or a line break form one request and receive one
// reply, while three questions in one or several messages produce three parts.
func splitCombinedQuestions(msgs []PendingMessage) []QuestionUnit {
	var combined strings.Builder
	spans := make([]messageSpan, 0, len(msgs))
	for i, msg := range msgs {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		if combined.Len() > 0 {
			combined.WriteByte(' ')
		}
		start := combined.Len()
		combined.WriteString(text)
		spans = append(spans, messageSpan{id: msg.ID, start: start, end: combined.Len()})
		_ = i
	}
	text := combined.String()
	if len(spans) == 0 {
		return nil
	}

	var out []QuestionUnit
	segStart := 0
	emit := func(end int) {
		ts, te := trimByteRange(text, segStart, end)
		if ts < te {
			unitText := strings.TrimSpace(text[ts:te])
			if hasTextContent(unitText) {
				covers := spansCovering(spans, ts, te)
				out = append(out, QuestionUnit{Text: unitText, Covers: covers})
			}
		}
	}
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '?':
			// Keep runs like "???" or "?!?" as one delimiter; otherwise the
			// extra question marks would become punctuation-only parts.
			j := i + 1
			for j < len(text) && (text[j] == '?' || text[j] == '!') {
				j++
			}
			emit(j)
			segStart = j
			i = j - 1
		case '\n':
			emit(i)
			segStart = i + 1
		}
	}
	emit(len(text))
	return out
}

// hasTextContent reports whether a segment has at least one letter or digit.
// A segment made only of punctuation (for example a leftover "?") is never a
// question on its own.
func hasTextContent(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func trimByteRange(s string, start, end int) (int, int) {
	if start < 0 {
		start = 0
	}
	if end > len(s) {
		end = len(s)
	}
	for start < end {
		r, size := runeAt(s, start)
		if !unicode.IsSpace(r) {
			break
		}
		start += size
	}
	for end > start {
		r, size := runeBefore(s, end)
		if !unicode.IsSpace(r) {
			break
		}
		end -= size
	}
	return start, end
}

func runeAt(s string, i int) (rune, int) {
	if i >= len(s) {
		return 0, 0
	}
	if s[i] < 0x80 {
		return rune(s[i]), 1
	}
	for size := 2; size <= 4 && i+size <= len(s); size++ {
		r := []rune(s[i : i+size])
		if len(r) == 1 && r[0] != unicode.ReplacementChar {
			return r[0], size
		}
	}
	return rune(s[i]), 1
}

func runeBefore(s string, end int) (rune, int) {
	if end <= 0 {
		return 0, 0
	}
	if s[end-1] < 0x80 {
		return rune(s[end-1]), 1
	}
	for size := 2; size <= 4 && end-size >= 0; size++ {
		r := []rune(s[end-size : end])
		if len(r) == 1 && r[0] != unicode.ReplacementChar {
			return r[0], size
		}
	}
	return rune(s[end-1]), 1
}

func spansCovering(spans []messageSpan, start, end int) []string {
	var covers []string
	for _, sp := range spans {
		if sp.end <= start || sp.start >= end {
			continue
		}
		if sp.id == "" {
			continue
		}
		covers = appendUniqueString(covers, sp.id)
	}
	return covers
}

func appendUniqueString(dst []string, s string) []string {
	for _, v := range dst {
		if v == s {
			return dst
		}
	}
	return append(dst, s)
}
