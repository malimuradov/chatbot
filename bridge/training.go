package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Training data is plain JSONL so it stays inspectable, diffable and easy to
// convert from chat exports. The canonical one-line format is:
//
//	{"question":"...","answer":"...","dialog_id":"...","time":"...","source":"..."}
//
// Learner loads learn/curated.jsonl and every *.jsonl file in
// learn/training/ at startup. Both may also use the flexible turn shape
// ({"role":"user"|"assistant","text":"...","dialog_id":"..."}) accepted by
// -import-history. See TRAINING_DATA.md for the full contract.

// TrainingPair is one ready-to-use question/answer example.
type TrainingPair struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
	DialogID string `json:"dialog_id,omitempty"`
	Time     string `json:"time,omitempty"`
	Source   string `json:"source,omitempty"`
}

// TrainStats is the machine-readable analysis report of a conversion.
type TrainStats struct {
	Messages         int            `json:"messages"`
	Sessions         int            `json:"sessions"`
	Clients          int            `json:"clients"`
	SystemMessages   int            `json:"system_messages"`
	ClientMessages   int            `json:"client_messages"`
	OperatorMessages int            `json:"operator_messages"`
	RawPairs         int            `json:"raw_pairs"`
	Pairs            int            `json:"pairs"`
	Duplicates       int            `json:"duplicates"`
	Filtered         map[string]int `json:"filtered"`
}

func (s *TrainStats) filter(reason string) {
	if s.Filtered == nil {
		s.Filtered = make(map[string]int)
	}
	s.Filtered[reason]++
}

// bitrixMessage is one message row of a Bitrix24 open-line export.
type bitrixMessage struct {
	SessionID    int64  `json:"sessionId"`
	ChatID       int64  `json:"chatId"`
	LineName     string `json:"lineName"`
	Source       string `json:"source"`
	SessionDate  string `json:"sessionDate"`
	OperatorName string `json:"operatorName"`
	ClientUser   string `json:"clientUserCode"`
	MessageID    int64  `json:"messageId"`
	MessageDate  string `json:"messageDate"`
	AuthorID     string `json:"authorId"`
	AuthorName   string `json:"authorName"`
	AuthorType   string `json:"authorType"`
	Direction    string `json:"direction"`
	Text         string `json:"text"`
}

var (
	bbURLRe    = regexp.MustCompile(`(?is)\[URL=[^\]]*\](.*?)\[/URL\]`)
	bbTagRe    = regexp.MustCompile(`(?is)\[/?(?:B|I|U|S|COLOR[^\]]*|SIZE[^\]]*|FONT[^\]]*|URL[^\]]*|IMG[^\]]*|QUOTE|CODE|LIST|\*|BR|P)\]?`)
	trainURLRe = regexp.MustCompile(`(?i)\b(?:https?://|www\.)\S+`)
	phoneRe    = regexp.MustCompile(`(?:\+?7|8)[\s\-\(]*\d{3}[\s\-\)]*\d{3}[\s\-]*\d{2}[\s\-]*\d{2}`)
	spaceRe    = regexp.MustCompile(`\s+`)
)

var trainAcks = map[string]struct{}{
	"да": {}, "нет": {}, "ок": {}, "окей": {}, "хорошо": {}, "понял": {}, "поняла": {},
	"ага": {}, "угу": {}, "спасибо": {}, "благодарю": {}, "здравствуйте": {}, "привет": {},
	"добрый день": {}, "добрый вечер": {}, "доброе утро": {}, "ясно": {}, "конечно": {},
	"сейчас": {}, "минуту": {}, "секунду": {}, "ожидайте": {}, "слушаю": {},
}

var trainLiteralEscapes = strings.NewReplacer(`\n`, " ", `\r`, " ", `\t`, " ")

// stripBitrixText converts Bitrix BBCode to plain text and removes HTML
// entities left by exports. Literal two-character "\n" sequences occur in
// Bitrix exports and are treated as line breaks.
func stripBitrixText(s string) string {
	s = bbURLRe.ReplaceAllString(s, "$1")
	s = bbTagRe.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = trainLiteralEscapes.Replace(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	return strings.TrimSpace(spaceRe.ReplaceAllString(s, " "))
}

// autoNotificationPrefixes are automated Bitrix/Avito event rows that arrive
// in the client direction but are not customer questions.
var autoNotificationPrefixes = []string{
	"покупатель выбрал ",
	"покупатель отказался ",
	"покупатель оплатил ",
	"покупатель подтвердил ",
	"покупатель получил ",
	"покупатель отменил ",
}

func isAutoNotification(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	for _, p := range autoNotificationPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func runeLen(s string) int { return len([]rune(s)) }

func hasLetter(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) {
			return true
		}
	}
	return false
}

// cleanQuestion strips markup/URLs/phones and validates a customer message.
func cleanQuestion(raw string) (string, string) {
	s := strings.TrimSpace(stripBitrixText(raw))
	if s == "" {
		return "", "question_empty"
	}
	s = strings.TrimSpace(spaceRe.ReplaceAllString(trainURLRe.ReplaceAllString(s, " "), " "))
	s = strings.TrimSpace(spaceRe.ReplaceAllString(phoneRe.ReplaceAllString(s, " "), " "))
	if s == "" || !hasLetter(s) {
		return "", "question_no_text"
	}
	if isAutoNotification(s) {
		return "", "question_auto"
	}
	if n := runeLen(s); n < 4 {
		return "", "question_too_short"
	} else if n > 500 {
		return "", "question_too_long"
	}
	return s, ""
}

// cleanAnswer strips markup and validates an operator answer. Answers that
// contained links or phone numbers are rejected instead of being silently
// truncated: their meaning usually depended on the removed contact details.
func cleanAnswer(raw string) (string, string) {
	original := stripBitrixText(raw)
	if original == "" {
		return "", "answer_empty"
	}
	if trainURLRe.MatchString(original) || phoneRe.MatchString(original) {
		return "", "answer_contact"
	}
	s := strings.TrimSpace(spaceRe.ReplaceAllString(bbTagRe.ReplaceAllString(original, " "), " "))
	if s == "" || !hasLetter(s) {
		return "", "answer_no_text"
	}
	if n := runeLen(s); n < 8 {
		return "", "answer_too_short"
	} else if n > 1200 {
		return "", "answer_too_long"
	}
	if _, ack := trainAcks[strings.ToLower(strings.Trim(s, " .!?"))]; ack {
		return "", "answer_ack"
	}
	if strings.Contains(strings.ToLower(s), "донор") {
		return "", "answer_jargon"
	}
	return s, ""
}

func newTrainStats() *TrainStats {
	return &TrainStats{Filtered: make(map[string]int)}
}

// readJSONArray streams a JSON array (optionally with a UTF-8 BOM) and calls
// fn for every element.
func readJSONArray(path string, fn func(json.RawMessage) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 64<<10)
	if head, err := br.Peek(3); err == nil && len(head) == 3 && head[0] == 0xEF && head[1] == 0xBB && head[2] == 0xBF {
		_, _ = br.Discard(3)
	}
	dec := json.NewDecoder(br)
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("read JSON: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("expected a JSON array at the top level")
	}
	for dec.More() {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return fmt.Errorf("decode array item: %w", err)
		}
		if err := fn(raw); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return fmt.Errorf("read array end: %w", err)
	}
	return nil
}

// ConvertBitrixHistory converts a Bitrix24 open-line messages export into
// training JSONL. It keeps adjacent client -> operator question/answer pairs,
// sanitizes markup/URLs/phones, drops junk and duplicate pairs, and returns an
// analysis report.
func ConvertBitrixHistory(messagesPath, outPath string) (TrainStats, []TrainingPair, error) {
	stats := TrainStats{Filtered: make(map[string]int)}
	type pending struct {
		text     string
		dialogID string
		at       string
	}
	pend := make(map[int64]*pending)
	sessions := make(map[int64]struct{})
	clients := make(map[string]struct{})
	seen := make(map[string]struct{})
	var pairs []TrainingPair

	err := readJSONArray(messagesPath, func(raw json.RawMessage) error {
		var m bitrixMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			stats.filter("malformed_json")
			return nil
		}
		stats.Messages++
		key := m.SessionID
		if key == 0 {
			key = m.ChatID
		}
		sessions[key] = struct{}{}
		if m.ClientUser != "" {
			clients[m.ClientUser] = struct{}{}
		}
		switch strings.ToLower(strings.TrimSpace(m.Direction)) {
		case "system":
			stats.SystemMessages++
			return nil
		case "client":
			stats.ClientMessages++
			q, reason := cleanQuestion(m.Text)
			if reason != "" {
				stats.filter(reason)
				delete(pend, key)
				return nil
			}
			pend[key] = &pending{text: q, dialogID: strconv.FormatInt(key, 10), at: m.MessageDate}
			return nil
		case "operator":
			stats.OperatorMessages++
			p := pend[key]
			if p == nil {
				stats.filter("answer_without_question")
				return nil
			}
			delete(pend, key)
			stats.RawPairs++
			a, reason := cleanAnswer(m.Text)
			if reason != "" {
				stats.filter(reason)
				return nil
			}
			dedupe := normalizeText(p.text) + "\x00" + normalizeText(a)
			if _, dup := seen[dedupe]; dup {
				stats.Duplicates++
				return nil
			}
			seen[dedupe] = struct{}{}
			pairs = append(pairs, TrainingPair{
				Question: p.text,
				Answer:   a,
				DialogID: p.dialogID,
				Time:     p.at,
				Source:   "bitrix-history",
			})
			stats.Pairs++
			return nil
		default:
			stats.filter("unknown_direction")
			return nil
		}
	})
	if err != nil {
		return stats, nil, fmt.Errorf("read %s: %w", messagesPath, err)
	}
	stats.Sessions = len(sessions)
	stats.Clients = len(clients)

	if err := writeTrainingPairs(outPath, pairs); err != nil {
		return stats, pairs, err
	}
	return stats, pairs, nil
}

func writeTrainingPairs(path string, pairs []TrainingPair) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create training dir: %w", err)
		}
	}
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create training file: %w", err)
	}
	w := bufio.NewWriter(f)
	for _, p := range pairs {
		b, err := json.Marshal(p)
		if err != nil {
			f.Close()
			return err
		}
		if _, err := w.Write(append(b, '\n')); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// ExportDialogPairs turns the durable dialog history (data/dialogs/*.jsonl)
// into training JSONL. Client messages are paired with the following bot or
// admin reply in the same dialog.
func ExportDialogPairs(dataDir, outPath string) (TrainStats, []TrainingPair, error) {
	stats := TrainStats{Filtered: make(map[string]int)}
	dir := filepath.Join(dataDir, "dialogs")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return stats, nil, fmt.Errorf("read dialogs: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	seen := make(map[string]struct{})
	var pairs []TrainingPair
	for _, name := range names {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return stats, nil, fmt.Errorf("open %s: %w", name, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
		pendingText := ""
		dialogID := strings.TrimSuffix(name, ".jsonl")
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var h HistoryEntry
			if json.Unmarshal([]byte(line), &h) != nil {
				stats.filter("malformed_json")
				continue
			}
			stats.Messages++
			switch h.Role {
			case historyRoleClient:
				stats.ClientMessages++
				q, reason := cleanQuestion(h.Text)
				if reason != "" {
					stats.filter(reason)
					pendingText = ""
					continue
				}
				pendingText = q
			case historyRoleBot, historyRoleAdmin:
				stats.OperatorMessages++
				if pendingText == "" {
					stats.filter("answer_without_question")
					continue
				}
				stats.RawPairs++
				q := pendingText
				pendingText = ""
				a, reason := cleanAnswer(h.Text)
				if reason != "" {
					stats.filter(reason)
					continue
				}
				key := normalizeText(q) + "\x00" + normalizeText(a)
				if _, dup := seen[key]; dup {
					stats.Duplicates++
					continue
				}
				seen[key] = struct{}{}
				pairs = append(pairs, TrainingPair{
					Question: q,
					Answer:   a,
					DialogID: dialogID,
					Time:     h.Time.UTC().Format(time.RFC3339),
					Source:   "dialogs",
				})
			}
		}
		scanErr := sc.Err()
		f.Close()
		if scanErr != nil {
			return stats, nil, fmt.Errorf("read %s: %w", name, scanErr)
		}
	}
	stats.Pairs = len(pairs)
	if err := writeTrainingPairs(outPath, pairs); err != nil {
		return stats, pairs, err
	}
	return stats, pairs, nil
}

// runTrainCommand implements `bridge train ...`:
//
//	bridge train convert-bitrix <messages.json> -out learn/curated.jsonl [-report learn/history-report.json]
//	bridge train export-dialogs [-data data] [-out learn/curated.jsonl]
func runTrainCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: bridge train convert-bitrix <messages.json> -out FILE [-report FILE] | export-dialogs [-data DIR] -out FILE")
		return 2
	}
	switch args[0] {
	case "convert-bitrix":
		fs := flag.NewFlagSet("train convert-bitrix", flag.ContinueOnError)
		fs.SetOutput(stderr)
		out := fs.String("out", filepath.Join("learn", "curated.jsonl"), "output training JSONL")
		report := fs.String("report", "", "optional JSON analysis report path")
		rest := args[1:]
		// Accept both `convert-bitrix [-out FILE] <input>` and the documented
		// `convert-bitrix <input> -out FILE`: the flag package stops parsing at
		// the first positional argument.
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
			rest = append(append([]string{}, rest[1:]...), rest[0])
		}
		if fs.Parse(rest) != nil || fs.NArg() != 1 {
			fmt.Fprintln(stderr, "usage: bridge train convert-bitrix <messages.json> -out FILE [-report FILE]")
			return 2
		}
		stats, _, err := ConvertBitrixHistory(fs.Arg(0), *out)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		fmt.Fprintf(stdout, "converted %d pairs from %d messages (%d sessions, %d clients) into %s\n",
			stats.Pairs, stats.Messages, stats.Sessions, stats.Clients, *out)
		printTrainStats(stdout, stats)
		if *report != "" {
			b, _ := json.MarshalIndent(stats, "", "  ")
			if err := os.WriteFile(*report, append(b, '\n'), 0o644); err != nil {
				fmt.Fprintln(stderr, err)
				return 2
			}
			fmt.Fprintf(stdout, "report written to %s\n", *report)
		}
		return 0
	case "export-dialogs":
		fs := flag.NewFlagSet("train export-dialogs", flag.ContinueOnError)
		fs.SetOutput(stderr)
		data := fs.String("data", "data", "dialog data directory containing dialogs/")
		out := fs.String("out", filepath.Join("learn", "curated.jsonl"), "output training JSONL")
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		stats, _, err := ExportDialogPairs(*data, *out)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		fmt.Fprintf(stdout, "exported %d pairs from %d dialog messages into %s\n", stats.Pairs, stats.Messages, *out)
		printTrainStats(stdout, stats)
		return 0
	default:
		fmt.Fprintln(stderr, "unknown train subcommand; expected convert-bitrix or export-dialogs")
		return 2
	}
}

func printTrainStats(w io.Writer, s TrainStats) {
	keys := make([]string, 0, len(s.Filtered))
	for k := range s.Filtered {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(w, "  filtered %-24s %d\n", k, s.Filtered[k])
	}
}
