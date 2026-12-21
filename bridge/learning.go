package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Learning is deliberately small and inspectable. Every processed turn is
// appended to learn/turns.jsonl, colloquial terms the catalog did not know are
// appended to learn/synonym-candidates.jsonl for a human to approve, and past
// question/answer pairs are reused when the catalog has no match.
//
// There is no external model here: the files are the whole state.

const (
	turnsFile      = "turns.jsonl"
	candidatesFile = "synonym-candidates.jsonl"

	learnedMaxEntries = 20000
	learnedMinScore   = 0.8
)

// Turn is one processed message and the answer the bridge gave.
type Turn struct {
	Time     time.Time `json:"time"`
	UserID   string    `json:"user_id,omitempty"`
	DialogID string    `json:"dialog_id,omitempty"`
	Text     string    `json:"text"`
	Reply    string    `json:"reply,omitempty"`
	Source   string    `json:"source"` // catalog | history | chatbot
	Terms    []string  `json:"terms,omitempty"`
}

// SynonymCandidate is a term the catalog guessed at but has no dictionary entry
// for. Approving one means adding it to data/colloquial.json by hand.
type SynonymCandidate struct {
	Time      time.Time `json:"time"`
	Term      string    `json:"term"`
	Canonical string    `json:"canonical"`
	Text      string    `json:"text"`
	UserID    string    `json:"user_id,omitempty"`
}

type qaEntry struct {
	question string
	stems    []string
	reply    string
}

// Learner owns the learn/ directory.
type Learner struct {
	dir string
	log *log.Logger

	mu         sync.Mutex
	qa         []qaEntry
	seen       map[string]struct{}
	candidates map[string]struct{}
}

// NewLearner creates the directory if needed and loads the existing turn log.
func NewLearner(dir string, logger *log.Logger) (*Learner, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("learn dir is empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create learn dir: %w", err)
	}
	l := &Learner{
		dir:        dir,
		log:        logger,
		seen:       make(map[string]struct{}),
		candidates: make(map[string]struct{}),
	}
	if err := l.loadTurns(); err != nil {
		return nil, err
	}
	if err := l.loadCurated(); err != nil {
		return nil, err
	}
	if err := l.loadCandidates(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *Learner) turnsPath() string      { return filepath.Join(l.dir, turnsFile) }
func (l *Learner) candidatesPath() string { return filepath.Join(l.dir, candidatesFile) }

func (l *Learner) loadTurns() error {
	f, err := os.Open(l.turnsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open turn log: %w", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var t Turn
		if err := json.Unmarshal([]byte(line), &t); err != nil {
			// A single broken line must not stop the bridge.
			continue
		}
		l.addQA(t)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read turn log: %w", err)
	}
	return nil
}

func (l *Learner) addQA(t Turn) {
	if t.Source == "catalog" || t.Source == "bazon" || strings.TrimSpace(t.Reply) == "" {
		return
	}
	q := normalizeText(t.Text)
	if q == "" {
		return
	}
	st := stemList(wordsOf(q))
	if len(st) == 0 {
		return
	}
	reply := strings.TrimSpace(t.Reply)
	if l.seen == nil {
		l.seen = make(map[string]struct{})
	}
	key := q + "\x00" + normalizeText(reply)
	if _, dup := l.seen[key]; dup {
		return
	}
	l.seen[key] = struct{}{}
	l.qa = append(l.qa, qaEntry{question: q, stems: st, reply: reply})
	if len(l.qa) > learnedMaxEntries {
		l.qa = l.qa[len(l.qa)-learnedMaxEntries:]
	}
}

// loadCurated loads ready-made training data: learn/curated.jsonl and every
// *.jsonl file under learn/training/. Each file may contain canonical
// {"question":"...","answer":"..."} lines, Turn lines or role/text turns.
// Missing files are not an error.
func (l *Learner) loadCurated() error {
	paths := []string{filepath.Join(l.dir, "curated.jsonl")}
	more, err := filepath.Glob(filepath.Join(l.dir, "training", "*.jsonl"))
	if err != nil {
		return fmt.Errorf("scan training dir: %w", err)
	}
	sort.Strings(more)
	paths = append(paths, more...)
	for _, p := range paths {
		n, err := l.loadTrainingFile(p)
		if err != nil {
			return err
		}
		if n > 0 {
			l.logf("training: loaded %d Q/A pairs from %s", n, filepath.Base(p))
		}
	}
	return nil
}

func (l *Learner) loadTrainingFile(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("open training %s: %w", filepath.Base(path), err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	pending := make(map[string]string)
	loaded := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec historyRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		q := firstNonEmpty(rec.Question, rec.Text, rec.Message)
		a := firstNonEmpty(rec.Answer, rec.Reply)
		if q != "" && a != "" {
			before := len(l.qa)
			l.addQA(Turn{
				Time:     parseTime(rec.Time),
				UserID:   rec.UserID,
				DialogID: firstNonEmpty(rec.DialogID, rec.ChatID),
				Text:     q,
				Reply:    a,
				Source:   "training",
			})
			if len(l.qa) > before {
				loaded++
			}
			continue
		}
		if q == "" {
			continue
		}
		key := firstNonEmpty(rec.DialogID, rec.ChatID)
		role := strings.ToLower(strings.TrimSpace(rec.Role))
		switch {
		case role == "user" || role == "client" || role == "customer":
			pending[key] = q
		case role == "assistant" || role == "bot" || role == "operator" || (role == "" && rec.IsBot):
			question := pending[key]
			if question == "" {
				continue
			}
			delete(pending, key)
			before := len(l.qa)
			l.addQA(Turn{
				Time:     parseTime(rec.Time),
				UserID:   rec.UserID,
				DialogID: key,
				Text:     question,
				Reply:    q,
				Source:   "training",
			})
			if len(l.qa) > before {
				loaded++
			}
		}
	}
	if err := sc.Err(); err != nil {
		return loaded, fmt.Errorf("read training %s: %w", filepath.Base(path), err)
	}
	return loaded, nil
}

func (l *Learner) loadCandidates() error {
	f, err := os.Open(l.candidatesPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open candidates: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var c SynonymCandidate
		if json.Unmarshal([]byte(line), &c) != nil {
			continue
		}
		l.candidates[candidateKey(c.Term, c.Canonical)] = struct{}{}
	}
	return sc.Err()
}

// Record appends one processed turn. Errors are logged, never returned: losing
// a log line must not lose the customer's answer.
func (l *Learner) Record(t Turn) {
	if l == nil {
		return
	}
	if t.Time.IsZero() {
		t.Time = time.Now().UTC()
	}
	if t.Reply = strings.TrimSpace(t.Reply); t.Reply == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.appendJSON(l.turnsPath(), t) {
		return
	}
	l.addQA(t)
}

// RecordCandidates stores unknown part terms for later review. Repeated pairs
// are written once per process lifetime; the file stays short.
func (l *Learner) RecordCandidates(userID, text string, terms []CatalogTerm) {
	if l == nil || len(terms) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now().UTC()
	for _, t := range terms {
		if t.Known {
			continue
		}
		term := strings.TrimSpace(t.Term)
		canonical := strings.TrimSpace(t.Canonical)
		if term == "" || canonical == "" {
			continue
		}
		key := candidateKey(term, canonical)
		if _, seen := l.candidates[key]; seen {
			continue
		}
		l.candidates[key] = struct{}{}
		l.appendJSON(l.candidatesPath(), SynonymCandidate{
			Time:      now,
			Term:      term,
			Canonical: canonical,
			Text:      text,
			UserID:    userID,
		})
	}
}

func candidateKey(term, canonical string) string {
	return normalizeText(term) + "|" + normalizeText(canonical)
}

// appendJSON writes one JSON line. The caller holds l.mu.
func (l *Learner) appendJSON(path string, v any) bool {
	data, err := json.Marshal(v)
	if err != nil {
		l.logf("learning: encode: %v", err)
		return false
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		l.logf("learning: open %s: %v", path, err)
		return false
	}
	defer f.Close()
	if _, err := f.Write(append(data, '\n')); err != nil {
		l.logf("learning: write %s: %v", path, err)
		return false
	}
	return true
}

// Recall returns a past answer for an almost identical question. The catalog is
// always tried first; this is the fallback when the catalog has no match and the
// local chatbot should not be asked a question it has already answered.
func (l *Learner) Recall(text string) (string, bool) {
	if l == nil {
		return "", false
	}
	q := normalizeText(text)
	if q == "" {
		return "", false
	}
	st := stemList(wordsOf(q))
	if len(st) < 2 {
		return "", false
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	best := -1
	bestScore := 0.0
	for i := range l.qa {
		score := stemOverlap(st, l.qa[i].stems)
		if score > bestScore {
			bestScore = score
			best = i
		}
	}
	if best < 0 || bestScore < learnedMinScore {
		return "", false
	}
	return l.qa[best].reply, true
}

// stemOverlap is the share of query stems present in the stored question. It is
// symmetric enough for short support questions and cheap enough to scan on
// every message.
func stemOverlap(query, stored []string) float64 {
	if len(query) == 0 {
		return 0
	}
	set := make(map[string]struct{}, len(stored))
	for _, s := range stored {
		set[s] = struct{}{}
	}
	hit := 0
	for _, s := range query {
		if _, ok := set[s]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(query))
}

// Stats returns the learned index size, used in the startup log.
func (l *Learner) Stats() (turns, candidates int) {
	if l == nil {
		return 0, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.qa), len(l.candidates)
}

func (l *Learner) logf(format string, args ...any) {
	if l.log != nil {
		l.log.Printf(format, args...)
	}
}

// historyRecord is the flexible shape accepted by the importer. Chat exports
// differ, so every common field name is read and the first non-empty one wins.
type historyRecord struct {
	Time      string `json:"time"`
	Timestamp string `json:"timestamp"`
	Date      string `json:"date"`
	DialogID  string `json:"dialog_id"`
	ChatID    string `json:"chat_id"`
	UserID    string `json:"user_id"`
	AuthorID  string `json:"author_id"`
	Question  string `json:"question"`
	Answer    string `json:"answer"`
	Text      string `json:"text"`
	Reply     string `json:"reply"`
	Message   string `json:"message"`
	Role      string `json:"role"`
	IsBot     bool   `json:"is_bot"`
}

// ImportHistory reads a JSONL export of chat messages and appends question and
// answer turns to the turn log. It accepts two shapes per line:
//
//	{"question": "...", "answer": "..."}
//	{"role": "user"|"assistant", "text": "...", "dialog_id": "..."}
//
// Returns the number of complete pairs written. The import is idempotent only in
// the sense that duplicates are allowed: history is meant to be reviewed.
func ImportHistory(l *Learner, path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, fmt.Errorf("open history: %w", err)
	}
	defer f.Close()

	type pending struct {
		text     string
		userID   string
		dialogID string
		at       time.Time
	}
	pairs := make(map[string]*pending)
	imported := 0

	write := func(p *pending, reply string) {
		if strings.TrimSpace(p.text) == "" || strings.TrimSpace(reply) == "" {
			return
		}
		l.Record(Turn{
			Time:     p.at,
			UserID:   p.userID,
			DialogID: p.dialogID,
			Text:     strings.TrimSpace(p.text),
			Reply:    strings.TrimSpace(reply),
			Source:   "history",
		})
		imported++
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec historyRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return imported, fmt.Errorf("history line %d: %w", lineNo, err)
		}
		at := firstNonEmpty(rec.Time, rec.Timestamp, rec.Date)
		ts := parseTime(at)
		userID := firstNonEmpty(rec.UserID, rec.AuthorID)
		dialogID := firstNonEmpty(rec.DialogID, rec.ChatID)

		question := firstNonEmpty(rec.Question, rec.Text, rec.Message)
		answer := firstNonEmpty(rec.Answer, rec.Reply)

		if question != "" && answer != "" {
			l.Record(Turn{
				Time:     ts,
				UserID:   userID,
				DialogID: dialogID,
				Text:     strings.TrimSpace(question),
				Reply:    strings.TrimSpace(answer),
				Source:   "history",
			})
			imported++
			continue
		}
		if question == "" {
			continue
		}

		// Turn style: a user line followed by an assistant line in the same
		// chat. The key keeps separate dialogs from mixing.
		key := dialogID
		role := strings.ToLower(strings.TrimSpace(rec.Role))
		if role == "user" || role == "client" || role == "customer" {
			pairs[key] = &pending{text: question, userID: userID, dialogID: dialogID, at: ts}
			continue
		}
		if role == "assistant" || role == "bot" || role == "operator" || rec.IsBot {
			if p := pairs[key]; p != nil {
				write(p, question)
				delete(pairs, key)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return imported, fmt.Errorf("read history: %w", err)
	}
	return imported, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func parseTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Now().UTC()
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Now().UTC()
}

// CandidateSummary is a readable dump for a human reviewing learned synonyms.
func (l *Learner) CandidateSummary() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.candidates))
	for key := range l.candidates {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// normalizeText lowercases and collapses every run of punctuation into one
// space. It mirrors the catalog's normalization closely enough for matching
// stored questions; the catalog remains the authority on part names.
func normalizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := true
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			space = false
			continue
		}
		if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

func wordsOf(normalized string) []string {
	if normalized == "" {
		return nil
	}
	return strings.Fields(normalized)
}

// learnSuffixes is intentionally tiny: it only needs to make "фару", "фары"
// and "фара" equal.
var learnSuffixes = []string{
	"иями", "ями", "ами", "ов", "ев", "ей", "ой", "ый", "ий", "ая", "яя",
	"ое", "ее", "ые", "ие", "ую", "юю", "ых", "их", "ам", "ям", "ах", "ях",
	"ом", "ем", "а", "я", "ы", "и", "е", "у", "ю", "о", "ь",
}

func stemWord(w string) string {
	r := []rune(w)
	if len(r) <= 3 {
		return w
	}
	for _, suf := range learnSuffixes {
		sr := []rune(suf)
		if len(r)-len(sr) >= 3 && string(r[len(r)-len(sr):]) == suf {
			r = r[:len(r)-len(sr)]
			break
		}
	}
	return string(r)
}

func stemList(words []string) []string {
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = stemWord(w)
	}
	return out
}
