// Package rules loads the strict bot rule profiles and applies them at the two
// deterministic points of a reply:
//
//  1. before a question goes to the chatbot: the profile instructions become a
//     preamble of the single text field;
//  2. after any answer is produced (catalog, history, chatbot or Bazon): denied
//     topics and forbidden phrases are replaced with the safe refusal, the
//     required disclaimer is added and the answer is trimmed to maxAnswerChars.
//
// rules.json is the single source of truth. Profiles are layered over the one
// mandatory "default" profile: every profile whose match fits the dialog and
// channel is applied in ascending priority, so the most specific one wins.
package rules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// DefaultRefusal is used when neither the profile nor the file supplies one.
const DefaultRefusal = "Извините, я не могу помочь с этим вопросом. Я консультирую только по запчастям, наличию, ценам и доставке."

const (
	maxFileBytes = 512 << 10
	maxProfileID = 64
)

// Match selects the dialogs and channel a profile applies to. An empty channel
// or "*" means any channel; an empty dialogIds list or "*" means any dialog.
type Match struct {
	DialogIDs []string `json:"dialogIds"`
	Channel   string   `json:"channel"`
}

// Profile is an effective, validated rule set after merging the default profile
// and every matching profile. It is immutable and safe for concurrent use.
type Profile struct {
	ID                 string
	MatchedIDs         []string
	Instructions       string
	DenyTopics         []string
	ForbiddenPhrases   []string
	RequiredDisclaimer string
	MaxAnswerChars     int
	DBWriteAllowed     bool
	AllowPII           bool
	Refusal            string

	deny   []*regexp.Regexp
	forbid []string
}

type rawProfile struct {
	ID                 string   `json:"id"`
	Priority           int      `json:"priority"`
	Match              Match    `json:"match"`
	Instructions       string   `json:"instructions"`
	DenyTopics         []string `json:"denyTopics"`
	RequiredDisclaimer string   `json:"requiredDisclaimer"`
	ForbiddenPhrases   []string `json:"forbiddenPhrases"`
	MaxAnswerChars     int      `json:"maxAnswerChars"`
	DBWriteAllowed     *bool    `json:"dbWriteAllowed"`
	AllowPII           *bool    `json:"allowPII"`
	Refusal            string   `json:"refusal"`
}

type rawFile struct {
	Version  int          `json:"version"`
	Refusal  string       `json:"refusal"`
	Profiles []rawProfile `json:"profiles"`
}

type compiledProfile struct {
	raw       rawProfile
	matchAll  bool
	deny      []*regexp.Regexp
	forbid    []string
	forbidRaw []string
}

// Set is a validated rules file.
type Set struct {
	refusal  string
	profiles []compiledProfile
	def      int
}

// Load reads and validates a rules file. Any syntax error, unknown field or
// invalid value is returned so the bridge can refuse to start.
func Load(path string) (*Set, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("rules: %w", err)
	}
	if info.Size() > maxFileBytes {
		return nil, fmt.Errorf("rules: %s is too large (%d bytes)", path, info.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("rules: read %s: %w", path, err)
	}
	set, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("rules: %s: %w", path, err)
	}
	return set, nil
}

// Parse validates a rules document.
func Parse(data []byte) (*Set, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var f rawFile
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing data after the rules document")
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("unsupported version %d (want 1)", f.Version)
	}
	f.Refusal = strings.TrimSpace(f.Refusal)
	if f.Refusal == "" {
		f.Refusal = DefaultRefusal
	}
	if utf8.RuneCountInString(f.Refusal) > 1000 {
		return nil, errors.New("refusal text is too long")
	}
	if len(f.Profiles) == 0 {
		return nil, errors.New("profiles must not be empty")
	}

	set := &Set{refusal: f.Refusal, def: -1}
	seen := make(map[string]struct{}, len(f.Profiles))
	for i, rp := range f.Profiles {
		cp, err := compileProfile(rp)
		if err != nil {
			return nil, fmt.Errorf("profile %d: %w", i, err)
		}
		if _, dup := seen[cp.raw.ID]; dup {
			return nil, fmt.Errorf("duplicate profile id %q", cp.raw.ID)
		}
		seen[cp.raw.ID] = struct{}{}
		if cp.raw.ID == "default" {
			if set.def >= 0 {
				return nil, errors.New(`duplicate profile id "default"`)
			}
			set.def = i
		} else if len(cp.raw.Match.DialogIDs) == 0 && cp.raw.Match.Channel == "" {
			return nil, fmt.Errorf("profile %q must match a dialogId, a channel or be the default profile", cp.raw.ID)
		}
		set.profiles = append(set.profiles, cp)
	}
	if set.def < 0 {
		return nil, errors.New(`a profile with id "default" is required`)
	}
	return set, nil
}

func compileProfile(rp rawProfile) (compiledProfile, error) {
	rp.ID = strings.TrimSpace(rp.ID)
	if rp.ID == "" {
		return compiledProfile{}, errors.New("id is required")
	}
	if len(rp.ID) > maxProfileID {
		return compiledProfile{}, fmt.Errorf("id %q is longer than %d characters", rp.ID, maxProfileID)
	}
	if strings.ContainsAny(rp.ID, " \t\r\n") {
		return compiledProfile{}, fmt.Errorf("id %q must not contain whitespace", rp.ID)
	}
	if rp.Priority < 0 {
		return compiledProfile{}, fmt.Errorf("profile %q: priority must be >= 0", rp.ID)
	}
	if rp.MaxAnswerChars < 0 {
		return compiledProfile{}, fmt.Errorf("profile %q: maxAnswerChars must be >= 0", rp.ID)
	}
	rp.Instructions = strings.TrimSpace(rp.Instructions)
	rp.RequiredDisclaimer = strings.TrimSpace(rp.RequiredDisclaimer)
	rp.Refusal = strings.TrimSpace(rp.Refusal)
	rp.Match.Channel = strings.ToLower(strings.TrimSpace(rp.Match.Channel))
	if rp.Match.Channel != "" && strings.ContainsAny(rp.Match.Channel, " \t\r\n") {
		return compiledProfile{}, fmt.Errorf("profile %q: channel %q must not contain whitespace", rp.ID, rp.Match.Channel)
	}
	if utf8.RuneCountInString(rp.Instructions) > 8000 {
		return compiledProfile{}, fmt.Errorf("profile %q: instructions are too long", rp.ID)
	}
	if utf8.RuneCountInString(rp.RequiredDisclaimer) > 2000 {
		return compiledProfile{}, fmt.Errorf("profile %q: requiredDisclaimer is too long", rp.ID)
	}

	cp := compiledProfile{raw: rp}
	// dialogIds are normalised and validated in place.
	seenDialogs := make(map[string]struct{}, len(rp.Match.DialogIDs))
	ids := make([]string, 0, len(rp.Match.DialogIDs))
	for _, raw := range rp.Match.DialogIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			return compiledProfile{}, fmt.Errorf("profile %q: empty dialogId in match", rp.ID)
		}
		if _, dup := seenDialogs[id]; dup {
			continue
		}
		seenDialogs[id] = struct{}{}
		ids = append(ids, id)
	}
	cp.raw.Match.DialogIDs = ids
	cp.matchAll = rp.Match.Channel == "" || rp.Match.Channel == "*"

	seenDeny := make(map[string]struct{}, len(rp.DenyTopics))
	for _, raw := range rp.DenyTopics {
		pattern := strings.TrimSpace(raw)
		if pattern == "" {
			return compiledProfile{}, fmt.Errorf("profile %q: empty denyTopics entry", rp.ID)
		}
		if _, dup := seenDeny[pattern]; dup {
			continue
		}
		re, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return compiledProfile{}, fmt.Errorf("profile %q: denyTopics %q: %w", rp.ID, pattern, err)
		}
		seenDeny[pattern] = struct{}{}
		cp.raw.DenyTopics = append(cp.raw.DenyTopics, pattern)
		cp.deny = append(cp.deny, re)
	}

	seenForbid := make(map[string]struct{}, len(rp.ForbiddenPhrases))
	for _, raw := range rp.ForbiddenPhrases {
		phrase := strings.TrimSpace(raw)
		if phrase == "" {
			return compiledProfile{}, fmt.Errorf("profile %q: empty forbiddenPhrases entry", rp.ID)
		}
		key := normalizeFold(phrase)
		if _, dup := seenForbid[key]; dup {
			continue
		}
		seenForbid[key] = struct{}{}
		cp.raw.ForbiddenPhrases = append(cp.raw.ForbiddenPhrases, phrase)
		cp.forbid = append(cp.forbid, key)
		cp.forbidRaw = append(cp.forbidRaw, phrase)
	}
	return cp, nil
}

// Len returns the number of profiles (including default) in the loaded file.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.profiles)
}

// For returns the effective profile for one dialog and channel. It always
// starts from "default" and layers every matching profile in ascending
// priority; a higher priority or a more specific match is applied later. A nil
// Set is valid and returns a neutral profile.
func (s *Set) For(dialogID, channel string) Profile {
	if s == nil {
		return Profile{ID: "default", MatchedIDs: []string{"default"}, Refusal: DefaultRefusal, Instructions: "", deny: nil, forbid: nil}
	}
	dialogID = strings.TrimSpace(dialogID)
	channel = strings.ToLower(strings.TrimSpace(channel))

	def := s.profiles[s.def]
	eff := Profile{ID: "default", MatchedIDs: []string{"default"}, Refusal: s.refusal}
	overlay(&eff, def, s.refusal)
	eff.ID = "default"
	eff.MatchedIDs = []string{"default"}

	type match struct {
		idx  int
		prio int
		spec int
		id   string
	}
	var matches []match
	for i, cp := range s.profiles {
		if i == s.def {
			continue
		}
		if cp.raw.Match.Channel != "" && cp.raw.Match.Channel != "*" && cp.raw.Match.Channel != channel {
			continue
		}
		spec, ok := matchDialog(cp.raw.Match.DialogIDs, dialogID)
		if !ok {
			continue
		}
		matches = append(matches, match{idx: i, prio: cp.raw.Priority, spec: spec, id: cp.raw.ID})
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].prio != matches[j].prio {
			return matches[i].prio < matches[j].prio
		}
		if matches[i].spec != matches[j].spec {
			return matches[i].spec < matches[j].spec
		}
		return matches[i].id < matches[j].id
	})
	for _, m := range matches {
		cp := s.profiles[m.idx]
		overlay(&eff, cp, s.refusal)
		eff.ID = cp.raw.ID
		eff.MatchedIDs = append(eff.MatchedIDs, cp.raw.ID)
	}
	for i := range eff.DenyTopics {
		re, err := regexp.Compile("(?i)" + eff.DenyTopics[i])
		if err == nil {
			eff.deny = append(eff.deny, re)
		}
	}
	for _, raw := range eff.ForbiddenPhrases {
		eff.forbid = append(eff.forbid, normalizeFold(raw))
	}
	return eff
}

func overlay(eff *Profile, cp compiledProfile, fileRefusal string) {
	if cp.raw.Instructions != "" {
		if eff.Instructions == "" {
			eff.Instructions = cp.raw.Instructions
		} else {
			eff.Instructions = eff.Instructions + "\n\n" + cp.raw.Instructions
		}
	}
	eff.DenyTopics = appendUnique(eff.DenyTopics, cp.raw.DenyTopics...)
	eff.ForbiddenPhrases = appendUnique(eff.ForbiddenPhrases, cp.raw.ForbiddenPhrases...)
	if cp.raw.RequiredDisclaimer != "" {
		eff.RequiredDisclaimer = cp.raw.RequiredDisclaimer
	}
	if cp.raw.MaxAnswerChars > 0 {
		eff.MaxAnswerChars = cp.raw.MaxAnswerChars
	}
	if cp.raw.DBWriteAllowed != nil {
		eff.DBWriteAllowed = *cp.raw.DBWriteAllowed
	}
	if cp.raw.AllowPII != nil {
		eff.AllowPII = *cp.raw.AllowPII
	}
	if cp.raw.Refusal != "" {
		eff.Refusal = cp.raw.Refusal
	} else if eff.Refusal == "" {
		eff.Refusal = fileRefusal
	}
	if eff.Refusal == "" {
		eff.Refusal = DefaultRefusal
	}
}

func appendUnique(dst []string, items ...string) []string {
	seen := make(map[string]struct{}, len(dst)+len(items))
	for _, v := range dst {
		seen[v] = struct{}{}
	}
	for _, v := range items {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		dst = append(dst, v)
	}
	return dst
}

// matchDialog reports whether dialogID matches one of ids and returns a
// specificity score: 2 for an exact match, 1 for a wildcard pattern. An empty
// list matches any dialog with score 0 (useful together with channel).
func matchDialog(ids []string, dialogID string) (int, bool) {
	if len(ids) == 0 {
		return 0, true
	}
	best := -1
	for _, pattern := range ids {
		switch {
		case pattern == "*":
			if best < 1 {
				best = 1
			}
		case pattern == dialogID:
			return 2, true
		case strings.Contains(pattern, "*"):
			if ok, _ := matchGlob(pattern, dialogID); ok {
				if best < 1 {
					best = 1
				}
			}
		}
	}
	return best, best >= 0
}

func matchGlob(pattern, s string) (bool, error) {
	// Simple glob supporting '*' only, anchored to the whole string.
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s, nil
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false, nil
	}
	s = s[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		if parts[i] == "" {
			continue
		}
		j := strings.Index(s, parts[i])
		if j < 0 {
			return false, nil
		}
		s = s[j+len(parts[i]):]
	}
	last := parts[len(parts)-1]
	return strings.HasSuffix(s, last), nil
}

// Preamble returns the instructions to prepend to the /chat text.
func (p Profile) Preamble() string {
	return strings.TrimSpace(p.Instructions)
}

// ComposeChatText builds the only text field the bridge sends to POST /chat:
// profile instructions first, then the customer's question and optional data
// context. With no instructions and no context the question is unchanged.
func (p Profile) ComposeChatText(question, context string) string {
	out := strings.TrimSpace(question)
	if pre := p.Preamble(); pre != "" {
		if out != "" {
			out = pre + "\n\n" + out
		} else {
			out = pre
		}
	}
	if ctx := strings.TrimSpace(context); ctx != "" {
		if out != "" {
			out = out + "\n\n" + ctx
		} else {
			out = ctx
		}
	}
	return out
}

// Review applies the post-reply checks. It returns the text to send and
// whether the safe refusal replaced the answer. Options are owned by the caller
// and are kept when only trimming or the disclaimer applies; on refusal the
// caller should drop them.
func (p Profile) Review(question, reply string) (string, bool) {
	refusal := strings.TrimSpace(p.Refusal)
	if refusal == "" {
		refusal = DefaultRefusal
	}
	qFold := foldSpaces(question)
	rFold := foldSpaces(reply)
	for _, re := range p.deny {
		if re.MatchString(qFold) || re.MatchString(rFold) {
			return refusal, true
		}
	}
	for _, phrase := range p.forbiddenTexts() {
		if strings.Contains(rFold, normalizeFold(phrase)) {
			return refusal, true
		}
	}
	text := reply
	if p.MaxAnswerChars > 0 {
		text = TrimToSentence(text, p.MaxAnswerChars)
	}
	text = strings.TrimSpace(text)
	if d := strings.TrimSpace(p.RequiredDisclaimer); d != "" {
		if !strings.Contains(foldSpaces(text), normalizeFold(d)) {
			if text == "" {
				text = d
			} else {
				text = text + "\n\n" + d
			}
		}
	}
	return text, false
}

func (p Profile) forbiddenTexts() []string {
	if len(p.ForbiddenPhrases) == 0 {
		return nil
	}
	return p.ForbiddenPhrases
}

// TrimToSentence cuts text to at most max runes at the last sentence boundary.
// If there is no sentence boundary inside the limit, it cuts at a word boundary
// and appends an ellipsis. max <= 0 disables trimming.
func TrimToSentence(text string, max int) string {
	if max <= 0 {
		return text
	}
	r := []rune(text)
	if len(r) <= max {
		return text
	}
	limit := max

	// Last sentence terminator at or before the limit, ignoring list numbers
	// such as "1." at the beginning of a line.
	best := -1
	for i := 0; i < limit && i < len(r); i++ {
		c := r[i]
		if c != '.' && c != '!' && c != '?' && c != '…' {
			continue
		}
		if i+1 < len(r) && !isBoundaryFollower(r[i+1]) {
			continue
		}
		if c == '.' && looksLikeListNumber(r, i) {
			continue
		}
		best = i
	}
	if best >= 0 {
		if out := strings.TrimSpace(string(r[:best+1])); out != "" {
			return out
		}
	}
	// A newline is also a natural boundary (lists, paragraphs).
	for i := limit - 1; i > 0; i-- {
		if r[i] == '\n' {
			if out := strings.TrimSpace(string(r[:i])); out != "" {
				return out
			}
		}
	}
	// Fall back to a word boundary; never cut a rune in half.
	cut := limit - 1
	for i := limit - 1; i > 0; i-- {
		if unicode.IsSpace(r[i]) {
			cut = i
			break
		}
	}
	out := strings.TrimSpace(strings.TrimRight(string(r[:cut]), ",;:—–-"))
	if out == "" {
		out = string(r[:limit-1])
	}
	return out + "…"
}

func isBoundaryFollower(r rune) bool {
	return unicode.IsSpace(r) || r == '"' || r == '»' || r == ')' || r == ']' || r == '”'
}

// looksLikeListNumber reports whether r[:i] ends with a short number token,
// e.g. the "1" in "1. Фара".
func looksLikeListNumber(r []rune, i int) bool {
	j := i - 1
	for j >= 0 && r[j] >= '0' && r[j] <= '9' {
		j--
	}
	digits := i - 1 - j
	if digits == 0 || digits > 3 {
		return false
	}
	return j < 0 || unicode.IsSpace(r[j]) || r[j] == '\n'
}

// normalizeFold lowercases and collapses whitespace, treating ё as е.
func normalizeFold(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range strings.ToLower(s) {
		if r == 'ё' {
			r = 'е'
		}
		if unicode.IsSpace(r) {
			if !space {
				b.WriteByte(' ')
				space = true
			}
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func foldSpaces(s string) string {
	return normalizeFold(s)
}
