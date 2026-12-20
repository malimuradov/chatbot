package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Standard replies are deterministic FAQ answers for the used-parts seller
// store. They are checked after Bazon/catalog and learned history, and before
// the neural chatbot, so a keyword-matched FAQ never depends on a model.
//
// The file schema is strict (unknown fields rejected) and fail-fast at load.
const (
	maxStandardRepliesBytes = 128 << 10
	maxStandardReplyLen     = 4000
	maxStandardKeywordLen   = 400
)

type rawStandardReply struct {
	ID       string   `json:"id"`
	Enabled  *bool    `json:"enabled"`
	Priority int      `json:"priority"`
	Keywords []string `json:"keywords"`
	Reply    string   `json:"reply"`
}

type rawStandardRepliesFile struct {
	Version int                `json:"version"`
	Replies []rawStandardReply `json:"replies"`
}

type compiledStandardReply struct {
	id       string
	enabled  bool
	priority int
	phrases  [][]string
	reply    string
	order    int
}

// StandardReplySet is an immutable, validated set of deterministic replies.
type StandardReplySet struct {
	replies []compiledStandardReply
}

// LoadStandardReplies reads and validates the standard replies JSON file.
func LoadStandardReplies(path string) (*StandardReplySet, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("standard replies: %w", err)
	}
	if info.Size() > maxStandardRepliesBytes {
		return nil, fmt.Errorf("standard replies: %s is too large (%d bytes)", path, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("standard replies: read %s: %w", path, err)
	}
	set, err := ParseStandardReplies(data)
	if err != nil {
		return nil, fmt.Errorf("standard replies: %s: %w", path, err)
	}
	return set, nil
}

// ParseStandardReplies validates a standard replies document.
func ParseStandardReplies(data []byte) (*StandardReplySet, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f rawStandardRepliesFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after the standard replies document")
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d (want 1)", f.Version)
	}
	if len(f.Replies) == 0 {
		return nil, errors.New("replies must not be empty")
	}
	set := &StandardReplySet{}
	seen := make(map[string]struct{}, len(f.Replies))
	for i, raw := range f.Replies {
		r, err := compileStandardReply(raw, i)
		if err != nil {
			return nil, fmt.Errorf("reply %d: %w", i, err)
		}
		if _, dup := seen[r.id]; dup {
			return nil, fmt.Errorf("duplicate reply id %q", r.id)
		}
		seen[r.id] = struct{}{}
		set.replies = append(set.replies, r)
	}
	return set, nil
}

func compileStandardReply(raw rawStandardReply, order int) (compiledStandardReply, error) {
	id := strings.TrimSpace(raw.ID)
	if id == "" {
		return compiledStandardReply{}, errors.New("id is required")
	}
	if len([]rune(id)) > 64 || strings.ContainsAny(id, " \t\r\n") {
		return compiledStandardReply{}, fmt.Errorf("id %q must be at most 64 characters without whitespace", id)
	}
	if raw.Enabled == nil {
		return compiledStandardReply{}, fmt.Errorf("reply %q: enabled is required", id)
	}
	if raw.Priority < 0 || raw.Priority > 10000 {
		return compiledStandardReply{}, fmt.Errorf("reply %q: priority must be between 0 and 10000", id)
	}
	reply := strings.TrimSpace(raw.Reply)
	if reply == "" {
		return compiledStandardReply{}, fmt.Errorf("reply %q: reply text is required", id)
	}
	if utf8.RuneCountInString(reply) > maxStandardReplyLen {
		return compiledStandardReply{}, fmt.Errorf("reply %q: reply text is too long", id)
	}
	if len(raw.Keywords) == 0 {
		return compiledStandardReply{}, fmt.Errorf("reply %q: keywords must not be empty", id)
	}
	cr := compiledStandardReply{id: id, enabled: *raw.Enabled, priority: raw.Priority, reply: reply, order: order}
	seenPhrase := make(map[string]struct{}, len(raw.Keywords))
	for _, kw := range raw.Keywords {
		kw = strings.TrimSpace(kw)
		if kw == "" {
			return compiledStandardReply{}, fmt.Errorf("reply %q: empty keyword", id)
		}
		if utf8.RuneCountInString(kw) > maxStandardKeywordLen {
			return compiledStandardReply{}, fmt.Errorf("reply %q: keyword is too long", id)
		}
		toks := replyTokens(kw)
		if len(toks) == 0 {
			return compiledStandardReply{}, fmt.Errorf("reply %q: keyword %q has no letters or digits", id, kw)
		}
		key := strings.Join(toks, " ")
		if _, dup := seenPhrase[key]; dup {
			continue
		}
		seenPhrase[key] = struct{}{}
		cr.phrases = append(cr.phrases, toks)
	}
	return cr, nil
}

// Len returns the number of compiled replies (including disabled ones).
func (s *StandardReplySet) Len() int {
	if s == nil {
		return 0
	}
	return len(s.replies)
}

// Match returns the deterministic reply for the message text. Higher priority
// wins; ties are broken by the number of matched keyword phrases then tokens,
// then by file order. Disabled replies are ignored.
func (s *StandardReplySet) Match(text string) (id, reply string, ok bool) {
	if s == nil {
		return "", "", false
	}
	msg := replyTokens(text)
	if len(msg) == 0 {
		return "", "", false
	}
	bestIdx := -1
	bestPriority := -1
	bestPhrases := 0
	bestTokens := 0
	for i := range s.replies {
		r := &s.replies[i]
		if !r.enabled {
			continue
		}
		phrases, tokens := 0, 0
		for _, phrase := range r.phrases {
			matched, n := matchKeywordPhrase(msg, phrase)
			if matched {
				phrases++
				tokens += n
			}
		}
		if phrases == 0 {
			continue
		}
		better := false
		switch {
		case r.priority != bestPriority:
			better = r.priority > bestPriority
		case phrases != bestPhrases:
			better = phrases > bestPhrases
		case tokens != bestTokens:
			better = tokens > bestTokens
		case bestIdx < 0:
			better = true
		}
		if better {
			bestIdx = i
			bestPriority = r.priority
			bestPhrases = phrases
			bestTokens = tokens
		}
	}
	if bestIdx < 0 {
		return "", "", false
	}
	r := s.replies[bestIdx]
	return r.id, r.reply, true
}

func matchKeywordPhrase(msg, phrase []string) (bool, int) {
	if len(phrase) == 0 {
		return false, 0
	}
	used := make([]bool, len(msg))
	total := 0
	for _, pt := range phrase {
		found := false
		for i, mt := range msg {
			if used[i] {
				continue
			}
			if replyTokenMatch(pt, mt) {
				used[i] = true
				found = true
				total += len([]rune(mt))
				break
			}
		}
		if !found {
			return false, 0
		}
	}
	return true, total
}

// replyTokenMatch treats two tokens as the same word when they are equal or
// one is a prefix of the other with at least 4 shared leading letters. Short
// tokens require an exact match so "вин" never matches "винт".
func replyTokenMatch(keyword, messageToken string) bool {
	if keyword == messageToken {
		return true
	}
	kr, mr := []rune(keyword), []rune(messageToken)
	short, long := kr, mr
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short) < 4 {
		return false
	}
	for i := range short {
		if short[i] != long[i] {
			return false
		}
	}
	return true
}

func replyTokens(s string) []string {
	var b strings.Builder
	b.Grow(len(s))
	out := []string{}
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}
