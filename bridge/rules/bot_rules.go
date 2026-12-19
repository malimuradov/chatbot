package rules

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

// Bot rules are a second, deterministic layer on top of rules.json. A draft
// answer is checked in code before it can be sent:
//
//   - hard violation: one regeneration attempt that names the violations; if
//     the regenerated draft still violates, the draft is blocked and the
//     violations are handed to the admin;
//   - review violation: the draft is never sent automatically; it waits for an
//     explicit admin confirmation;
//   - any load, validation or check error: fail closed (block, never pass).
//
// The JSON file contains global rules and per-chat rules matched by dialogId,
// channel or label. Labels come from the matched profile ids of rules.json.

const (
	BotSeverityHard   BotSeverity = "hard"
	BotSeverityReview BotSeverity = "review"

	BotCheckForbiddenPhrases BotCheckType = "forbidden_phrases"
	BotCheckRequiredElements BotCheckType = "required_elements"
	BotCheckMaxLength        BotCheckType = "max_length"
	BotCheckLanguage         BotCheckType = "language"
	BotCheckEscalateKeywords BotCheckType = "escalate_keywords"

	maxBotRulesFileBytes = 512 << 10
	maxBotRuleID         = 64
	maxBotExplanation    = 2000
)

// BotSeverity is the consequence of a bot-rule violation.
type BotSeverity string

// BotCheckType is one supported deterministic check.
type BotCheckType string

// BotContext describes the chat being answered. Labels are free-form chat
// labels (the bridge passes the matched rules.json profile ids, e.g. "vip").
type BotContext struct {
	DialogID string
	Channel  string
	Labels   []string
}

// Violation is one rule failure found in a draft.
type Violation struct {
	RuleID      string       `json:"ruleId"`
	Severity    BotSeverity  `json:"severity"`
	Type        BotCheckType `json:"type"`
	Explanation string       `json:"explanation"`
	Detail      string       `json:"detail"`
}

func (v Violation) String() string {
	return fmt.Sprintf("%s [%s] %s: %s", v.RuleID, v.Severity, v.Explanation, v.Detail)
}

type rawBotFile struct {
	Version     int             `json:"version"`
	GlobalRules []rawBotRule    `json:"globalRules"`
	ChatRules   []rawBotChatSet `json:"chatRules"`
}

type rawBotChatSet struct {
	ID    string       `json:"id"`
	Match rawBotMatch  `json:"match"`
	Rules []rawBotRule `json:"rules"`
}

type rawBotMatch struct {
	DialogIDs []string `json:"dialogIds"`
	Channel   string   `json:"channel"`
	Labels    []string `json:"labels"`
}

type rawBotRule struct {
	ID          string   `json:"id"`
	Enabled     *bool    `json:"enabled"`
	Severity    string   `json:"severity"`
	Type        string   `json:"type"`
	Explanation string   `json:"explanation"`
	Phrases     []string `json:"phrases"`
	Elements    []string `json:"elements"`
	MaxLength   *int     `json:"maxLength"`
	Language    string   `json:"language"`
	Keywords    []string `json:"keywords"`
}

type botRule struct {
	id          string
	enabled     bool
	severity    BotSeverity
	typ         BotCheckType
	explanation string
	phrases     []string // original + normalized pairs are handled in violation
	normPhrases []string
	elements    []string
	normElems   []string
	maxLength   int
	language    string
	keywords    []string
	normKeys    []string
}

type botChatSet struct {
	id    string
	match botMatch
	rules []botRule
}

type botMatch struct {
	dialogIDs []string
	channel   string
	labels    []string
}

// BotSet is a validated, immutable bot-rules file.
type BotSet struct {
	global []botRule
	chats  []botChatSet
}

// LoadBot reads and validates a bot rules file. Any syntax error, unknown
// field or invalid value is returned so the caller can refuse to start.
func LoadBot(path string) (*BotSet, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("bot rules: %w", err)
	}
	if info.Size() > maxBotRulesFileBytes {
		return nil, fmt.Errorf("bot rules: %s is too large (%d bytes)", path, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("bot rules: read %s: %w", path, err)
	}
	set, err := ParseBot(data)
	if err != nil {
		return nil, fmt.Errorf("bot rules: %s: %w", path, err)
	}
	return set, nil
}

// ParseBot validates a bot rules document. A UTF-8 BOM is ignored so files
// saved by Windows editors still load; everything else remains strict.
func ParseBot(data []byte) (*BotSet, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f rawBotFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after the bot rules document")
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d (want 1)", f.Version)
	}
	set := &BotSet{}
	seen := make(map[string]struct{})
	for i, raw := range f.GlobalRules {
		r, err := compileBotRule(raw)
		if err != nil {
			return nil, fmt.Errorf("globalRules[%d]: %w", i, err)
		}
		if _, dup := seen[r.id]; dup {
			return nil, fmt.Errorf("duplicate rule id %q", r.id)
		}
		seen[r.id] = struct{}{}
		set.global = append(set.global, r)
	}
	for i, raw := range f.ChatRules {
		cs, err := compileBotChat(raw)
		if err != nil {
			return nil, fmt.Errorf("chatRules[%d]: %w", i, err)
		}
		for _, r := range cs.rules {
			if _, dup := seen[r.id]; dup {
				return nil, fmt.Errorf("duplicate rule id %q", r.id)
			}
			seen[r.id] = struct{}{}
		}
		set.chats = append(set.chats, cs)
	}
	return set, nil
}

func compileBotRule(raw rawBotRule) (botRule, error) {
	r := botRule{
		id:          strings.TrimSpace(raw.ID),
		severity:    BotSeverity(strings.TrimSpace(raw.Severity)),
		typ:         BotCheckType(strings.TrimSpace(raw.Type)),
		explanation: strings.TrimSpace(raw.Explanation),
	}
	if r.id == "" {
		return botRule{}, errors.New("id is required")
	}
	if len(r.id) > maxBotRuleID {
		return botRule{}, fmt.Errorf("id %q is longer than %d characters", r.id, maxBotRuleID)
	}
	if strings.ContainsAny(r.id, " \t\r\n") {
		return botRule{}, fmt.Errorf("id %q must not contain whitespace", r.id)
	}
	if raw.Enabled == nil {
		return botRule{}, fmt.Errorf("rule %q: enabled is required", r.id)
	}
	r.enabled = *raw.Enabled
	switch r.severity {
	case BotSeverityHard, BotSeverityReview:
	default:
		return botRule{}, fmt.Errorf("rule %q: severity must be hard or review", r.id)
	}
	if r.explanation == "" {
		return botRule{}, fmt.Errorf("rule %q: explanation is required", r.id)
	}
	if utf8.RuneCountInString(r.explanation) > maxBotExplanation {
		return botRule{}, fmt.Errorf("rule %q: explanation is too long", r.id)
	}
	if utf8.RuneCountInString(raw.Explanation) > 0 && strings.ContainsRune(raw.Explanation, '\x00') {
		return botRule{}, fmt.Errorf("rule %q: explanation contains NUL", r.id)
	}

	hasPhrases := raw.Phrases != nil
	hasElements := raw.Elements != nil
	hasMax := raw.MaxLength != nil
	hasLanguage := strings.TrimSpace(raw.Language) != ""
	hasKeywords := raw.Keywords != nil

	// Only the parameters belonging to the selected check type are allowed.
	check := func(typ BotCheckType, ok ...bool) error {
		if r.typ != typ {
			return fmt.Errorf("rule %q: type must be one of forbidden_phrases, required_elements, max_length, language, escalate_keywords", r.id)
		}
		for _, v := range ok {
			if !v {
				return fmt.Errorf("rule %q: unexpected parameter for type %s", r.id, typ)
			}
		}
		return nil
	}

	switch r.typ {
	case BotCheckForbiddenPhrases:
		if err := check(r.typ, !hasElements, !hasMax, !hasLanguage, !hasKeywords); err != nil {
			return botRule{}, err
		}
		if len(raw.Phrases) == 0 {
			return botRule{}, fmt.Errorf("rule %q: phrases must not be empty", r.id)
		}
		seen := make(map[string]struct{}, len(raw.Phrases))
		for _, p := range raw.Phrases {
			p = strings.TrimSpace(p)
			key := normalizeFold(p)
			if key == "" {
				return botRule{}, fmt.Errorf("rule %q: empty phrase", r.id)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			r.phrases = append(r.phrases, p)
			r.normPhrases = append(r.normPhrases, key)
		}
	case BotCheckRequiredElements:
		if err := check(r.typ, !hasPhrases, !hasMax, !hasLanguage, !hasKeywords); err != nil {
			return botRule{}, err
		}
		if len(raw.Elements) == 0 {
			return botRule{}, fmt.Errorf("rule %q: elements must not be empty", r.id)
		}
		seen := make(map[string]struct{}, len(raw.Elements))
		for _, el := range raw.Elements {
			el = strings.TrimSpace(el)
			key := normalizeFold(el)
			if key == "" {
				return botRule{}, fmt.Errorf("rule %q: empty element", r.id)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			r.elements = append(r.elements, el)
			r.normElems = append(r.normElems, key)
		}
	case BotCheckMaxLength:
		if err := check(r.typ, !hasPhrases, !hasElements, !hasLanguage, !hasKeywords); err != nil {
			return botRule{}, err
		}
		if raw.MaxLength == nil || *raw.MaxLength <= 0 {
			return botRule{}, fmt.Errorf("rule %q: maxLength must be > 0", r.id)
		}
		r.maxLength = *raw.MaxLength
	case BotCheckLanguage:
		if err := check(r.typ, !hasPhrases, !hasElements, !hasMax, !hasKeywords); err != nil {
			return botRule{}, err
		}
		lang := strings.ToLower(strings.TrimSpace(raw.Language))
		if lang != "ru" && lang != "en" {
			return botRule{}, fmt.Errorf("rule %q: language must be ru or en", r.id)
		}
		r.language = lang
	case BotCheckEscalateKeywords:
		if err := check(r.typ, !hasPhrases, !hasElements, !hasMax, !hasLanguage); err != nil {
			return botRule{}, err
		}
		if len(raw.Keywords) == 0 {
			return botRule{}, fmt.Errorf("rule %q: keywords must not be empty", r.id)
		}
		seen := make(map[string]struct{}, len(raw.Keywords))
		for _, kw := range raw.Keywords {
			kw = strings.TrimSpace(kw)
			key := normalizeFold(kw)
			if key == "" {
				return botRule{}, fmt.Errorf("rule %q: empty keyword", r.id)
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			r.keywords = append(r.keywords, kw)
			r.normKeys = append(r.normKeys, key)
		}
	default:
		return botRule{}, fmt.Errorf("rule %q: unknown type %q", r.id, raw.Type)
	}
	return r, nil
}

func compileBotChat(raw rawBotChatSet) (botChatSet, error) {
	cs := botChatSet{id: strings.TrimSpace(raw.ID)}
	if cs.id != "" && strings.ContainsAny(cs.id, " \t\r\n") {
		return botChatSet{}, fmt.Errorf("chat set id %q must not contain whitespace", cs.id)
	}
	if len(raw.Rules) == 0 {
		return botChatSet{}, fmt.Errorf("chat set %q: rules must not be empty", cs.id)
	}
	seenDialogs := make(map[string]struct{}, len(raw.Match.DialogIDs))
	for _, d := range raw.Match.DialogIDs {
		d = strings.TrimSpace(d)
		if d == "" {
			return botChatSet{}, fmt.Errorf("chat set %q: empty dialogId in match", cs.id)
		}
		if _, dup := seenDialogs[d]; dup {
			continue
		}
		seenDialogs[d] = struct{}{}
		cs.match.dialogIDs = append(cs.match.dialogIDs, d)
	}
	ch := strings.ToLower(strings.TrimSpace(raw.Match.Channel))
	if ch != "" && strings.ContainsAny(ch, " \t\r\n") {
		return botChatSet{}, fmt.Errorf("chat set %q: channel %q must not contain whitespace", cs.id, ch)
	}
	cs.match.channel = ch
	seenLabels := make(map[string]struct{}, len(raw.Match.Labels))
	for _, l := range raw.Match.Labels {
		l = normalizeFold(l)
		if l == "" {
			return botChatSet{}, fmt.Errorf("chat set %q: empty label in match", cs.id)
		}
		if _, dup := seenLabels[l]; dup {
			continue
		}
		seenLabels[l] = struct{}{}
		cs.match.labels = append(cs.match.labels, l)
	}
	if len(cs.match.dialogIDs) == 0 && cs.match.channel == "" && len(cs.match.labels) == 0 {
		return botChatSet{}, fmt.Errorf("chat set %q: match must specify dialogIds, channel or labels", cs.id)
	}
	for i, rawRule := range raw.Rules {
		r, err := compileBotRule(rawRule)
		if err != nil {
			return botChatSet{}, fmt.Errorf("rule %d: %w", i, err)
		}
		cs.rules = append(cs.rules, r)
	}
	return cs, nil
}

// Len returns the total number of rules in all sections.
func (s *BotSet) Len() int {
	if s == nil {
		return 0
	}
	n := len(s.global)
	for _, cs := range s.chats {
		n += len(cs.rules)
	}
	return n
}

// Check evaluates every enabled global rule and every enabled rule of matching
// chat sets against draft. A nil set is a load error and fails closed.
func (s *BotSet) Check(ctx BotContext, draft string) ([]Violation, error) {
	if s == nil {
		return nil, errors.New("bot rules are not loaded")
	}
	if !utf8.ValidString(draft) {
		return nil, errors.New("draft is not valid UTF-8")
	}
	var out []Violation
	checkRule := func(r botRule) {
		if !r.enabled {
			return
		}
		detail := r.violation(draft)
		if detail == "" {
			return
		}
		out = append(out, Violation{
			RuleID:      r.id,
			Severity:    r.severity,
			Type:        r.typ,
			Explanation: r.explanation,
			Detail:      detail,
		})
	}
	for _, r := range s.global {
		checkRule(r)
	}
	for _, cs := range s.chats {
		if !cs.match.matches(ctx) {
			continue
		}
		for _, r := range cs.rules {
			checkRule(r)
		}
	}
	return out, nil
}

func (r botRule) violation(draft string) string {
	fold := normalizeFold(draft)
	switch r.typ {
	case BotCheckForbiddenPhrases:
		for i, key := range r.normPhrases {
			if strings.Contains(fold, key) {
				return fmt.Sprintf("найдена запрещённая фраза %q", r.phrases[i])
			}
		}
	case BotCheckEscalateKeywords:
		for i, key := range r.normKeys {
			if strings.Contains(fold, key) {
				return fmt.Sprintf("найдено ключевое слово эскалации %q", r.keywords[i])
			}
		}
	case BotCheckRequiredElements:
		var missing []string
		for i, key := range r.normElems {
			if !strings.Contains(fold, key) {
				missing = append(missing, fmt.Sprintf("%q", r.elements[i]))
			}
		}
		if len(missing) > 0 {
			return "отсутствуют обязательные элементы: " + strings.Join(missing, ", ")
		}
	case BotCheckMaxLength:
		if n := utf8.RuneCountInString(draft); n > r.maxLength {
			return fmt.Sprintf("длина %d символов больше максимума %d", n, r.maxLength)
		}
	case BotCheckLanguage:
		if got := detectLanguage(draft); got != r.language {
			if got == "" {
				return fmt.Sprintf("язык текста не определён, ожидается %q", r.language)
			}
			return fmt.Sprintf("язык текста %q не соответствует ожидаемому %q", got, r.language)
		}
	}
	return ""
}

func detectLanguage(text string) string {
	var cyr, lat int
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Cyrillic, r):
			cyr++
		case unicode.Is(unicode.Latin, r):
			lat++
		}
	}
	switch {
	case cyr == 0 && lat == 0:
		return ""
	case cyr > lat:
		return "ru"
	case lat > cyr:
		return "en"
	default:
		return ""
	}
}

func (m botMatch) matches(ctx BotContext) bool {
	dialogID := strings.TrimSpace(ctx.DialogID)
	channel := strings.ToLower(strings.TrimSpace(ctx.Channel))
	if len(m.dialogIDs) > 0 {
		ok := false
		for _, pattern := range m.dialogIDs {
			if pattern == "*" {
				ok = true
				break
			}
			if pattern == dialogID {
				ok = true
				break
			}
			if strings.Contains(pattern, "*") {
				if matched, _ := matchGlob(pattern, dialogID); matched {
					ok = true
					break
				}
			}
		}
		if !ok {
			return false
		}
	}
	if m.channel != "" && m.channel != "*" && m.channel != channel {
		return false
	}
	if len(m.labels) > 0 {
		have := make(map[string]struct{}, len(ctx.Labels))
		for _, l := range ctx.Labels {
			if key := normalizeFold(l); key != "" {
				have[key] = struct{}{}
			}
		}
		ok := false
		for _, want := range m.labels {
			if _, found := have[want]; found {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}
